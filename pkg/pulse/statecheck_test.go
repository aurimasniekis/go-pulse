package pulse

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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

func TestStateVerifyCheck(t *testing.T) {
	ctx := context.Background()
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
	if err := sv.check(ctx, good); err != nil {
		t.Fatalf("genuine: %v", err)
	}
	for name, e := range map[string]Event{"tampered": tampered, "forged": forged, "unsigned": {Subject: subj, ID: "x"}} {
		if err := sv.check(ctx, e); !errors.Is(err, ErrStateUnverified) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := sv.check(ctx, elsewhere); err != nil {
		t.Fatalf("other subjects are not checked: %v", err)
	}
	if err := (&stateVerify{}).check(ctx, good); !errors.Is(err, ErrStateUnverified) {
		t.Fatalf("no keys must not verify: %v", err)
	}
	if err := (&stateVerify{off: true}).check(ctx, tampered); err != nil {
		t.Fatalf("opt-out: %v", err)
	}
}

func TestStateVerifyFetchedKeys(t *testing.T) {
	ctx := context.Background()
	s, _ := statesig.GenerateSigner()
	e := signedEvent(t, s, "evt.pulse.state.changed.door", `{}`)
	calls := 0
	sv := &stateVerify{fetch: func(context.Context) ([]StateKey, error) { calls++; return []StateKey{s.Key()}, nil }}
	for range 3 {
		if err := sv.check(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("keys fetched %d times, want cached", calls)
	}
	failing := &stateVerify{fetch: func(context.Context) ([]StateKey, error) { return nil, errors.New("down") }}
	if err := failing.check(ctx, e); !errors.Is(err, ErrStateUnverified) {
		t.Fatalf("fetch failure must not verify: %v", err)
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
