package pulse_test

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/pkg/pulse"
)

// waitPending polls Subscription.Pending until it reports want.
func waitPending(t *testing.T, s *pulse.Subscription, want uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := s.Pending(context.Background())
		if err == nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Pending = %d (err %v), want %d", got, err, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Pending counts, in consumer sequences, what the subscription has not finished: an event held in the handler keeps
// it above 0; other subjects and a start past the end never count.
func TestSubscriptionPending(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	c := w.client(t, "pender", pub("evt.home.>"), pub("evt.other.>"), sub("evt.home.>"),
		natsauth.Grant{Action: natsauth.ActDurable, Subject: "evt.home.>", Name: "p"})
	for _, subj := range []string{"evt.other.x.a", "evt.home.door.a", "evt.home.door.b", "evt.other.x.b", "evt.home.door.c"} {
		if _, err := c.Publish(ctx, subj, "test.v1", map[string]int{}); err != nil {
			t.Fatal(err)
		}
	}

	gate := make(chan struct{})
	got := make(chan uint64, 8)
	s, err := c.Subscribe(ctx, "evt.home.>", func(_ context.Context, e pulse.Event) error {
		<-gate
		got <- e.Sequence
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	// Whether the first event is still on its way or held in the handler, all three are unfinished.
	if n, err := s.Pending(ctx); err != nil || n != 3 {
		t.Fatalf("held in the handler: Pending = %d, %v; want 3", n, err)
	}
	close(gate)
	for range 3 {
		<-got
	}
	waitPending(t, s, 0)

	// Nothing to deliver: past the end, and a filter matching nothing stored, are 0 from the start.
	for _, tc := range []struct {
		filter string
		opt    pulse.SubOption
	}{{"evt.home.>", pulse.FromSeq(1000)}, {"evt.home.none.>", pulse.FromSeq(1)}} {
		s2, err := c.Subscribe(ctx, tc.filter, func(context.Context, pulse.Event) error { return nil }, tc.opt)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := s2.Pending(ctx); err != nil || n != 0 {
			t.Errorf("%s: Pending = %d, %v; want 0", tc.filter, n, err)
		}
		s2.Stop()
	}

	// Durable: counts unacknowledged deliveries; 0 once everything is acked.
	// One delivery is held in the handler, so it stays unacknowledged and Pending must stay above 0.
	hold := make(chan struct{})
	d, err := c.Subscribe(ctx, "evt.home.>", func(_ context.Context, e pulse.Event) error {
		if e.Sequence == 5 { // the last matching event
			<-hold
		}
		got <- e.Sequence
		return nil
	}, pulse.Durable("p"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	if n, err := d.Pending(ctx); err != nil || n == 0 {
		t.Fatalf("durable, one delivery held: Pending = %d, %v; want > 0", n, err)
	}
	for range 2 {
		<-got
	}
	if n, err := d.Pending(ctx); err != nil || n == 0 {
		t.Fatalf("durable, one delivery unacked: Pending = %d, %v; want > 0", n, err)
	}
	close(hold)
	for range 1 {
		<-got
	}
	waitPending(t, d, 0)
}
