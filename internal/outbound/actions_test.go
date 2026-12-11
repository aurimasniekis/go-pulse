package outbound

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
)

// State action deliveries (ADR-0054) go through the hook's guarded client, signature, backoff and delivery log.

func action(attempt int) ActionDelivery {
	return ActionDelivery{EventID: "act-a1-3", Subject: "evt.pulse.state.action.home.door.front", Type: "pulse.state.action.v1",
		Time: time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC), Data: []byte(`{"action":{"id":"a1"}}`), Attempt: attempt}
}

func TestDeliverActionSignedAndLogged(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	s, srv := newSink(func(n int) int {
		if n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	defer srv.Close()
	h, secret, err := f.svc.Create(ctx, Input{Name: "act", Filter: "evt.nothing.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if out, delay := f.svc.DeliverAction(ctx, h.ID, action(1)); out != "retry" || delay != 50*time.Millisecond {
		t.Fatalf("first attempt: %s %s", out, delay)
	}
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(2)); out != "delivered" {
		t.Fatalf("second attempt: %s", out)
	}
	reqs := s.wait(t, 2)
	r := reqs[1]
	if r.body != `{"action":{"id":"a1"}}` || r.headers.Get("Pulse-Event-Id") != "act-a1-3" || r.headers.Get("Pulse-Event-Type") != "pulse.state.action.v1" ||
		r.headers.Get("Pulse-Subject") != "evt.pulse.state.action.home.door.front" || r.headers.Get("Pulse-Event-Source") != "pulsed" ||
		r.headers.Get("Content-Type") != "application/json" || r.headers.Get("Pulse-Delivery-Attempt") != "2" || r.headers.Get("Pulse-Stream-Seq") != "" {
		t.Fatalf("request: %s %v", r.body, r.headers)
	}
	sig := r.headers.Get("Pulse-Signature")
	tsec, err := strconv.ParseInt(strings.TrimPrefix(strings.Split(sig, ",")[0], "t="), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if want := Sign([]byte(secret), []byte(r.body), time.Unix(tsec, 0)); sig != want {
		t.Fatalf("signature %q, want %q", sig, want)
	}
	ds := f.waitDeliveries(t, h.ID, 2)
	if ds[0].Outcome != "delivered" || ds[0].Seq != 0 || ds[0].EventID != "act-a1-3" || ds[0].Subject != "evt.pulse.state.action.home.door.front" ||
		ds[1].Outcome != "retry" {
		t.Fatalf("delivery log: %+v", ds)
	}
	// A logged action delivery has no stored event to retry.
	if _, err := f.svc.Retry(ctx, ds[0].ID, audit.System); !errors.Is(err, ErrInvalid) {
		t.Fatalf("manual retry: %v", err)
	}
	// The last attempt gives up; a paused hook holds the delivery; a deleted hook drops it.
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(f.svc.MaxAttempts())); out != "delivered" {
		t.Fatalf("last attempt: %s", out)
	}
	if _, err := f.svc.SetPaused(ctx, h.ID, true, audit.System); err != nil {
		t.Fatal(err)
	}
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(1)); out != "paused" {
		t.Fatalf("paused: %s", out)
	}
	if err := f.svc.Delete(ctx, h.ID, audit.System); err != nil {
		t.Fatal(err)
	}
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(1)); out != "gone" {
		t.Fatalf("deleted: %s", out)
	}
}

func TestDeliverActionDeadLetter(t *testing.T) {
	f := setup(t, []string{"127.0.0.0/8"})
	ctx := context.Background()
	_, srv := newSink(func(int) int { return http.StatusBadGateway })
	defer srv.Close()
	h, _, err := f.svc.Create(ctx, Input{Name: "act", Filter: "evt.nothing.>", URL: srv.URL}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(f.svc.MaxAttempts())); out != "dead" {
		t.Fatalf("last attempt: %s", out)
	}
	if ds := f.waitDeliveries(t, h.ID, 1); ds[0].Outcome != "dead" || ds[0].StatusCode != http.StatusBadGateway {
		t.Fatalf("%+v", ds)
	}
}

// The SSRF guard applies to action deliveries: a hostname resolving to loopback is blocked at dial time.
func TestDeliverActionSSRFGuard(t *testing.T) {
	f := setup(t, nil) // loopback not allowlisted
	ctx := context.Background()
	s, srv := newSink(func(int) int { return http.StatusOK })
	defer srv.Close()
	h, _, err := f.svc.Create(ctx, Input{Name: "lo", Filter: "evt.nothing.>", URL: strings.Replace(srv.URL, "127.0.0.1", "localhost.", 1)}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := f.svc.DeliverAction(ctx, h.ID, action(1)); out != "retry" {
		t.Fatalf("outcome: %s", out)
	}
	ds := f.waitDeliveries(t, h.ID, 1)
	if ds[0].StatusCode != 0 || !strings.Contains(ds[0].Error, "blocked") {
		t.Fatalf("delivery: %+v", ds[0])
	}
	s.mu.Lock()
	n := len(s.reqs)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("the blocked destination got %d requests", n)
	}
}
