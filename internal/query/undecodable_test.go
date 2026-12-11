package query

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/clients"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
)

func undecodableFixture(t *testing.T) (*Engine, jetstream.JetStream, uint64) {
	t.Helper()
	env := natstest.Start(t)
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: env.Layout.DatabaseFile()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := clients.New(db, env.Keys, sysapi.New(env.SysConn()), nil).Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	js, _ := jetstream.New(env.AppConn())
	if _, err := streams.EnsureEvents(ctx, js, 256<<20, false, nil); err != nil {
		t.Fatal(err)
	}
	pub := func(subject string, i int) {
		m := nats.NewMsg(subject)
		m.Data = []byte(fmt.Sprintf(`{"n":%d}`, i))
		m.Header.Set("ce-type", "t.v1")
		if _, err := js.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 3; i++ {
		pub("evt.u.a.one", i)
	}
	natstest.PublishMalformedHeaders(t, env, "evt.u.a.bad", "secret")
	for i := 5; i <= 8; i++ {
		pub("evt.u.a.one", i)
	}
	s, err := js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	for range 100 { // the raw publish has no ack
		info, _ := s.Info(ctx)
		if info.State.Msgs >= 8 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return New(js, 4, DefaultBudget), js, 4
}

func seqs(res *Result) []uint64 {
	var out []uint64
	for _, m := range res.Messages {
		out = append(out, m.Seq)
	}
	return out
}

func equalSeqs(a, b []uint64) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

// One message with an unparsable header block does not fail the page: it is returned as a marked placeholder
// (sequence, stored time and subject, no payload) in place, and the events around it are read.
func TestUndecodableEventIsMarked(t *testing.T) {
	e, _, bad := undecodableFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		r    Request
		want []uint64
	}{
		{"forward", Request{Stream: streams.Events, Dir: Forward}, []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{"backward", Request{Stream: streams.Events, Dir: Backward}, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"forward subject", Request{Stream: streams.Events, Dir: Forward, Subjects: []string{"evt.u.a.>"}}, []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{"backward subject", Request{Stream: streams.Events, Dir: Backward, Subjects: []string{"evt.u.a.bad"}}, []uint64{4}},
		{"forward two subjects", Request{Stream: streams.Events, Dir: Forward, Subjects: []string{"evt.u.a.one", "evt.u.a.bad"}}, []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{"backward two subjects", Request{Stream: streams.Events, Dir: Backward, Subjects: []string{"evt.u.a.one", "evt.u.a.bad"}}, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"forward from after", Request{Stream: streams.Events, Dir: Forward, StartSeq: 3}, []uint64{3, 4, 5, 6, 7, 8}},
		{"backward from after", Request{Stream: streams.Events, Dir: Backward, StartSeq: 6}, []uint64{6, 5, 4, 3, 2, 1}},
		{"other subject only", Request{Stream: streams.Events, Dir: Forward, Subjects: []string{"evt.u.a.one"}}, []uint64{1, 2, 3, 5, 6, 7, 8}},
		{"limit", Request{Stream: streams.Events, Dir: Forward, Limit: 4}, []uint64{1, 2, 3, 4}},
		{"content filter hides it", Request{Stream: streams.Events, Dir: Forward, Type: "t.v1"}, []uint64{1, 2, 3, 5, 6, 7, 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := e.Run(ctx, tc.r)
			if err != nil {
				t.Fatal(err)
			}
			got := seqs(res)
			if !equalSeqs(got, tc.want) {
				t.Fatalf("seqs %v, want %v", got, tc.want)
			}
			if strings.Contains(tc.name, "two subjects") && tc.r.Dir == Forward {
				return // the ordered consumer hands the message over without its headers; it is not marked there
			}
			for _, m := range res.Messages {
				if m.Seq != bad {
					if m.Undecodable || m.Reason != "" {
						t.Fatalf("event %d marked undecodable", m.Seq)
					}
					continue
				}
				if !m.Undecodable || m.Reason != ReasonUndecodable || m.Subject != "evt.u.a.bad" || m.Time.IsZero() || len(m.Data) != 0 || len(m.Headers) != 0 {
					t.Fatalf("placeholder %+v", m)
				}
			}
		})
	}
}

// Paging across the placeholder with cursors visits every event once.
func TestUndecodablePaging(t *testing.T) {
	e, _, _ := undecodableFixture(t)
	for _, dir := range []Direction{Forward, Backward} {
		var all []uint64
		cur := ""
		for range 20 {
			res, err := e.Run(context.Background(), Request{Stream: streams.Events, Dir: dir, Limit: 3, Cursor: cur})
			if err != nil {
				t.Fatalf("%s: %v", dir, err)
			}
			all = append(all, seqs(res)...)
			if cur = res.Next; cur == "" {
				break
			}
		}
		want := []uint64{1, 2, 3, 4, 5, 6, 7, 8}
		if dir == Backward {
			want = []uint64{8, 7, 6, 5, 4, 3, 2, 1}
		}
		if !equalSeqs(all, want) {
			t.Fatalf("%s: paged %v, want %v", dir, all, want)
		}
	}
}

// Reading the undecodable event alone fails with a clear error, and only for that event.
func TestUndecodableSingleGet(t *testing.T) {
	_, js, bad := undecodableFixture(t)
	ctx := context.Background()
	s, _ := js.Stream(ctx, streams.Events)
	_, err := s.GetMsg(ctx, bad)
	t.Logf("get: %T %v", err, err)
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, err := s.GetMsg(ctx, bad+1); err != nil {
		t.Fatalf("neighbour: %v", err)
	}
}
