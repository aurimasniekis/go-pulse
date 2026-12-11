package query

import (
	"context"
	"fmt"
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

// layoutFixture stores one event per entry of kinds, in order: "one" and "other" are decodable events on different
// subjects (types t.v1 and t.v2), "bad" has a malformed header block. It returns the engine and each event's stored
// time, indexed by sequence (index 0 unused).
func layoutFixture(t *testing.T, kinds []string) (*Engine, []time.Time) {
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
	s, err := js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	for i, k := range kinds {
		time.Sleep(3 * time.Millisecond)
		if k == "bad" {
			natstest.PublishMalformedHeaders(t, env, "evt.u.a.bad", "secret")
			for range 100 { // the raw publish has no ack
				if info, _ := s.Info(ctx); info.State.Msgs >= uint64(i+1) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			continue
		}
		subject, typ := "evt.u.a.one", "t.v1"
		if k == "other" {
			subject, typ = "evt.u.b.other", "t.v2"
		}
		m := nats.NewMsg(subject)
		m.Data = []byte(fmt.Sprintf(`{"n":%d}`, i))
		m.Header.Set("ce-type", typ)
		if _, err := js.PublishMsg(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	e := New(js, 4, DefaultBudget)
	times := []time.Time{{}}
	for i := range kinds {
		seq, _, tm, err := e.rawGet(ctx, streams.Events, uint64(i+1), "")
		if err != nil || seq != uint64(i+1) {
			t.Fatalf("raw get %d: %d %v", i+1, seq, err)
		}
		times = append(times, tm)
	}
	return e, times
}

// 1 ok, 2 bad, 3 other, 4 bad, 5 ok, 6 bad, 7 bad, 8 ok: adjacent bad events (6, 7), bad events separated by a
// decodable event that the subject filter hides (2, 3, 4) and by one that stays (4, 5, 6).
var mixedLayout = []string{"one", "bad", "other", "bad", "one", "bad", "bad", "one"}

func runWithin(t *testing.T, e *Engine, r Request) *Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	res, err := e.Run(ctx, r)
	if err != nil {
		t.Fatalf("%+v: %v", r, err)
	}
	if res.Partial || time.Since(start) > 5*time.Second {
		t.Fatalf("%+v: ran to a budget (partial=%v reason=%q scanned=%d)", r, res.Partial, res.Reason, res.Scanned)
	}
	return res
}

// Newest first, adjacent or separated undecodable events are each listed once and the page ends.
func TestUndecodableBackwardAdjacent(t *testing.T) {
	e, _ := layoutFixture(t, mixedLayout)
	for _, tc := range []struct {
		name string
		r    Request
		want []uint64
	}{
		{"unfiltered", Request{Stream: streams.Events, Dir: Backward}, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"subject", Request{Stream: streams.Events, Dir: Backward, Subjects: []string{"evt.u.a.>"}}, []uint64{8, 7, 6, 5, 4, 2, 1}},
		{"content filter", Request{Stream: streams.Events, Dir: Backward, Type: "t.v1"}, []uint64{8, 5, 1}},
		{"subject and content filter", Request{Stream: streams.Events, Dir: Backward, Subjects: []string{"evt.u.a.>"}, Type: "t.v1"}, []uint64{8, 5, 1}},
		{"from the adjacent pair", Request{Stream: streams.Events, Dir: Backward, StartSeq: 7}, []uint64{7, 6, 5, 4, 3, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runWithin(t, e, tc.r)
			if got := seqs(res); !equalSeqs(got, tc.want) {
				t.Fatalf("seqs %v, want %v", got, tc.want)
			}
			for _, m := range res.Messages {
				bad := m.Seq == 2 || m.Seq == 4 || m.Seq == 6 || m.Seq == 7
				if m.Undecodable != bad {
					t.Fatalf("event %d: undecodable=%v", m.Seq, m.Undecodable)
				}
			}
			if res.Next != "" {
				t.Fatalf("a page that read the whole stream has a cursor: %q", res.Next)
			}
		})
	}
}

// Paging newest first with small pages visits every event once and each cursor continues where the page stopped.
func TestUndecodableBackwardPaging(t *testing.T) {
	e, _ := layoutFixture(t, mixedLayout)
	for _, tc := range []struct {
		name  string
		r     Request
		limit int
		want  []uint64
	}{
		{"unfiltered 1", Request{Stream: streams.Events, Dir: Backward}, 1, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"unfiltered 2", Request{Stream: streams.Events, Dir: Backward}, 2, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"unfiltered 3", Request{Stream: streams.Events, Dir: Backward}, 3, []uint64{8, 7, 6, 5, 4, 3, 2, 1}},
		{"subject 2", Request{Stream: streams.Events, Dir: Backward, Subjects: []string{"evt.u.a.>"}}, 2, []uint64{8, 7, 6, 5, 4, 2, 1}},
		{"content filter 1", Request{Stream: streams.Events, Dir: Backward, Type: "t.v1"}, 1, []uint64{8, 5, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var all []uint64
			r := tc.r
			r.Limit = tc.limit
			for range 20 {
				res := runWithin(t, e, r)
				all = append(all, seqs(res)...)
				if res.Next == "" {
					break
				}
				r.Cursor = res.Next
			}
			if !equalSeqs(all, tc.want) {
				t.Fatalf("paged %v, want %v", all, tc.want)
			}
		})
	}
}

// A start or end time that lands on an undecodable event does not fail the page.
func TestUndecodableTimeBounds(t *testing.T) {
	e, tm := layoutFixture(t, mixedLayout)
	a := []string{"evt.u.a.>"}
	for _, tc := range []struct {
		name string
		r    Request
		want []uint64
	}{
		{"forward start on bad", Request{Stream: streams.Events, Dir: Forward, StartTime: tm[2]}, []uint64{2, 3, 4, 5, 6, 7, 8}},
		{"forward start on bad, subject", Request{Stream: streams.Events, Dir: Forward, Subjects: a, StartTime: tm[6]}, []uint64{6, 7, 8}},
		{"forward start on adjacent bad", Request{Stream: streams.Events, Dir: Forward, StartTime: tm[7]}, []uint64{7, 8}},
		{"forward start between", Request{Stream: streams.Events, Dir: Forward, StartTime: tm[2].Add(time.Nanosecond)}, []uint64{3, 4, 5, 6, 7, 8}},
		{"forward end before bad", Request{Stream: streams.Events, Dir: Forward, EndTime: tm[1]}, []uint64{1}},
		{"forward end on bad", Request{Stream: streams.Events, Dir: Forward, EndTime: tm[4]}, []uint64{1, 2, 3, 4}},
		{"forward end before bad, subject", Request{Stream: streams.Events, Dir: Forward, Subjects: a, EndTime: tm[5]}, []uint64{1, 2, 4, 5}},
		{"backward start on bad", Request{Stream: streams.Events, Dir: Backward, StartTime: tm[4]}, []uint64{8, 7, 6, 5, 4}},
		{"backward start on bad, subject", Request{Stream: streams.Events, Dir: Backward, Subjects: a, StartTime: tm[2]}, []uint64{8, 7, 6, 5, 4, 2}},
		{"backward end before bad", Request{Stream: streams.Events, Dir: Backward, EndTime: tm[5]}, []uint64{6, 5, 4, 3, 2, 1}[1:]},
		{"backward end on bad", Request{Stream: streams.Events, Dir: Backward, EndTime: tm[6]}, []uint64{6, 5, 4, 3, 2, 1}},
		{"range between bad events", Request{Stream: streams.Events, Dir: Forward, StartTime: tm[2], EndTime: tm[6]}, []uint64{2, 3, 4, 5, 6}},
		{"start after the end of the stream", Request{Stream: streams.Events, Dir: Forward, StartTime: tm[8].Add(time.Hour)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runWithin(t, e, tc.r)
			if got := seqs(res); !equalSeqs(got, tc.want) {
				t.Fatalf("seqs %v, want %v", got, tc.want)
			}
		})
	}
}
