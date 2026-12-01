package states

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

func dryEv(seq uint64, subject, typ string, at time.Time) DryEvent {
	return DryEvent{Seq: seq, Subject: subject, Header: nats.Header{"ce-type": {typ}}, Time: at}
}

// The dry run applies §4.1 in memory: clear wins, windows move per event, and a simulated tick follows the newest event
// out of each window.
func TestDryRun(t *testing.T) {
	in := Input{Name: "car.t", Filters: []string{"evt.cars.>"}, Set: "type == 'start'", Clear: "type == 'stop'", Value: "{'n': window.w.count}",
		Initial: []byte(`{"n":0}`), Windows: []Window{{Name: "w", DurationSeconds: 120}}, Enabled: true}
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	res, err := DryRun(context.Background(), in, []DryEvent{
		dryEv(1, "evt.cars.door.opened", "start", t0), dryEv(2, "evt.other.door.opened", "start", t0.Add(time.Second)),
		dryEv(3, "evt.cars.door.opened", "start", t0.Add(10*time.Second)), dryEv(4, "evt.cars.door.opened", "stop", t0.Add(20*time.Second)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range res.Steps {
		got = append(got, s.Outcome)
	}
	if strings.Join(got, ",") != "set,no_match,set,cleared" {
		t.Fatalf("outcomes: %v", got)
	}
	if s := res.Steps[2]; string(s.Value) != `{"n":2}` || s.Windows[0].Count != 2 || !s.Windows[0].Partial {
		t.Fatalf("second set: %+v", s)
	}
	if s := res.Steps[3]; s.Active || string(s.Value) != `{"n":0}` || s.Clear == nil || !*s.Clear {
		t.Fatalf("clear: %+v", s)
	}
	if len(res.Ticks) != 1 || !res.Ticks[0].At.Equal(t0.Add(20*time.Second+2*time.Minute)) || res.Ticks[0].Windows[0].Count != 0 {
		t.Fatalf("ticks: %+v", res.Ticks)
	}

	// Decay: the state stays set after the last start; the tick re-evaluates value with the empty window.
	res, err = DryRun(context.Background(), in, []DryEvent{dryEv(1, "evt.cars.door.opened", "start", t0)})
	if err != nil || len(res.Ticks) != 1 || string(res.Ticks[0].Value) != `{"n":0}` || !res.Ticks[0].Active || !res.Ticks[0].Changed {
		t.Fatalf("decay: %+v %v", res, err)
	}

	// Errors are per event and never quote the payload; the run goes on.
	bad := in
	bad.Set = "int(payload.n) > 0"
	ev := dryEv(1, "evt.cars.door.opened", "start", t0)
	ev.Data = []byte(`{"n":"secret-value"}`)
	if res, err = DryRun(context.Background(), bad, []DryEvent{ev, ev}); err != nil || res.Steps[0].Outcome != OutcomeError || res.Steps[1].Outcome != OutcomeError ||
		strings.Contains(res.Steps[0].Error, "secret-value") {
		t.Fatalf("errors: %+v %v", res, err)
	}

	// Invalid definitions are refused like a create; a cancelled context truncates.
	bad.Set = "nope("
	if _, err = DryRun(context.Background(), bad, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	if err = bad.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("validate: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, err := in.Compile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res, err = c.DryRun(ctx, []DryEvent{ev}); err != nil || !res.Truncated || len(res.Steps) != 0 {
		t.Fatalf("truncated: %+v %v", res, err)
	}
	// Window expressions are checked too.
	in.Windows[0].Where = "nope("
	if err = in.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("window where: %v", err)
	}
}
