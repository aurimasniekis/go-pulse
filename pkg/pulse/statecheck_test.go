package pulse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

func signedEvent(t *testing.T, s *statesig.Signer, subject, body string) Event {
	t.Helper()
	m := &nats.Msg{Subject: subject, Data: []byte(body), Header: nats.Header{"Nats-Msg-Id": {"id-1"}}}
	s.SignMsg(m)
	return envelope.DecodeMsg(m)
}

func chk(sv *stateVerify, e Event) (stateAction, error) {
	h := nats.Header{}
	for k, vs := range e.Extra {
		h[k] = vs
	}
	h.Set("Nats-Msg-Id", e.ID)
	return sv.check(context.Background(), e.Subject, h, e.Data)
}

func TestStateVerifyCheck(t *testing.T) {
	s, _ := statesig.GenerateSigner()
	other, _ := statesig.GenerateSigner()
	const subj = "evt.pulse.state.changed.door"
	good := signedEvent(t, s, subj, `{"v":1}`)
	tampered := good
	tampered.Data = []byte(`{"v":2}`)
	forged := signedEvent(t, other, subj, `{"v":1}`)
	elsewhere := signedEvent(t, s, "evt.home.door.opened", `{}`)
	elsewhere.Extra = nil

	sv := &stateVerify{keys: []StateKey{s.Key()}}
	if act, err := chk(sv, good); act != stateDeliver || err != nil {
		t.Fatalf("genuine: %v %v", act, err)
	}
	for name, e := range map[string]Event{"tampered": tampered, "unsigned": {Subject: subj, ID: "x"}} {
		if act, err := chk(sv, e); act != stateDrop || !errors.Is(err, ErrStateUnverified) {
			t.Fatalf("%s: %v %v", name, act, err)
		}
	}
	// A key that is not configured and cannot be fetched is final for a static list.
	if act, err := chk(sv, forged); act != stateDrop || !errors.Is(err, statesig.ErrUnknownKey) {
		t.Fatalf("forged: %v %v", act, err)
	}
	if act, err := chk(sv, elsewhere); act != stateDeliver || err != nil {
		t.Fatalf("other subjects are not checked: %v %v", act, err)
	}
	if act, err := chk(&stateVerify{off: true}, tampered); act != stateDeliver || err != nil {
		t.Fatalf("opt-out: %v %v", act, err)
	}
}

// No keys: events are dropped silently, and ErrStateKeysMissing is reported once.
func TestStateVerifyNoKeys(t *testing.T) {
	s, _ := statesig.GenerateSigner()
	good := signedEvent(t, s, "evt.pulse.state.changed.door", `{}`)
	sv := &stateVerify{}
	if act, err := chk(sv, good); act != stateDrop || !errors.Is(err, ErrStateKeysMissing) {
		t.Fatalf("first: %v %v", act, err)
	}
	for range 3 {
		if act, err := chk(sv, good); act != stateDrop || err != nil {
			t.Fatalf("later: %v %v", act, err)
		}
	}
}

func TestStateVerifyFetchedKeys(t *testing.T) {
	s, _ := statesig.GenerateSigner()
	e := signedEvent(t, s, "evt.pulse.state.changed.door", `{}`)
	calls := 0
	sv := &stateVerify{fetch: func(context.Context) ([]StateKey, error) { calls++; return []StateKey{s.Key()}, nil }}
	for range 3 {
		if act, err := chk(sv, e); act != stateDeliver || err != nil {
			t.Fatal(act, err)
		}
	}
	if calls != 1 {
		t.Fatalf("keys fetched %d times, want cached", calls)
	}
}

// An unknown key re-fetches at most once a minute; a failed fetch backs off and is retried; only an unknown key
// triggers a fetch; the fetch gets a deadline.
func TestStateVerifyRefetchBound(t *testing.T) {
	s, _ := statesig.GenerateSigner()
	old, _ := statesig.GenerateSigner()
	e := signedEvent(t, s, "evt.pulse.state.changed.door", `{}`)
	now := time.Unix(1000, 0)
	calls, fail := 0, false
	var deadline bool
	sv := &stateVerify{now: func() time.Time { return now }, fetch: func(ctx context.Context) ([]StateKey, error) {
		_, deadline = ctx.Deadline()
		calls++
		if fail {
			return nil, errors.New("down")
		}
		return []StateKey{old.Key()}, nil
	}}
	// Unknown key: fetched at once (nothing fetched yet) and again (the cache is empty of it) only after a minute.
	for range 5 {
		if act, err := chk(sv, e); act != stateRetry || !errors.Is(err, ErrStateUnverified) {
			t.Fatalf("unknown key: %v %v", act, err)
		}
	}
	if calls != 1 || !deadline {
		t.Fatalf("calls %d deadline %v: want 1 bounded fetch", calls, deadline)
	}
	now = now.Add(stateKeyRefresh)
	for range 2 {
		_, _ = chk(sv, e)
	}
	if calls != 2 {
		t.Fatalf("calls %d after a minute, want 2", calls)
	}
	// A bad signature by a known key never fetches.
	if act, _ := chk(sv, signedEvent(t, old, "evt.pulse.state.changed.door", `{}`)); act != stateDeliver {
		t.Fatal("known key")
	}
	badSig := signedEvent(t, old, "evt.pulse.state.changed.door", `{}`)
	badSig.Data = []byte(`{"x":2}`)
	now = now.Add(time.Hour)
	if act, err := chk(sv, badSig); act != stateDrop || !errors.Is(err, statesig.ErrBadSignature) || calls != 2 {
		t.Fatalf("bad signature: %v %v calls %d", act, err, calls)
	}

	// Failure: transient, backoff, then recovery; the success time is not set by a failure.
	calls, fail = 0, true
	sv = &stateVerify{now: sv.now, fetch: sv.fetch}
	for range 3 {
		if act, err := chk(sv, e); act != stateRetry || err == nil {
			t.Fatalf("fetch failure: %v %v", act, err)
		}
	}
	if calls != 1 {
		t.Fatalf("calls %d during backoff, want 1", calls)
	}
	if !sv.last.IsZero() {
		t.Fatal("last set by a failed fetch")
	}
	fail = false
	sv.fetch = func(context.Context) ([]StateKey, error) { calls++; return []StateKey{s.Key()}, nil }
	if act, _ := chk(sv, e); act != stateRetry {
		t.Fatalf("still in backoff: %v", act)
	}
	now = now.Add(stateKeyBackoff)
	if act, err := chk(sv, e); act != stateDeliver || err != nil {
		t.Fatalf("recovery: %v %v", act, err)
	}
}

func TestFetchStateKeysNilClientHasTimeout(t *testing.T) {
	if _, err := FetchStateKeys(context.Background(), nil, "http://127.0.0.1:1", "t"); err == nil {
		t.Fatal("expected a connection error")
	}
}

func TestFetchStateKeys(t *testing.T) {
	s, _ := statesig.GenerateSigner()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/admin/v1/states/keys" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"header":"Pulse-State-Signature","keys":[{"id":"` + s.Key().ID + `","algorithm":"Ed25519","public_key":"` + s.Key().String() + `","current":true}]}`))
	}))
	defer srv.Close()
	keys, err := FetchStateKeys(context.Background(), srv.Client(), srv.URL+"/", "tok")
	if err != nil || len(keys) != 1 || keys[0].ID != s.Key().ID {
		t.Fatalf("keys %v err %v", keys, err)
	}
	if _, err := FetchStateKeys(context.Background(), srv.Client(), srv.URL, "bad"); err == nil {
		t.Fatal("expected error for 401")
	}
}

func TestStateVerifyGiveUp(t *testing.T) {
	cases := []struct {
		name string
		sv   *stateVerify
		n    uint64
		want bool
	}{
		{"mixed default below", &stateVerify{mixed: true}, defaultStateMaxDeliveries - 1, false},
		{"mixed default at", &stateVerify{mixed: true}, defaultStateMaxDeliveries, true},
		{"mixed zero falls back to default", &stateVerify{mixed: true, maxDeliveries: 0}, defaultStateMaxDeliveries, true},
		{"mixed negative falls back to default", &stateVerify{mixed: true, maxDeliveries: -3}, defaultStateMaxDeliveries - 1, false},
		{"mixed explicit", &stateVerify{mixed: true, maxDeliveries: 2}, 2, true},
		{"mixed explicit below", &stateVerify{mixed: true, maxDeliveries: 2}, 1, false},
		{"state only is unbounded", &stateVerify{maxDeliveries: 2}, 1000, false},
		{"mixed MaxDeliver lower wins", &stateVerify{mixed: true, maxDeliveries: 5, maxDeliver: 3}, 3, true},
		{"mixed MaxDeliver lower, below", &stateVerify{mixed: true, maxDeliveries: 5, maxDeliver: 3}, 2, false},
		{"mixed MaxDeliver higher ignored", &stateVerify{mixed: true, maxDeliveries: 5, maxDeliver: 9}, 5, true},
		{"mixed MaxDeliver higher, below", &stateVerify{mixed: true, maxDeliveries: 5, maxDeliver: 9}, 4, false},
		{"state only bounded by MaxDeliver", &stateVerify{maxDeliver: 3}, 3, true},
		{"state only below MaxDeliver", &stateVerify{maxDeliver: 3}, 2, false},
		{"MaxDeliver unlimited", &stateVerify{mixed: true, maxDeliver: -1, maxDeliveries: 4}, 4, true},
	}
	for _, c := range cases {
		if got := c.sv.giveUp(c.n); got != c.want {
			t.Errorf("%s: giveUp(%d) = %v, want %v", c.name, c.n, got, c.want)
		}
	}
}

func TestErrStateDroppedWrapsUnverified(t *testing.T) {
	if !errors.Is(ErrStateDropped, ErrStateUnverified) || errors.Is(ErrStateUnverified, ErrStateDropped) {
		t.Fatal("ErrStateDropped must wrap ErrStateUnverified, not the reverse")
	}
}
