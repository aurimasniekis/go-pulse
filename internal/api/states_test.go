package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// Messages on the state change subjects that pulsed did not sign are not acted on: outbound webhooks skip them, the
// explorer and the tail mark them unverified, pulsed's monitor counts them, and the SDK helper rejects them. Signed
// ones pass everywhere.
func TestUnverifiedChangeEventsIgnored(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	nc := h.env.AppConn()
	signer, err := h.env.Keys.StateSigner()
	if err != nil {
		t.Fatal(err)
	}
	mon, err := states.StartMonitor(nc, h.deps.StateKeys, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mon.Stop()
	monBefore := unverifiedCount(t, "monitor")
	hookBefore := unverifiedCount(t, "hook")

	got := make(chan string, 10)
	recv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r.Header.Get("Pulse-Subject") + "|" + string(b)
	}))
	defer recv.Close()
	if resp, out := do(t, "POST", base+"/hooks/outbound", `{"name":"states","filter":"evt.pulse.state.>","url":"`+recv.URL+`"}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create outbound: %d %s", resp.StatusCode, out)
	}
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339)

	msg := func(subject, id string, sign bool) *nats.Msg {
		m := nats.NewMsg(subject)
		m.Data = []byte(`{"name":"x","revision":1,"active":true}`)
		if id != "" {
			m.Header.Set(envelope.HeaderID, id)
			m.Header.Set(envelope.HeaderType, states.ChangeType)
		}
		if sign {
			signer.SignMsg(m)
		}
		return m
	}
	// Unsigned JSON with no headers, a full envelope without a signature, one whose signature does not match its
	// subject, and an unsigned notification; then a genuine change event.
	bad := msg("evt.pulse.state.changed.y", "state-y-1", true)
	bad.Subject = "evt.pulse.state.changed.z"
	for _, m := range []*nats.Msg{msg("evt.pulse.state.changed.x", "", false), msg("evt.pulse.state.changed.x", "state-x-1", false), bad,
		msg("_sys.state.x", "state-x-1", false), msg("evt.pulse.state.changed.ok", "state-ok-1", true), msg("_sys.state.ok", "state-ok-1", true)} {
		if err := nc.PublishMsg(m); err != nil {
			t.Fatal(err)
		}
	}
	_ = nc.Flush()

	// The hook delivers only the genuine event; the earlier messages were skipped (the consumer delivers in order).
	select {
	case v := <-got:
		if !strings.HasPrefix(v, "evt.pulse.state.changed.ok|") {
			t.Fatalf("hook delivered %q", v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery of the signed change event")
	}
	select {
	case v := <-got:
		t.Fatalf("second delivery %q", v)
	case <-time.After(300 * time.Millisecond):
	}
	if d := unverifiedCount(t, "hook") - hookBefore; d != 3 {
		t.Fatalf("hook drops counted %v, want 3", d)
	}
	waitUntil(t, "monitor", func() bool { return mon.Unverified() == 4 })
	if d := unverifiedCount(t, "monitor") - monBefore; d != 4 {
		t.Fatalf("monitor counted %v, want 4", d)
	}

	// Explorer: verified on the state change subjects only.
	_, out := do(t, "GET", base+"/events?dir=forward&subject=evt.pulse.state.>", "", nil)
	var page EventsPage
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Events) != 4 {
		t.Fatalf("explorer: %v %s", err, out)
	}
	for i, want := range []bool{false, false, false, true} {
		if v := page.Events[i].Verified; v == nil || *v != want {
			t.Fatalf("event %d (%s): verified %v, want %v", i, page.Events[i].Subject, v, want)
		}
	}
	h.publish(t, 1)
	if _, out := do(t, "GET", base+"/events?limit=1", "", nil); strings.Contains(out, `"verified"`) {
		t.Fatalf("an ordinary event carries verified: %s", out)
	}
	if _, out := do(t, "GET", base+"/events/EVENTS/1", "", nil); !strings.Contains(out, `"verified":false`) {
		t.Fatalf("get-event: %s", out)
	}

	// Tail: the same marks.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/tail?subject=evt.pulse.state.>&since="+url.QueryEscape(since), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	evs := readSSE(t, bufio.NewReader(resp.Body), 4)
	for i, want := range []string{`"verified":false`, `"verified":false`, `"verified":false`, `"verified":true`} {
		if !strings.Contains(evs[i].data, want) {
			t.Fatalf("tail event %d: %s", i, evs[i].data)
		}
	}

	// The SDK helper, with the keys from the keys endpoint.
	_, out = do(t, "GET", base+"/states/keys", "", nil)
	var ks StateKeys
	if err := json.Unmarshal([]byte(out), &ks); err != nil || ks.Header != statesig.Header || len(ks.Keys) != 1 || !ks.Keys[0].Current ||
		ks.Keys[0].ID != signer.Key().ID || ks.Keys[0].Algorithm != "Ed25519" {
		t.Fatalf("keys: %v %s", err, out)
	}
	// FetchStateKeys against the real route: a token over HTTP, with the SDK's own request.
	fetched, err := pulse.FetchStateKeys(context.Background(), &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("X-Test-Anonymous", "1") // the harness's stand-in for "no browser session"
		return http.DefaultTransport.RoundTrip(r)
	})}, h.admin.URL, patSecret(t, base))
	if err != nil || len(fetched) != 1 || fetched[0].ID != signer.Key().ID || string(fetched[0].Public) != string(signer.Key().Public) {
		t.Fatalf("FetchStateKeys: %v %v", fetched, err)
	}
	if _, err := pulse.FetchStateKeys(context.Background(), nil, h.admin.URL, "pulse_pat_nope"); err == nil {
		t.Fatal("FetchStateKeys with a bad token succeeded")
	}
	k, err := pulse.ParseStateKey(ks.Keys[0].PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := pulse.VerifyStateChange(msg("evt.pulse.state.changed.ok", "state-ok-1", true), []pulse.StateKey{k}); err != nil {
		t.Fatalf("SDK: signed: %v", err)
	}
	if err := pulse.VerifyStateChange(msg("evt.pulse.state.changed.x", "state-x-1", false), []pulse.StateKey{k}); err == nil {
		t.Fatal("SDK: unsigned verified")
	}
	if err := pulse.VerifyStateChangeEvent(envelope.DecodeMsg(msg("_sys.state.ok", "state-ok-1", true)), []pulse.StateKey{k}); err != nil {
		t.Fatalf("SDK: decoded event: %v", err)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// unverifiedCount reads pulse_state_events_unverified_total{via} from pulsed's metrics endpoint.
func unverifiedCount(t *testing.T, via string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	prefix := `pulse_state_events_unverified_total{via="` + via + `"} `
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, prefix); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	return 0
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// patSecret creates a personal access token and returns its secret.
func patSecret(t *testing.T, base string) string {
	t.Helper()
	resp, body := do(t, "POST", base+"/account/tokens", `{"name":"sdk keys","role":"administrator","days":1}`, csrfH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create token: %d %s", resp.StatusCode, body)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Secret == "" {
		t.Fatalf("token: %v %s", err, body)
	}
	return out.Secret
}
