package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

type stored struct {
	seq     uint64
	subject string
	typ     string
	color   string
	data    string
}

// fixture: 600 events over 3 subjects; every 7th is untyped; payload {"n":i,"color":...}; the time mark sits before #400.
func fixture(t *testing.T) (jetstream.JetStream, []stored, time.Time) {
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
	subjects := []string{"evt.a.x.created", "evt.b.y.updated", "evt.c.z.deleted"}
	colors := []string{"red", "green", "blue", "black"}
	var all []stored
	var mark time.Time
	for i := range 600 {
		if i == 400 {
			time.Sleep(20 * time.Millisecond)
			mark = time.Now()
			time.Sleep(20 * time.Millisecond)
		}
		s := stored{subject: subjects[i%3], color: colors[i%4], data: fmt.Sprintf(`{"n":%d,"color":%q,"nested":{"k":%d}}`, i, colors[i%4], i%5)}
		m := nats.NewMsg(s.subject)
		m.Data = []byte(s.data)
		if i%7 != 0 {
			s.typ = "type." + s.subject[4:5]
			m.Header.Set("ce-type", s.typ)
		}
		m.Header.Set("x-shard", fmt.Sprint(i%2))
		ack, err := js.PublishMsg(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		s.seq = ack.Sequence
		all = append(all, s)
	}
	return js, all, mark
}

func expect(all []stored, keep func(stored) bool, backward bool) []uint64 {
	var out []uint64
	for _, s := range all {
		if keep(s) {
			out = append(out, s.seq)
		}
	}
	if backward {
		slices.Reverse(out)
	}
	return out
}

func pageAll(t *testing.T, e *Engine, r Request) ([]uint64, int) {
	t.Helper()
	var seqs []uint64
	pages := 0
	for {
		res, err := e.Run(context.Background(), r)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		for _, m := range res.Messages {
			seqs = append(seqs, m.Seq)
		}
		if res.Next == "" {
			return seqs, pages
		}
		r.Cursor = res.Next
		if pages > 1000 {
			t.Fatal("paging does not terminate")
		}
	}
}

func TestQueries(t *testing.T) {
	js, all, mark := fixture(t)
	e := New(js, 4, DefaultBudget)
	markSeq := all[400].seq
	cases := []struct {
		name string
		req  Request
		keep func(stored) bool
	}{
		{"forward all", Request{}, func(stored) bool { return true }},
		{"forward one subject", Request{Subjects: []string{"evt.b.y.updated"}}, func(s stored) bool { return s.subject == "evt.b.y.updated" }},
		{"forward wildcard", Request{Subjects: []string{"evt.*.x.>"}}, func(s stored) bool { return s.subject == "evt.a.x.created" }},
		{"forward two subjects (consumer)", Request{Subjects: []string{"evt.a.>", "evt.c.>"}}, func(s stored) bool { return s.subject != "evt.b.y.updated" }},
		{"forward from seq", Request{StartSeq: 590}, func(s stored) bool { return s.seq >= 590 }},
		{"forward from time", Request{StartTime: mark}, func(s stored) bool { return s.seq >= markSeq }},
		{"forward from time two subjects", Request{StartTime: mark, Subjects: []string{"evt.a.>", "evt.b.>"}},
			func(s stored) bool { return s.seq >= markSeq && s.subject != "evt.c.z.deleted" }},
		{"type", Request{Type: "type.a"}, func(s stored) bool { return s.typ == "type.a" }},
		{"untyped", Request{Type: UntypedType}, func(s stored) bool { return s.typ == "" }},
		{"header", Request{Headers: map[string]string{"x-shard": "1"}}, func(s stored) bool { return s.seq%2 == 0 }},
		{"contains", Request{Contains: `"color":"green"`}, func(s stored) bool { return s.color == "green" }},
		{"json path", Request{JSONPath: "nested.k", JSONValue: "3"}, func(s stored) bool { return int(s.seq-1)%5 == 3 }},
		{"combined", Request{Subjects: []string{"evt.a.>"}, Type: "type.a", JSONPath: "color", JSONValue: "red"},
			func(s stored) bool { return s.subject == "evt.a.x.created" && s.typ == "type.a" && s.color == "red" }},
	}
	for _, c := range cases {
		for _, dir := range []Direction{Forward, Backward} {
			for _, limit := range []int{7, 50, 500} {
				t.Run(fmt.Sprintf("%s/%s/%d", c.name, dir, limit), func(t *testing.T) {
					r := c.req
					r.Stream, r.Dir, r.Limit = streams.Events, dir, limit
					if dir == Backward && r.StartSeq != 0 {
						r.StartSeq = 0 // backward start means "end at"; covered separately
					}
					keep := c.keep
					if dir == Backward && c.req.StartSeq != 0 {
						keep = func(stored) bool { return true }
					}
					got, _ := pageAll(t, e, r)
					want := expect(all, keep, dir == Backward)
					if !slices.Equal(got, want) {
						t.Fatalf("got %d seqs %v…, want %d %v…", len(got), head(got), len(want), head(want))
					}
				})
			}
		}
	}
}

func head(s []uint64) []uint64 { return s[:min(len(s), 8)] }

func TestBackwardEndsAt(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 4, DefaultBudget)
	res, err := e.Run(context.Background(), Request{Stream: streams.Events, Dir: Backward, StartSeq: 100, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := []uint64{res.Messages[0].Seq, res.Messages[1].Seq, res.Messages[2].Seq}; !slices.Equal(got, []uint64{100, 99, 98}) {
		t.Fatalf("%v", got)
	}
	if res.FirstSeq != 1 || res.LastSeq != 600 {
		t.Fatalf("bounds %d..%d", res.FirstSeq, res.LastSeq)
	}
}

// A copy published with an extra Nats-Subject header is listed under the subject it is stored under.
func TestStoredSubjectOnRead(t *testing.T) {
	js, _, _ := fixture(t)
	ctx := context.Background()
	const other = "evt.pulse.state.changed.example"
	m := nats.NewMsg("evt.d.copy.created")
	m.Header.Set("Nats-Subject", other)
	m.Data = []byte("{}")
	ack, err := js.PublishMsg(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	e := New(js, 4, DefaultBudget)
	for _, dir := range []Direction{Forward, Backward} {
		res, err := e.Run(ctx, Request{Stream: streams.Events, Dir: dir, StartSeq: ack.Sequence, Limit: 1})
		if err != nil || len(res.Messages) != 1 {
			t.Fatalf("%v: %v %v", dir, res, err)
		}
		if got := res.Messages[0].Subject; got != "evt.d.copy.created" {
			t.Errorf("%v: subject = %q", dir, got)
		}
		if res, err := e.Run(ctx, Request{Stream: streams.Events, Subjects: []string{other}}); err != nil || len(res.Messages) != 0 {
			t.Errorf("%v: copy listed under %s: %v %v", dir, other, res, err)
		}
	}
}

// On the consumer path there is no server-appended Nats-Subject, so a publisher's header must not move a copy to
// another subject.
func TestForwardConsumerIgnoresInjectedSubject(t *testing.T) {
	js, _, _ := fixture(t)
	ctx := context.Background()
	const real, other = "evt.d.copy.created", "evt.pulse.state.changed.example"
	m := nats.NewMsg(real)
	m.Header.Set("Nats-Subject", other)
	m.Data = []byte("{}")
	ack, err := js.PublishMsg(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	e := New(js, 4, DefaultBudget)
	res, err := e.Run(ctx, Request{Stream: streams.Events, StartSeq: ack.Sequence, Subjects: []string{real, other}})
	if err != nil || len(res.Messages) != 1 {
		t.Fatalf("%v %v", res, err)
	}
	if got := res.Messages[0].Subject; got != real {
		t.Errorf("subject = %q, want %q", got, real)
	}
}

func TestCursorTampering(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 4, DefaultBudget)
	ctx := context.Background()
	res, err := e.Run(ctx, Request{Stream: streams.Events, Subjects: []string{"evt.a.>"}, Limit: 5})
	if err != nil || res.Next == "" {
		t.Fatalf("%v", err)
	}
	for name, r := range map[string]Request{
		"other filter":    {Stream: streams.Events, Subjects: []string{"evt.b.>"}, Limit: 5, Cursor: res.Next},
		"other direction": {Stream: streams.Events, Subjects: []string{"evt.a.>"}, Dir: Backward, Limit: 5, Cursor: res.Next},
		"other type":      {Stream: streams.Events, Subjects: []string{"evt.a.>"}, Type: "x", Limit: 5, Cursor: res.Next},
		"garbage":         {Stream: streams.Events, Subjects: []string{"evt.a.>"}, Limit: 5, Cursor: "!!!"},
	} {
		if _, err := e.Run(ctx, r); !errors.Is(err, ErrCursor) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBudgetPartialAndResume(t *testing.T) {
	js, all, _ := fixture(t)
	e := New(js, 4, Budget{MaxMsgs: 100, MaxBytes: 64 << 20, MaxTime: 3 * time.Second})
	r := Request{Stream: streams.Events, Contains: "never-matches", Limit: 10}
	res, err := e.Run(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Partial || res.Reason != "msgs" || res.Next == "" || len(res.Messages) != 0 || res.Scanned != 100 {
		t.Fatalf("%+v", res)
	}
	got, pages := pageAll(t, e, r)
	if len(got) != 0 || pages < len(all)/100 {
		t.Fatalf("resume: %d msgs over %d pages", len(got), pages)
	}
	eb := New(js, 4, Budget{MaxMsgs: 50_000, MaxBytes: 2000, MaxTime: 3 * time.Second})
	res, err = eb.Run(context.Background(), r)
	if err != nil || !res.Partial || res.Reason != "bytes" {
		t.Fatalf("bytes budget: %+v %v", res, err)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 1, DefaultBudget)
	e.sem <- struct{}{} // hold the only slot
	if _, err := e.Run(context.Background(), Request{Stream: streams.Events}); !errors.Is(err, ErrBusy) {
		t.Fatalf("%v", err)
	}
	<-e.sem
}

func TestValidation(t *testing.T) {
	for name, r := range map[string]Request{
		"no stream":          {},
		"bad dir":            {Stream: "EVENTS", Dir: "sideways"},
		"start after end":    {Stream: "EVENTS", StartTime: time.Now(), EndTime: time.Now().Add(-time.Hour)},
		"seq start after to": {Stream: "EVENTS", StartSeq: 9, EndSeq: 3},
		"time and seq fwd":   {Stream: "EVENTS", StartSeq: 3, StartTime: time.Now()},
		"path without value": {Stream: "EVENTS", JSONPath: "a"},
	} {
		if err := r.normalize(); !errors.Is(err, ErrRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSubjectMatches(t *testing.T) {
	for _, c := range []struct {
		f, s string
		ok   bool
	}{
		{"evt.>", "evt.a.b.c", true}, {"evt.>", "evt", false}, {"evt.*.b.c", "evt.a.b.c", true}, {"evt.*.b", "evt.a.b.c", false},
		{"evt.a.b.c", "evt.a.b.c", true}, {"evt.a.b.c", "evt.a.b.d", false}, {"evt.a.>", "evt.a", false},
	} {
		if SubjectMatches(c.f, c.s) != c.ok {
			t.Errorf("%s ~ %s", c.f, c.s)
		}
	}
}

func TestJSONLookup(t *testing.T) {
	data := []byte(`{"a":{"b":[1,{"c":"x"}],"t":true,"n":null}}`)
	for path, want := range map[string]string{"a.b.0": "1", "a.b.1.c": "x", "a.t": "true", "a.n": "null"} {
		if got, ok := jsonLookup(data, path); !ok || got != want {
			t.Errorf("%s = %q %v", path, got, ok)
		}
	}
	for _, p := range []string{"a.z", "a.b.9", "a.b.x", "x"} {
		if _, ok := jsonLookup(data, p); ok {
			t.Errorf("%s found", p)
		}
	}
	if _, ok := jsonLookup([]byte("not json"), "a"); ok {
		t.Error("non-JSON matched")
	}
}

// A copy published with Nats-Sequence and Nats-Time-Stamp headers is listed with the sequence and time it is stored
// with, in both directions and with a cursor boundary.
func TestStoredSequenceAndTimeOnRead(t *testing.T) {
	js, _, _ := fixture(t)
	ctx := context.Background()
	fake := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC).Format(time.RFC3339Nano)
	m := nats.NewMsg("evt.d.copy.created")
	m.Header.Set("Nats-Sequence", "1")
	m.Header.Set("Nats-Time-Stamp", fake)
	m.Data = []byte("{}")
	ack, err := js.PublishMsg(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	e := New(js, 4, DefaultBudget)
	for _, dir := range []Direction{Forward, Backward} {
		res, err := e.Run(ctx, Request{Stream: streams.Events, Dir: dir, StartSeq: ack.Sequence, Subjects: []string{"evt.d.copy.created"}, Limit: 5})
		if err != nil || len(res.Messages) != 1 {
			t.Fatalf("%v: %v %v", dir, res, err)
		}
		if got := res.Messages[0]; got.Seq != ack.Sequence || got.Time.Year() == 2001 {
			t.Errorf("%v: seq = %d (want %d), time = %v", dir, got.Seq, ack.Sequence, got.Time)
		}
	}
}

func TestStoredSequenceAndTime(t *testing.T) {
	h := nats.Header{"Nats-Sequence": {"1", "42"}, "Nats-Time-Stamp": {"2001-02-03T04:05:06Z", "2026-01-02T03:04:05Z"}}
	if got := StoredSequence(7, h); got != 42 {
		t.Errorf("seq = %d, want the last value", got)
	}
	if got := StoredTime(time.Time{}, h); got.Year() != 2026 {
		t.Errorf("time = %v, want the last value", got)
	}
	if got := StoredSequence(7, nats.Header{}); got != 7 {
		t.Errorf("no header: seq = %d", got)
	}
	if got := StoredTime(time.Unix(5, 0), nats.Header{"Nats-Time-Stamp": {"bad"}}); !got.Equal(time.Unix(5, 0)) {
		t.Errorf("bad header: time = %v", got)
	}
}

func TestStoredSubject(t *testing.T) {
	h := nats.Header{"Nats-Subject": {"evt.copy.x.y", "evt.real.x.y"}}
	if got := StoredSubject("fallback", h); got != "evt.real.x.y" {
		t.Errorf("subject = %q, want the last value", got)
	}
	if got := StoredSubject("fallback", nats.Header{}); got != "fallback" {
		t.Errorf("no header: subject = %q", got)
	}
}

func TestMessageSize(t *testing.T) {
	h := nats.Header{"ce-type": {"home.door.opened.v1"}, "x": {"a", "bc"}}
	// subject 20 + payload 16 + "ce-type" 7 + 19 + "x" 1 + 1 + 2
	if got := MessageSize("evt.home.door.opened", h, []byte(`{"door":"front"}`)); got != 66 {
		t.Errorf("size = %d, want 66", got)
	}
	if got := MessageSize("evt.a.b.c", nil, nil); got != 9 {
		t.Errorf("no headers or payload: size = %d, want 9", got)
	}
}

// Bounds by stream time and sequence, both directions, across cursor pages.
func TestBounds(t *testing.T) {
	js, all, mark := fixture(t)
	e := New(js, 4, DefaultBudget)
	markSeq := all[400].seq
	endMark := mark.Add(-time.Millisecond) // between #399 and #400: events before the mark
	cases := []struct {
		name string
		req  Request
		keep func(stored) bool
	}{
		{"end seq", Request{EndSeq: 123}, func(s stored) bool { return s.seq <= 123 }},
		{"end seq two subjects", Request{EndSeq: 123, Subjects: []string{"evt.a.>", "evt.c.>"}}, func(s stored) bool { return s.seq <= 123 && s.subject != "evt.b.y.updated" }},
		{"end time", Request{EndTime: endMark}, func(s stored) bool { return s.seq < markSeq }},
		{"end time one subject", Request{EndTime: endMark, Subjects: []string{"evt.b.y.updated"}}, func(s stored) bool { return s.seq < markSeq && s.subject == "evt.b.y.updated" }},
		{"end time two subjects", Request{EndTime: endMark, Subjects: []string{"evt.a.>", "evt.b.>"}}, func(s stored) bool { return s.seq < markSeq && s.subject != "evt.c.z.deleted" }},
		{"end time before everything", Request{EndTime: mark.Add(-24 * time.Hour)}, func(stored) bool { return false }},
		{"end time after everything", Request{EndTime: time.Now().Add(time.Hour)}, func(stored) bool { return true }},
		{"start and end time", Request{StartTime: mark.Add(-time.Hour), EndTime: endMark}, func(s stored) bool { return s.seq < markSeq }},
		{"start time past end seq", Request{StartTime: mark, EndSeq: 300}, func(stored) bool { return false }},
		{"start time with end seq", Request{StartTime: mark, EndSeq: 500}, func(s stored) bool { return s.seq >= markSeq && s.seq <= 500 }},
		{"filtered and bounded", Request{Type: "type.a", EndSeq: 200}, func(s stored) bool { return s.typ == "type.a" && s.seq <= 200 }},
	}
	for _, c := range cases {
		for _, dir := range []Direction{Forward, Backward} {
			for _, limit := range []int{5, 500} {
				t.Run(fmt.Sprintf("%s/%s/%d", c.name, dir, limit), func(t *testing.T) {
					r := c.req
					r.Stream, r.Dir, r.Limit = streams.Events, dir, limit
					got, _ := pageAll(t, e, r)
					want := expect(all, c.keep, dir == Backward)
					if !slices.Equal(got, want) {
						t.Fatalf("got %d seqs %v…, want %d %v…", len(got), head(got), len(want), head(want))
					}
				})
			}
		}
	}
}

func TestBoundsStartSeqAndEndSeqBackward(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 4, DefaultBudget)
	res, err := e.Run(context.Background(), Request{Stream: streams.Events, Dir: Backward, StartSeq: 100, EndSeq: 50, Limit: 2})
	if err != nil || len(res.Messages) != 2 || res.Messages[0].Seq != 50 || res.Messages[1].Seq != 49 {
		t.Fatalf("%+v %v", res, err)
	}
	if res.ScannedSeq != 49 || res.Next == "" {
		t.Fatalf("scanned %d next %q", res.ScannedSeq, res.Next)
	}
}

// A cursor is bound to the bounds of its query.
func TestBoundsCursorMismatch(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 4, DefaultBudget)
	r := Request{Stream: streams.Events, Limit: 3, EndSeq: 100}
	res, err := e.Run(context.Background(), r)
	if err != nil || res.Next == "" {
		t.Fatalf("%+v %v", res, err)
	}
	r.EndSeq, r.Cursor = 101, res.Next
	if _, err := e.Run(context.Background(), r); !errors.Is(err, ErrCursor) {
		t.Fatalf("%v", err)
	}
}

// A partial page reports how far the scan got in both directions, and a bound ends paging.
func TestScannedSeq(t *testing.T) {
	js, _, _ := fixture(t)
	e := New(js, 4, Budget{MaxMsgs: 100, MaxBytes: 64 << 20, MaxTime: 3 * time.Second})
	for _, tc := range []struct {
		dir     Direction
		endSeq  uint64
		scanned uint64
	}{{Forward, 0, 100}, {Backward, 0, 345}, {Forward, 40, 40}, {Backward, 700, 345}} {
		res, err := e.Run(context.Background(), Request{Stream: streams.Events, Dir: tc.dir, EndSeq: tc.endSeq, Contains: "never-matches", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if res.ScannedSeq != tc.scanned {
			t.Errorf("%s end %d: scanned_seq %d, want %d (%+v)", tc.dir, tc.endSeq, res.ScannedSeq, tc.scanned, res)
		}
		if tc.endSeq == 40 && (res.Next != "" || res.Partial) {
			t.Errorf("bound should end the scan: %+v", res)
		}
	}
}
