package pulse_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

const stateSubject = "evt.pulse.state.changed.door"

func (w *world) publishState(t *testing.T, id, body string, sign func(*nats.Msg), tamper string) {
	t.Helper()
	m := nats.NewMsg(stateSubject)
	m.Data = []byte(body)
	m.Header.Set("Nats-Msg-Id", id)
	if sign != nil {
		sign(m)
	}
	if tamper != "" {
		m.Data = []byte(tamper)
	}
	if _, err := w.app.JetStream().PublishMsg(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

type stateRun struct {
	mu   sync.Mutex
	ids  []string
	errs []error
}

func (r *stateRun) handler(_ context.Context, e pulse.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, e.ID)
	return nil
}

func (r *stateRun) onError(_ pulse.Event, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

func (r *stateRun) snapshot() ([]string, []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...), append([]error(nil), r.errs...)
}

func (r *stateRun) waitIDs(t *testing.T, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ids, _ := r.snapshot(); len(ids) >= n {
			return ids
		}
	}
	ids, errs := r.snapshot()
	t.Fatalf("timed out: delivered %v, errors %v", ids, errs)
	return nil
}

func durableGrants(name string) []natsauth.Grant {
	return []natsauth.Grant{sub("evt.>"), {Action: natsauth.ActDurable, Subject: "evt.>", Name: name}}
}

// A durable subscription naks a message whose key is not known yet, and delivers it after a re-fetch finds the key.
func TestDurableStateNakOnUnknownKeyThenDelivered(t *testing.T) {
	defer pulse.SetStateKeyIntervals(50*time.Millisecond, 50*time.Millisecond)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	stale, _ := statesig.GenerateSigner()
	c := w.client(t, "reader", durableGrants("d")...)
	w.publishState(t, "g1", `{"v":1}`, signer.SignMsg, "")

	var fetches atomic.Int32
	fetch := func(context.Context) ([]pulse.StateKey, error) {
		if fetches.Add(1) == 1 {
			return []pulse.StateKey{stale.Key()}, nil // before the rotation
		}
		return []pulse.StateKey{stale.Key(), signer.Key()}, nil
	}
	var run stateRun
	s, err := c.Subscribe(context.Background(), "evt.pulse.state.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch), pulse.OnError(run.onError))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if ids := run.waitIDs(t, 1); len(ids) != 1 || ids[0] != "g1" {
		t.Fatalf("delivered %v", ids)
	}
	_, errs := run.snapshot()
	if len(errs) != 1 || !errors.Is(errs[0], pulse.ErrStateUnverified) || !errors.Is(errs[0], statesig.ErrUnknownKey) {
		t.Fatalf("errors %v: want one unknown-key report (the nak)", errs)
	}
	if fetches.Load() < 2 {
		t.Fatalf("fetches %d: want a re-fetch", fetches.Load())
	}
}

// A bad signature is terminal: termed, never delivered, never redelivered; the next message is unaffected.
func TestDurableStateTermsBadSignature(t *testing.T) {
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", durableGrants("d")...)
	w.publishState(t, "tampered", `{"v":1}`, signer.SignMsg, `{"v":2}`)
	w.publishState(t, "unsigned", `{"v":3}`, nil, "")
	w.publishState(t, "g1", `{"v":4}`, signer.SignMsg, "")

	var run stateRun
	s, err := c.Subscribe(context.Background(), "evt.pulse.state.>", run.handler, pulse.Durable("d"), pulse.AckWait(time.Second),
		pulse.StateKeys(signer.Key()), pulse.OnError(run.onError))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	run.waitIDs(t, 1)
	time.Sleep(3 * time.Second) // several AckWaits and nak delays: a redelivery would show by now
	ids, errs := run.snapshot()
	if len(ids) != 1 || ids[0] != "g1" || len(errs) != 2 {
		t.Fatalf("delivered %v, errors %v", ids, errs)
	}
	cons, err := w.app.JetStream().Consumer(context.Background(), "EVENTS", s.Consumer())
	if err != nil {
		t.Fatal(err)
	}
	info, err := cons.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.NumAckPending != 0 || info.NumRedelivered != 0 || info.NumPending != 0 {
		t.Fatalf("consumer: ack pending %d, redelivered %d, pending %d", info.NumAckPending, info.NumRedelivered, info.NumPending)
	}
}

// When the key fetch fails the message is naked, not lost; once the fetch recovers it is delivered.
func TestDurableStateFetchFailureThenRecovery(t *testing.T) {
	defer pulse.SetStateKeyIntervals(50*time.Millisecond, 50*time.Millisecond)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", durableGrants("d")...)
	w.publishState(t, "g1", `{"v":1}`, signer.SignMsg, "")
	var fetches atomic.Int32
	fetch := func(context.Context) ([]pulse.StateKey, error) {
		if fetches.Add(1) <= 2 {
			return nil, errors.New("keys endpoint down")
		}
		return []pulse.StateKey{signer.Key()}, nil
	}
	var run stateRun
	s, err := c.Subscribe(context.Background(), "evt.pulse.state.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch), pulse.OnError(run.onError))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if ids := run.waitIDs(t, 1); ids[0] != "g1" {
		t.Fatalf("delivered %v", ids)
	}
	if _, errs := run.snapshot(); len(errs) == 0 || !errors.Is(errs[0], pulse.ErrStateUnverified) {
		t.Fatalf("errors %v: want the failure reported", errs)
	}
}

// A mixed evt.> subscription: ordinary events are always delivered; state change events only when they verify, and
// without keys they are dropped with one ErrStateKeysMissing.
func TestMixedSubscriptionStateAndOrdinaryEvents(t *testing.T) {
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", append(durableGrants("d"), pub("evt.home.>"), natsauth.Grant{Action: natsauth.ActDurable, Subject: "evt.>", Name: "d2"})...)
	ctx := context.Background()
	pubEvent := func(n int) {
		if _, err := w.app.Publish(ctx, "evt.home.door.opened", "home.door.opened.v1", map[string]int{"n": n}); err != nil {
			t.Fatal(err)
		}
	}
	pubEvent(1)
	w.publishState(t, "g1", `{"v":1}`, signer.SignMsg, "")
	w.publishState(t, "unsigned", `{"v":2}`, nil, "")
	pubEvent(2)
	w.publishState(t, "g2", `{"v":3}`, signer.SignMsg, "")
	pubEvent(3)

	for name, opts := range map[string][]pulse.SubOption{
		"ordered":  {pulse.StateKeys(signer.Key())},
		"durable":  {pulse.Durable("d"), pulse.StateKeys(signer.Key())},
		"nokeys":   {pulse.Durable("d2")},
		"optedout": {pulse.UnverifiedStateChanges()},
	} {
		t.Run(name, func(t *testing.T) {
			var run stateRun
			s, err := c.Subscribe(ctx, "evt.>", run.handler, append(opts, pulse.OnError(run.onError))...)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"ordered": 5, "durable": 5, "nokeys": 3, "optedout": 6}[name]
			run.waitIDs(t, want)
			time.Sleep(300 * time.Millisecond)
			ids, errs := run.snapshot()
			s.Stop()
			ordinary := 0
			for _, id := range ids {
				if id != "g1" && id != "g2" && id != "unsigned" {
					ordinary++
				}
			}
			if len(ids) != want || (name != "optedout" && ordinary != 3) {
				t.Fatalf("delivered %v (ordinary %d)", ids, ordinary)
			}
			switch name {
			case "nokeys":
				if len(errs) != 1 || !errors.Is(errs[0], pulse.ErrStateKeysMissing) {
					t.Fatalf("errors %v: want ErrStateKeysMissing once", errs)
				}
			case "optedout":
				if len(errs) != 0 {
					t.Fatalf("errors %v", errs)
				}
			default:
				if len(errs) != 1 || !errors.Is(errs[0], pulse.ErrStateUnverified) {
					t.Fatalf("errors %v: want one ErrStateUnverified (the unsigned copy)", errs)
				}
			}
		})
	}
}

// reports collects OnError reports per event id.
type reports struct {
	mu      sync.Mutex
	retried map[string]int // ErrStateUnverified reports that are not ErrStateDropped
	dropped map[string][]error
	other   []error
}

func (r *reports) onError(e pulse.Event, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case errors.Is(err, pulse.ErrStateDropped):
		if r.dropped == nil {
			r.dropped = map[string][]error{}
		}
		r.dropped[e.ID] = append(r.dropped[e.ID], err)
	case errors.Is(err, pulse.ErrStateUnverified):
		if r.retried == nil {
			r.retried = map[string]int{}
		}
		r.retried[e.ID]++
	default:
		r.other = append(r.other, err)
	}
}

func (r *reports) droppedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dropped)
}

func waitDrained(t *testing.T, w *world, consumer string) {
	t.Helper()
	cons, err := w.app.JetStream().Consumer(context.Background(), "EVENTS", consumer)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		info, err := cons.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if info.NumAckPending == 0 && info.NumPending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("consumer: ack pending %d, pending %d", info.NumAckPending, info.NumPending)
		}
	}
}

// A lasting key fetch failure must not stall a mixed durable: more state events than the server's MaxAckPending (1000)
// are nak'd, then termed after StateMaxDeliveries, and the ordinary events behind them are still delivered. Each lost
// event is reported as ErrStateDropped exactly once, after exactly the deliveries NumDelivered counted.
func TestDurableStateNakBoundKeepsMixedConsumerFlowing(t *testing.T) {
	defer pulse.ScaleStateTimes(100)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", append(durableGrants("d"), pub("evt.home.>"))...)
	ctx := context.Background()
	const backlog, maxDel = 1100, 2
	for i := range backlog {
		w.publishState(t, fmt.Sprintf("s%d", i), `{"v":1}`, signer.SignMsg, "")
	}
	for i := range 3 {
		if _, err := w.app.Publish(ctx, "evt.home.door.opened", "home.door.opened.v1", map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	fetch := func(context.Context) ([]pulse.StateKey, error) { return nil, errors.New("keys endpoint down") }
	var run stateRun
	var rep reports
	s, err := c.Subscribe(ctx, "evt.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch),
		pulse.StateMaxDeliveries(maxDel), pulse.OnError(func(e pulse.Event, err error) { run.onError(e, err); rep.onError(e, err) }))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	run.waitIDs(t, 3) // the three ordinary events; no state event verifies
	waitDrained(t, w, s.Consumer())
	rep.mu.Lock()
	defer rep.mu.Unlock()
	if len(rep.other) != 0 {
		t.Fatalf("unexpected reports %v", rep.other)
	}
	if len(rep.dropped) != backlog {
		t.Fatalf("%d events dropped, want %d", len(rep.dropped), backlog)
	}
	for id, errs := range rep.dropped {
		if len(errs) != 1 {
			t.Fatalf("%s: %d ErrStateDropped reports, want exactly one", id, len(errs))
		}
		if want := fmt.Sprintf("after %d deliveries", maxDel); !strings.Contains(errs[0].Error(), want) {
			t.Fatalf("%s: %v: want %q", id, errs[0], want)
		}
		if rep.retried[id] != maxDel-1 { // one nak report per delivery before the last
			t.Fatalf("%s: %d retry reports, want %d", id, rep.retried[id], maxDel-1)
		}
	}
}

// With the default bound, a key rotation that lands inside the refresh window is still delivered: the redeliveries
// reach the next allowed re-fetch. The times are scaled down together, so the ratios are the real ones.
func TestDurableStateRotationInsideRefreshWindowDelivered(t *testing.T) {
	defer pulse.ScaleStateTimes(100)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	stale, _ := statesig.GenerateSigner()
	c := w.client(t, "reader", durableGrants("d")...)
	w.publishState(t, "rotated", `{"v":1}`, signer.SignMsg, "")
	var fetches atomic.Int32
	fetch := func(context.Context) ([]pulse.StateKey, error) {
		if fetches.Add(1) == 1 {
			return []pulse.StateKey{stale.Key()}, nil // just fetched: no re-fetch for a (scaled) minute
		}
		return []pulse.StateKey{stale.Key(), signer.Key()}, nil
	}
	var run stateRun
	var rep reports
	s, err := c.Subscribe(context.Background(), "evt.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch),
		pulse.OnError(rep.onError)) // default StateMaxDeliveries
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if ids := run.waitIDs(t, 1); ids[0] != "rotated" {
		t.Fatalf("delivered %v", ids)
	}
	if rep.droppedCount() != 0 {
		t.Fatal("event dropped")
	}
	if fetches.Load() < 2 {
		t.Fatal("no re-fetch")
	}
}

// A user MaxDeliver lower than StateMaxDeliveries wins, and the final report still comes: the server would stop
// redelivering without a word. This also holds for a state-only filter.
func TestDurableStateMaxDeliverGivesFinalReport(t *testing.T) {
	defer pulse.ScaleStateTimes(100)()
	for _, filter := range []string{"evt.>", "evt.pulse.state.>"} {
		t.Run(filter, func(t *testing.T) {
			w := newWorld(t)
			signer, _ := w.env.Keys.StateSigner()
			c := w.client(t, "reader", durableGrants("d")...)
			w.publishState(t, "lost", `{"v":1}`, signer.SignMsg, "")
			fetch := func(context.Context) ([]pulse.StateKey, error) { return nil, errors.New("keys endpoint down") }
			var run stateRun
			var rep reports
			s, err := c.Subscribe(context.Background(), filter, run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch),
				pulse.MaxDeliver(3), pulse.OnError(rep.onError)) // default StateMaxDeliveries (10)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			for deadline := time.Now().Add(15 * time.Second); rep.droppedCount() == 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no ErrStateDropped report")
				}
			}
			waitDrained(t, w, s.Consumer())
			time.Sleep(300 * time.Millisecond) // a further delivery or report would show by now
			rep.mu.Lock()
			defer rep.mu.Unlock()
			if errs := rep.dropped["lost"]; len(errs) != 1 || !strings.Contains(errs[0].Error(), "after 3 deliveries") {
				t.Fatalf("dropped reports %v", errs)
			}
			if rep.retried["lost"] != 2 {
				t.Fatalf("%d retry reports, want 2", rep.retried["lost"])
			}
		})
	}
}

// MaxDeliver is read from the bound durable's server-side config: a durable created with MaxDeliver(3) and resubscribed
// without the option still reports ErrStateDropped at delivery 3, not at the default 10.
func TestDurableStateMaxDeliverFromServerConfig(t *testing.T) {
	defer pulse.ScaleStateTimes(100)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", durableGrants("d")...)
	ctx := context.Background()
	fetch := func(context.Context) ([]pulse.StateKey, error) { return nil, errors.New("keys endpoint down") }
	var run stateRun
	first, err := c.Subscribe(ctx, "evt.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch), pulse.MaxDeliver(3))
	if err != nil {
		t.Fatal(err)
	}
	first.Stop()
	w.publishState(t, "lost", `{"v":1}`, signer.SignMsg, "")
	var rep reports
	s, err := c.Subscribe(ctx, "evt.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch), pulse.OnError(rep.onError)) // no MaxDeliver
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	for deadline := time.Now().Add(15 * time.Second); rep.droppedCount() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no ErrStateDropped report")
		}
	}
	waitDrained(t, w, s.Consumer())
	time.Sleep(300 * time.Millisecond)
	rep.mu.Lock()
	defer rep.mu.Unlock()
	if errs := rep.dropped["lost"]; len(errs) != 1 || !strings.Contains(errs[0].Error(), "after 3 deliveries") {
		t.Fatalf("dropped reports %v", errs)
	}
}

// The bound holds whatever filter a later Subscribe asks for: the durable keeps its real evt.> filter, so a resubscribe
// with a narrower one still gets the ordinary events, and its unverifiable state events are termed rather than parked.
func TestDurableStateNakBoundIgnoresRequestedFilter(t *testing.T) {
	defer pulse.ScaleStateTimes(100)()
	w := newWorld(t)
	signer, _ := w.env.Keys.StateSigner()
	c := w.client(t, "reader", append(durableGrants("d"), pub("evt.home.>"))...)
	ctx := context.Background()
	fetch := func(context.Context) ([]pulse.StateKey, error) { return nil, errors.New("keys endpoint down") }
	var run stateRun
	first, err := c.Subscribe(ctx, "evt.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch))
	if err != nil {
		t.Fatal(err)
	}
	first.Stop()
	const backlog = 1100
	for i := range backlog {
		w.publishState(t, fmt.Sprintf("s%d", i), `{"v":1}`, signer.SignMsg, "")
	}
	for i := range 3 {
		if _, err := w.app.Publish(ctx, "evt.home.door.opened", "home.door.opened.v1", map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	var rep reports
	s, err := c.Subscribe(ctx, "evt.pulse.state.>", run.handler, pulse.Durable("d"), pulse.StateKeysFunc(fetch),
		pulse.StateMaxDeliveries(2), pulse.OnError(rep.onError))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	run.waitIDs(t, 3)
	waitDrained(t, w, s.Consumer())
	if n := rep.droppedCount(); n != backlog {
		t.Fatalf("%d events dropped, want %d", n, backlog)
	}
}
