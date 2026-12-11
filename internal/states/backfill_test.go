package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/streams"
)

// Backfill tests (docs/design/states.md §5.4, §5.7.4): the newest message per subject, replay, window rebuilds, the
// caps, the persistent request across crashes, and exactly once at the hand-over under concurrent publishes.

// backfilled waits until the state's backfill request is gone and the engine has none left.
func (f *efx) backfilled(t *testing.T, r *running, svc *Service, id string) *State {
	t.Helper()
	var st *State
	f.waitFor(t, "backfill done", func() bool {
		var err error
		st, err = svc.Get(context.Background(), id)
		return err == nil && !st.Backfilling && r.e.Status().Backfills == 0
	})
	return st
}

// background publishes empty events to subject every interval until the returned stop is called, which returns their
// sequences in order. With a pacer, it also waits for the catch-up while one runs (see pacer).
func (f *efx) background(t *testing.T, subject string, every time.Duration, p *pacer) func() []uint64 {
	t.Helper()
	var mu sync.Mutex
	var seqs []uint64
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if p != nil && !p.take(stop) {
				done <- nil
				return
			}
			ack, err := f.js.Publish(context.Background(), subject, nil)
			if err != nil {
				done <- err
				return
			}
			mu.Lock()
			seqs = append(seqs, ack.Sequence)
			mu.Unlock()
			time.Sleep(every)
		}
	}()
	return func() []uint64 {
		t.Helper()
		close(stop)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seqs)
	}
}

// pacer ties a background publisher to a catch-up's progress: while a catch-up runs, each event published needs two
// messages applied by the catch-up first. A catch-up hands over only once it has applied everything the live engine
// processed, so against a publisher at a fixed rate it must apply messages faster than they are published. Its cost
// per message depends on the machine (a loaded CI runner under -race is several times slower) and, for a list value,
// grows with every event; once the publisher is faster, the catch-up never reaches the live position and only the
// time cap (BackfillMaxTime, far beyond the tests' waits) ends it. Paced, the catch-up gains on the live position on
// any machine, and events still arrive before, during and after it.
type pacer struct {
	credits atomic.Int64 // catch-up messages applied and not yet spent on a publish
	running atomic.Bool  // a catch-up runs (between its start and its end)
}

// applied is EngineOptions.backfillMsg: the catch-up applied a message.
func (p *pacer) applied() { p.credits.Add(1) }

// event follows EngineOptions.backfillEvent.
func (p *pacer) event(kind string) {
	switch kind {
	case "start", "restart":
		p.running.Store(true)
	case "handover", "cancel", "fallback":
		p.running.Store(false)
	}
}

// take waits until the publisher may publish once more; false when stop closed first.
func (p *pacer) take(stop <-chan struct{}) bool {
	for p.running.Load() && p.credits.Load() < 2 {
		select {
		case <-stop:
			return false
		case <-time.After(time.Millisecond):
		}
	}
	if p.running.Load() {
		p.credits.Add(-2)
	}
	return true
}

func seqList(t *testing.T, raw json.RawMessage) []uint64 {
	t.Helper()
	var out []uint64
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("value %s: %v", raw, err)
	}
	return out
}

func updateState(t *testing.T, svc *Service, id string, mutate func(*Input)) *State {
	t.Helper()
	st, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	in := Input{Name: st.Name, Description: st.Description, Filters: st.Filters, Set: st.Set, Clear: st.Clear, Value: st.Value,
		Initial: st.Initial, TTLSeconds: st.TTLSeconds, Visibility: st.Visibility, PublicTimes: st.PublicTimes,
		Windows: slices.Clone(st.Windows), Backfill: st.Backfill, BackfillSeconds: st.BackfillSeconds, ChangeEvents: st.ChangeEvents,
		Enabled: st.Enabled, Version: st.Version}
	mutate(&in)
	out, err := svc.Update(context.Background(), id, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func windowStatus(t *testing.T, svc *Service, id, name string) WindowStatus {
	t.Helper()
	ws, err := svc.Windows(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.Name == name {
			return w
		}
	}
	t.Fatalf("no window %s", name)
	return WindowStatus{}
}

// counterValue reads a counter from pulsed's metrics registry.
func counterValue(t *testing.T, name string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	return 0
}

// recorder collects the engine's catch-up events.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(kind, _ string) {
	r.mu.Lock()
	r.events = append(r.events, kind)
	r.mu.Unlock()
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *recorder) has(kind string) bool { return slices.Contains(r.list(), kind) }

// backfill: last re-derives the value from the newest message of each subject up to the checkpoint, in sequence order,
// using the stored subject (a publisher's Nats-Subject header does not count).
func TestBackfillLast(t *testing.T) {
	f := setupEngine(t)
	f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	f.pub(t, "evt.car.driving.stopped", "")
	m := nats.NewMsg("evt.car.driving.started")
	m.Data = []byte(`{"trip":"b"}`)
	m.Header.Set("Nats-Subject", "evt.car.driving.stopped") // forged: direct get appends the stored subject after it
	ack, err := f.js.PublishMsg(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{})
	in := carDef()
	in.Value = "{'driving': true, 'trip': payload?.trip ?? '', 'subject': subject, 'hdr': headers['Nats-Subject'] ?? ''}"
	car := f.create(t, f.svc, in)
	st := f.backfilled(t, r, f.svc, car.ID)
	c := st.Current
	if !c.Active || c.SourceSeq != int64(ack.Sequence) || c.Matched != 2 || c.cause != CauseBackfill || c.BackfillNote != "" { //nolint:gosec // small
		t.Fatalf("%+v (%s)", c, c.cause)
	}
	if want := `{"driving":true,"hdr":"","subject":"evt.car.driving.started","trip":"b"}`; string(c.Value) != want {
		t.Fatalf("value %s, want %s", c.Value, want)
	}
	// Live events after the hand-over apply once.
	s := f.pub(t, "evt.car.driving.stopped", "")
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, car.ID); c.Active || c.Matched != 3 {
		t.Fatalf("after stop: %+v", c)
	}
}

// backfill: none starts from the initial value; history is not read.
func TestBackfillNone(t *testing.T) {
	f := setupEngine(t)
	f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	r := f.run(t, f.svc, EngineOptions{})
	in := carDef()
	in.Backfill = BackfillNone
	car := f.create(t, f.svc, in)
	if car.Backfilling {
		t.Fatal("a state with backfill none and no window has no backfill to run")
	}
	if c := car.Current; c.Active || c.Matched != 0 || string(c.Value) != `{"driving":false}` {
		t.Fatalf("%+v", c)
	}
	// Live events apply; a rule change re-derives with none too: the state starts again from its (new) initial value.
	s := f.pub(t, "evt.car.driving.started", `{"trip":"b"}`)
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, car.ID); !c.Active || c.Matched != 1 {
		t.Fatalf("live: %+v", c)
	}
	updateState(t, f.svc, car.ID, func(in *Input) { in.Initial = json.RawMessage(`{"driving":null}`) })
	st := f.backfilled(t, r, f.svc, car.ID)
	if c := st.Current; c.Active || string(c.Value) != `{"driving":null}` || c.cause != CauseBackfill {
		t.Fatalf("after the change: %+v", c)
	}
}

// TTL applies to the backfilled event's stream time: a state whose last set is older than its TTL comes out cleared,
// at the expiry.
func TestBackfillLastTTL(t *testing.T) {
	f := setupEngine(t)
	s := f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	stream, err := f.js.Stream(context.Background(), streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := stream.GetMsg(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour)
	r := f.run(t, f.svc, EngineOptions{})
	in := carDef()
	in.TTLSeconds = 60
	car := f.create(t, f.svc, in)
	f.backfilled(t, r, f.svc, car.ID)
	if en, ok := r.e.Lookup("car.driving"); !ok || en.Active {
		t.Fatalf("read: %+v", en)
	}
	f.waitFor(t, "TTL clear", func() bool { return !get(t, f.svc, car.ID).Active })
	c := get(t, f.svc, car.ID)
	if want := raw.Time.Add(time.Minute).UnixMilli(); c.Since.UnixMilli() != want || c.cause != CauseTTL || c.SourceSeq != int64(s) { //nolint:gosec // small
		t.Fatalf("%+v (%s), want since %d", c, c.cause, want)
	}
}

// More than MaxLastSubjects subjects: nothing is applied, the state starts from its initial value and the note says
// why. Both the batch cut (1 001 subjects) and the server's refusal (more than 1 024) are reported.
func TestBackfillSubjectCap(t *testing.T) {
	for _, n := range []int{MaxLastSubjects + 1, 1030} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			f := setupEngine(t)
			for i := range n {
				if _, err := f.js.PublishAsync(fmt.Sprintf("evt.many.s.%d", i), []byte("1")); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-f.js.PublishAsyncComplete():
			case <-time.After(30 * time.Second):
				t.Fatal("publish")
			}
			r := f.run(t, f.svc, EngineOptions{})
			before := counterValue(t, "pulse_state_backfill_partial_total")
			st := f.create(t, f.svc, Input{Name: "many", Filters: []string{"evt.many.s.*"}, Value: "'seen'", Initial: json.RawMessage(`"none"`)})
			st = f.backfilled(t, r, f.svc, st.ID)
			if c := st.Current; c.Active || string(c.Value) != `"none"` || !strings.Contains(c.BackfillNote, "more than 1000 subjects") {
				t.Fatalf("%+v", c)
			}
			if counterValue(t, "pulse_state_backfill_partial_total") <= before {
				t.Fatal("the partial backfill was not counted")
			}
		})
	}
}

// The admin-triggered backfill re-derives the value and is audited; a disabled state is refused.
func TestBackfillAdmin(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	r := f.run(t, f.svc, EngineOptions{})
	car := f.create(t, f.svc, carDef())
	f.backfilled(t, r, f.svc, car.ID)
	if _, err := f.svc.Reset(ctx, car.ID, admin); err != nil {
		t.Fatal(err)
	}
	if c := get(t, f.svc, car.ID); c.Active {
		t.Fatalf("after reset: %+v", c)
	}
	if _, err := f.svc.Backfill(ctx, car.ID, admin); err != nil {
		t.Fatal(err)
	}
	st := f.backfilled(t, r, f.svc, car.ID)
	if c := st.Current; !c.Active || !strings.Contains(string(c.Value), `"trip":"a"`) || c.cause != CauseBackfill {
		t.Fatalf("after backfill: %+v", c)
	}
	var n int
	if err := f.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'state.backfill' AND target = ?", car.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit entries: %d (%v)", n, err)
	}
	updateState(t, f.svc, car.ID, func(in *Input) { in.Enabled = false })
	if _, err := f.svc.Backfill(ctx, car.ID, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("disabled: %v", err)
	}
	if _, err := f.svc.Backfill(ctx, "nope", admin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

// last, under concurrent publishes: the newest message up to the checkpoint, then every later event exactly once.
func TestBackfillLastExactlyOnce(t *testing.T) {
	f := setupEngine(t)
	var all []uint64
	for range 30 {
		all = append(all, f.pub(t, "evt.seq.a", ""))
	}
	r := f.run(t, f.svc, EngineOptions{})
	stop := f.background(t, "evt.seq.a", 2*time.Millisecond, nil) // backfill "last" runs on the loop: no catch-up
	time.Sleep(30 * time.Millisecond)
	st := f.create(t, f.svc, Input{Name: "seq.last", Filters: []string{"evt.seq.*"}, Value: "concat(state.value ?? [], [seq])",
		Initial: json.RawMessage("[]")})
	f.backfilled(t, r, f.svc, st.ID)
	time.Sleep(100 * time.Millisecond)
	all = append(all, stop()...)
	f.caughtUp(t, r, all[len(all)-1])
	got := seqList(t, get(t, f.svc, st.ID).Value)
	i := slices.Index(all, got[0])
	if i < 0 {
		t.Fatalf("first value %d is not a published sequence", got[0])
	}
	if want := all[i:]; !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v (no gap, no double)", got, want)
	}
}

// replay rebuilds the reducer of §4.3 (b) exactly from its range.
func TestBackfillReplayCounter(t *testing.T) {
	f := setupEngine(t)
	for _, s := range []string{"started", "started", "stopped", "started", "started", "stopped"} {
		f.pub(t, "evt.office.room."+s, "")
	}
	r := f.run(t, f.svc, EngineOptions{})
	st := f.create(t, f.svc, Input{Name: "spaces.active", Filters: []string{"evt.office.room.started", "evt.office.room.stopped"},
		Value: "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))", Initial: json.RawMessage("0"),
		Backfill: BackfillReplay, BackfillSeconds: MaxBackfillSeconds})
	st = f.backfilled(t, r, f.svc, st.ID)
	if c := st.Current; string(c.Value) != "2" || c.Matched != 6 || c.BackfillNote != "" {
		t.Fatalf("%+v", c)
	}
}

// The catch-up's hand-over at the checkpoint applies every sequence exactly once while events keep arriving: a slow
// catch-up, a publisher running before, during and after it. The publisher is paced on the catch-up (see pacer); the
// "slower than the publisher" case is a catch-up that takes longer per message than the publisher's interval, as on a
// loaded runner, which an unpaced publisher never lets catch up.
func TestBackfillReplayExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		perMsg time.Duration
	}{{"faster than the publisher", time.Millisecond}, {"slower than the publisher", 8 * time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupEngine(t)
			var all []uint64
			for range 150 {
				all = append(all, f.pub(t, "evt.seq.a", ""))
			}
			var rec recorder
			var p pacer
			r := f.run(t, f.svc, EngineOptions{backfillMsg: func() { p.applied(); time.Sleep(tc.perMsg) },
				backfillEvent: func(kind, id string) { rec.add(kind, id); p.event(kind) }})
			stop := f.background(t, "evt.seq.a", 5*time.Millisecond, &p)
			st := f.create(t, f.svc, Input{Name: "seq.replay", Filters: []string{"evt.seq.*"}, Value: "concat(state.value ?? [], [seq])",
				Initial: json.RawMessage("[]"), Backfill: BackfillReplay, BackfillSeconds: 600})
			f.backfilled(t, r, f.svc, st.ID)
			time.Sleep(100 * time.Millisecond)
			all = append(all, stop()...)
			f.caughtUp(t, r, all[len(all)-1])
			if got := seqList(t, get(t, f.svc, st.ID).Value); !slices.Equal(got, all) {
				t.Fatalf("got %d sequences %v\nwant %d %v", len(got), got, len(all), all)
			}
			if !rec.has("handover") {
				t.Fatalf("no catch-up hand-over: %v", rec.list())
			}
		})
	}
}

// Windows: create rebuilds them from the stream; a change to one window's definition rebuilds only that window (the
// other keeps its buckets and complete_from), and the value keeps counting every event exactly once.
func TestBackfillWindowChangeRebuildsOnlyThatWindow(t *testing.T) {
	f := setupEngine(t)
	for i := range 10 {
		f.pub(t, "evt.door.x", fmt.Sprintf(`{"k":%d}`, i%2))
	}
	r := f.run(t, f.svc, EngineOptions{})
	st := f.create(t, f.svc, Input{Name: "door.two", Filters: []string{"evt.door.*"},
		Windows: []Window{{Name: "a", DurationSeconds: 600}, {Name: "b", DurationSeconds: 600}},
		Value:   "[window.a.count, window.b.count, window.a.partial, window.b.partial]", Backfill: BackfillReplay})
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[10,10,false,false]" {
		t.Fatalf("after create: %s", v)
	}
	a0 := windowStatus(t, f.svc, st.ID, "a")
	bucketsA, err := f.svc.Buckets(context.Background(), st.ID, "a")
	if err != nil {
		t.Fatal(err)
	}
	s := f.pub(t, "evt.door.x", `{"k":1}`)
	f.caughtUp(t, r, s)
	updateState(t, f.svc, st.ID, func(in *Input) { in.Windows[1].Where = "payload?.k == 1" })
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[11,6,false,false]" {
		t.Fatalf("after the change: %s", v)
	}
	if a1 := windowStatus(t, f.svc, st.ID, "a"); a1.CompleteFrom != a0.CompleteFrom {
		t.Fatalf("window a was rebuilt: complete_from %d, was %d", a1.CompleteFrom, a0.CompleteFrom)
	}
	if b := windowStatus(t, f.svc, st.ID, "b"); b.CompleteFrom <= a0.CompleteFrom {
		t.Fatalf("window b was not rebuilt: complete_from %d", b.CompleteFrom)
	}
	bucketsA1, _ := f.svc.Buckets(context.Background(), st.ID, "a")
	if sum := func(bs []Bucket) (n int64) {
		for _, b := range bs {
			n += b.Count
		}
		return n
	}; sum(bucketsA1) != sum(bucketsA)+1 {
		t.Fatalf("window a: %d events, want %d", sum(bucketsA1), sum(bucketsA)+1)
	}
}

// A window-only change does not re-derive the value: the rules keep running on every event after the request,
// exactly once, while the window is rebuilt from the whole range. Optionally the engine crashes in the middle of the
// catch-up (after the live engine committed past the request's skip point): the request survives with its skip
// point, and the restarted backfill still applies every event once.
func TestBackfillWindowOnlyChangeExactlyOnce(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash=%v", crash), func(t *testing.T) {
			f := setupEngine(t)
			var all []uint64
			for range 100 {
				all = append(all, f.pub(t, "evt.seq.a", ""))
			}
			var rec recorder
			var armed atomic.Bool
			var p pacer
			events := func(kind, id string) { rec.add(kind, id); p.event(kind) }
			o := EngineOptions{backfillMsg: func() { p.applied(); time.Sleep(time.Millisecond) }, backfillEvent: events,
				crash: crashAt("commit:events", &armed)}
			// The crash must hit while the catch-up runs: it may not hand over (and delete the request) before the crash
			// is armed, however fast the runner reads the range.
			release := make(chan struct{})
			var hold atomic.Bool // set for the update's catch-up only
			if crash {
				o.beforeHandOver = func() {
					if !hold.Load() {
						return
					}
					select {
					case <-release:
					case <-time.After(30 * time.Second):
					}
				}
			}
			r := f.run(t, f.svc, o)
			st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"},
				Windows: []Window{{Name: "w", DurationSeconds: 600}},
				Value:   "{'n': (state.value?.n ?? 0) + (trigger == 'tick' ? 0 : 1), 'w': window.w.count}",
				Initial: json.RawMessage(`{"n":0,"w":0}`), Backfill: BackfillReplay})
			f.backfilled(t, r, f.svc, st.ID)
			for range 20 {
				all = append(all, f.pub(t, "evt.seq.a", ""))
			}
			f.caughtUp(t, r, all[len(all)-1])
			if v := string(get(t, f.svc, st.ID).Value); v != `{"n":120,"w":120}` {
				t.Fatalf("before the change: %s", v)
			}
			stop := f.background(t, "evt.seq.a", 5*time.Millisecond, &p)
			n0 := len(rec.list())
			hold.Store(true)
			updateState(t, f.svc, st.ID, func(in *Input) { in.Windows[0].Where = "true" })
			if crash {
				f.waitFor(t, "catch-up started", func() bool { return len(rec.list()) > n0 })
				time.Sleep(100 * time.Millisecond) // the live engine commits past the skip point meanwhile
				armed.Store(true)
				close(release)
				if err := r.wait(t); !errors.Is(err, errCrashed) {
					t.Fatalf("run: %v", err)
				}
				if cur, _ := f.svc.Get(context.Background(), st.ID); !cur.Backfilling {
					t.Fatal("the backfill request did not survive the crash")
				}
				r = f.run(t, f.svc, EngineOptions{backfillMsg: p.applied, backfillEvent: events})
			}
			f.backfilled(t, r, f.svc, st.ID)
			time.Sleep(50 * time.Millisecond)
			more := stop()
			all = append(all, more...)
			f.caughtUp(t, r, all[len(all)-1])
			want := fmt.Sprintf(`{"n":%d,"w":%d}`, len(all), len(all))
			if v := string(get(t, f.svc, st.ID).Value); v != want {
				t.Fatalf("value %s, want %s (events %v)", v, want, rec.list())
			}
		})
	}
}

// History discarded from EVENTS: the rebuilt window is complete from the stream's first message and reads partial.
func TestBackfillDiscardedHistory(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	for range 20 {
		f.pub(t, "evt.door.x", "")
	}
	stream, err := f.js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Purge(ctx, jetstream.WithPurgeKeep(5)); err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{})
	st := f.create(t, f.svc, Input{Name: "door.count", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "[window.w.count, window.w.partial]", Backfill: BackfillReplay})
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[5,true]" {
		t.Fatalf("value %s", v)
	}
	if w := windowStatus(t, f.svc, st.ID, "w"); w.CompleteFrom != info.State.FirstTime.UnixMilli() {
		t.Fatalf("complete_from %d, want the first message's time %d", w.CompleteFrom, info.State.FirstTime.UnixMilli())
	}
	if !strings.Contains(st.Current.BackfillNote, "discarded") {
		t.Fatalf("note %q", st.Current.BackfillNote)
	}
}

// Over the message cap the start moves forward (num_pending-guided) so the newest events are complete; complete_from
// is the new start, and the hand-over still applies later events once.
func TestBackfillMessageCap(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	var older uint64
	for range 40 {
		older = f.pub(t, "evt.door.x", "")
	}
	time.Sleep(2500 * time.Millisecond)
	var newest []uint64
	for range 30 {
		newest = append(newest, f.pub(t, "evt.door.x", ""))
	}
	stream, err := f.js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	firstNew, err := stream.GetMsg(ctx, newest[0])
	if err != nil {
		t.Fatal(err)
	}
	lastOld, err := stream.GetMsg(ctx, older)
	if err != nil {
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{backfillMaxMsgs: 50})
	st := f.create(t, f.svc, Input{Name: "door.count", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "[window.w.count, window.w.partial]", Backfill: BackfillReplay})
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[30,true]" {
		t.Fatalf("value %s, want the 30 newest events", v)
	}
	w := windowStatus(t, f.svc, st.ID, "w")
	if w.CompleteFrom > firstNew.Time.UnixMilli() || w.CompleteFrom <= lastOld.Time.UnixMilli() {
		t.Fatalf("complete_from %d, want after the older events (%d) and at most the newest ones (%d)", w.CompleteFrom,
			lastOld.Time.UnixMilli(), firstNew.Time.UnixMilli())
	}
	if !strings.Contains(st.Current.BackfillNote, "more than 50 messages") {
		t.Fatalf("note %q", st.Current.BackfillNote)
	}
	s := f.pub(t, "evt.door.x", "")
	f.caughtUp(t, r, s)
	if v := string(get(t, f.svc, st.ID).Value); v != "[31,true]" {
		t.Fatalf("after one more event: %s", v)
	}
}

// A value re-derived by a catch-up is committed as it reads the rebuilt windows at engine time (ADR-0051). Engine time
// is 25 s after the events: the 600 s window (10 s buckets) at the newest replayed event's stream time reaches back
// before complete_from (engine time − 600 s when the catch-up started), so evaluated there partial would be true; at
// engine time every bucket of the window starts at or after complete_from. The hand-over runs the decay tick that is
// already due, so neither the stored value nor any change event says partial, and complete_from stays where the read
// started (nothing before it is claimed complete).
func TestBackfillHandOverRederivedValueAtEngineTime(t *testing.T) {
	f := setupEngine(t)
	for range 10 {
		f.pub(t, "evt.door.x", "")
	}
	f.clock.Add(25 * time.Second)
	r := f.run(t, f.svc, EngineOptions{})
	before := f.clock.Now().UnixMilli()
	st := f.create(t, f.svc, Input{Name: "door.rate", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "[window.w.count, window.w.partial]", Backfill: BackfillReplay, ChangeEvents: true})
	st = f.backfilled(t, r, f.svc, st.ID)
	after := f.clock.Now().UnixMilli()
	if v := string(st.Current.Value); v != "[10,false]" {
		t.Fatalf("after the hand-over: %s, want [10,false]", v)
	}
	if st.Current.Revision != 1 {
		t.Fatalf("revision %d, want 1 (one change: the hand-over)", st.Current.Revision)
	}
	if w := windowStatus(t, f.svc, st.ID, "w"); w.CompleteFrom < before-600_000 || w.CompleteFrom > after-600_000 {
		t.Fatalf("complete_from %d, want the start of the read (between %d and %d)", w.CompleteFrom, before-600_000, after-600_000)
	}
	f.waitFor(t, "change event", func() bool { return get(t, f.svc, st.ID).PublishedRev == 1 })
	for _, m := range publishedChanges(t, f, "evt.pulse.state.changed.door.rate") {
		var d ChangeDoc
		if err := json.Unmarshal(m.Data, &d); err != nil {
			t.Fatal(err)
		}
		if string(d.Value) != "[10,false]" {
			t.Fatalf("change event revision %d: %s", d.Revision, d.Value)
		}
	}
}

// A catch-up over its time cap restarts with half the span, at most three times; then it fails: the window holds the
// events since the request, partial from there, the note and pulse_state_backfill_failures_total report it, and no
// event is lost.
func TestBackfillTimeCapFallback(t *testing.T) {
	f := setupEngine(t)
	for range 100 {
		f.pub(t, "evt.seq.a", "")
	}
	var rec recorder
	before := counterValue(t, "pulse_state_backfill_failures_total")
	r := f.run(t, f.svc, EngineOptions{backfillMaxTime: 150 * time.Millisecond, backfillMsg: func() { time.Sleep(5 * time.Millisecond) },
		backfillEvent: rec.add})
	// The engine has processed an event, so the request's skip point has a stream time (without one the fallback starts at
	// the catch-up's own start).
	f.create(t, f.svc, Input{Name: "seq.sentinel", Filters: []string{"evt.seq.*"}, Value: "1", Backfill: BackfillNone})
	f.caughtUp(t, r, f.pub(t, "evt.seq.a", ""))
	st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value:   "{'n': (state.value?.n ?? 0) + (trigger == 'tick' ? 0 : 1), 'w': window.w.count, 'p': window.w.partial}",
		Initial: json.RawMessage(`{"n":0,"p":true,"w":0}`), Backfill: BackfillReplay, BackfillSeconds: 600})
	f.waitFor(t, "catch-up started", func() bool { return rec.has("start") })
	var skipMs int64 // the request's skip point in stream time: the fallback's windows are complete from just after it
	f.waitFor(t, "skip point", func() bool {
		var ms sql.NullInt64
		err := f.db.R().QueryRow("SELECT skip_from_ms FROM state_backfills WHERE state_id = ?", st.ID).Scan(&ms)
		skipMs = ms.Int64
		return err == nil && ms.Valid && ms.Int64 > 0
	})
	var live []uint64
	for range 3 {
		live = append(live, f.pub(t, "evt.seq.a", ""))
	}
	st = f.backfilled(t, r, f.svc, st.ID)
	f.caughtUp(t, r, live[len(live)-1])
	if got, want := rec.list(), []string{"start", "restart", "restart", "restart", "fallback", "handover"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	if v := string(get(t, f.svc, st.ID).Value); v != `{"n":3,"p":true,"w":3}` {
		t.Fatalf("value %s", v)
	}
	if !strings.Contains(st.Current.BackfillNote, "did not finish") {
		t.Fatalf("note %q", st.Current.BackfillNote)
	}
	if w := windowStatus(t, f.svc, st.ID, "w"); w.CompleteFrom != skipMs+1 {
		t.Fatalf("complete_from %d, want %d (just after the request's skip point)", w.CompleteFrom, skipMs+1)
	}
	if counterValue(t, "pulse_state_backfill_failures_total") != before+1 {
		t.Fatal("the failure was not counted")
	}
}

// Saving the definition again cancels the running catch-up and starts over with the new definition.
func TestBackfillResaveCancels(t *testing.T) {
	f := setupEngine(t)
	for i := range 200 {
		f.pub(t, "evt.door.x", fmt.Sprintf(`{"k":%d}`, i%4))
	}
	var rec recorder
	r := f.run(t, f.svc, EngineOptions{backfillMsg: func() { time.Sleep(3 * time.Millisecond) }, backfillEvent: rec.add})
	st := f.create(t, f.svc, Input{Name: "door.count", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "window.w.count", Backfill: BackfillReplay})
	f.waitFor(t, "catch-up started", func() bool { return rec.has("start") })
	updateState(t, f.svc, st.ID, func(in *Input) { in.Windows[0].Where = "payload?.k == 1" })
	st = f.backfilled(t, r, f.svc, st.ID)
	if got, want := rec.list(), []string{"start", "cancel", "start", "handover"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	if v := string(st.Current.Value); v != "50" {
		t.Fatalf("value %s, want the 50 events of the new definition", v)
	}
}

// At most one catch-up consumer exists at a time: two states with windows backfill one after the other.
func TestBackfillOneCatchUpAtATime(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	for range 60 {
		f.pub(t, "evt.door.x", "")
	}
	r := f.run(t, f.svc, EngineOptions{backfillMsg: func() { time.Sleep(2 * time.Millisecond) }})
	stream, err := f.js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	var most atomic.Int64
	stopWatch, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			n := 0
			names := stream.ConsumerNames(ctx)
			for range names.Name() {
				n++
			}
			if int64(n) > most.Load() {
				most.Store(int64(n))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var ids []string
	for _, name := range []string{"door.a", "door.b", "door.c"} {
		st := f.create(t, f.svc, Input{Name: name, Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
			Value: "window.w.count", Backfill: BackfillReplay})
		ids = append(ids, st.ID)
	}
	for _, id := range ids {
		if st := f.backfilled(t, r, f.svc, id); string(st.Current.Value) != "60" {
			t.Fatalf("%s: %s", st.Name, st.Current.Value)
		}
	}
	close(stopWatch)
	<-watched
	if n := most.Load(); n > 2 {
		t.Fatalf("%d consumers on EVENTS at once, want at most the engine's and one catch-up", n)
	}
}

// The backfill request is persistent: a crash between the create and the end of the backfill leaves the state
// marked backfilling (never silently at its initial value), and the next start completes it.
func TestBackfillCrashResumes(t *testing.T) {
	for _, point := range []string{"backfill:handover", "commit:backfill"} {
		t.Run(point, func(t *testing.T) {
			f := setupEngine(t)
			for _, s := range []string{"started", "started", "stopped", "started"} {
				f.pub(t, "evt.office.room."+s, "")
			}
			var armed atomic.Bool
			armed.Store(true)
			r := f.run(t, f.svc, EngineOptions{crash: crashAt(point, &armed)})
			st := f.create(t, f.svc, Input{Name: "spaces.active", Filters: []string{"evt.office.room.*"},
				Value: "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))", Initial: json.RawMessage("0"),
				Windows: []Window{{Name: "w", DurationSeconds: 600}}, Backfill: BackfillReplay})
			if err := r.wait(t); !errors.Is(err, errCrashed) {
				t.Fatalf("run: %v", err)
			}
			cur, err := f.svc.Get(context.Background(), st.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !cur.Backfilling || string(cur.Current.Value) != "0" {
				t.Fatalf("after the crash: backfilling %v, value %s", cur.Backfilling, cur.Current.Value)
			}
			r = f.run(t, f.svc, EngineOptions{})
			s := f.pub(t, "evt.office.room.started", "")
			cur = f.backfilled(t, r, f.svc, st.ID)
			f.caughtUp(t, r, s)
			if v := string(get(t, f.svc, st.ID).Value); v != "3" {
				t.Fatalf("value %s, want 3", v)
			}
			if cur.Current.cause != CauseBackfill && cur.Current.cause != CauseEvent {
				t.Fatalf("cause %s", cur.Current.cause)
			}
		})
	}
}

// The service records backfill requests with the definition (§5.4): create (unless none without windows), enabling,
// rule changes (re-derive), window changes (rebuild only); not description changes or disabled states. A renewed
// request keeps its skip point.
func TestBackfillRequests(t *testing.T) {
	svc, db := newSvc(t, defaults)
	ctx := context.Background()
	type req struct {
		gen, rederive int
		skip          sql.NullInt64
		reason        string
	}
	read := func(id string) (req, bool) {
		var r req
		err := db.R().QueryRowContext(ctx, "SELECT gen, rederive, skip_from, reason FROM state_backfills WHERE state_id = ?", id).
			Scan(&r.gen, &r.rederive, &r.skip, &r.reason)
		if errors.Is(err, sql.ErrNoRows) {
			return r, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return r, true
	}
	exec := func(q string) {
		if err := db.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	clear := func() { exec("DELETE FROM state_backfills") }
	in := def("car.driving")
	st, err := svc.Create(ctx, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := read(st.ID); !ok || r.rederive != 1 || r.reason != "create" || !st.Backfilling {
		t.Fatalf("create: %+v %v", r, ok)
	}
	none := def("car.none")
	none.Backfill = BackfillNone
	if st, err := svc.Create(ctx, none, admin); err != nil {
		t.Fatal(err)
	} else if _, ok := read(st.ID); ok {
		t.Fatal("create with backfill none and no window requested a backfill")
	}
	off := def("car.off")
	off.Enabled = false
	stOff, err := svc.Create(ctx, off, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := read(stOff.ID); ok {
		t.Fatal("a disabled state requested a backfill")
	}
	clear()

	updateState(t, svc, st.ID, func(in *Input) { in.Description = "x" })
	if _, ok := read(st.ID); ok {
		t.Fatal("a description change requested a backfill")
	}
	updateState(t, svc, st.ID, func(in *Input) { in.Windows = []Window{{Name: "w", DurationSeconds: 60}} })
	if r, ok := read(st.ID); !ok || r.rederive != 0 {
		t.Fatalf("window added: %+v %v", r, ok)
	}
	// The engine took the request over at sequence 7; a renewed request keeps it and re-derives if either does.
	exec("UPDATE state_backfills SET skip_from = 7")
	updateState(t, svc, st.ID, func(in *Input) { in.Set = "subject != ''" })
	if r, ok := read(st.ID); !ok || r.rederive != 1 || r.gen != 2 || r.skip.Int64 != 7 {
		t.Fatalf("rule change: %+v %v", r, ok)
	}
	clear()
	updateState(t, svc, stOff.ID, func(in *Input) { in.Enabled = true })
	if r, ok := read(stOff.ID); !ok || r.rederive != 1 || r.reason != "enable" {
		t.Fatalf("enable: %+v %v", r, ok)
	}
}

// The message cap never drops events the live engine skipped since the request: with a window-only change the rules
// and the kept window take only events after the skip point, so the catch-up reads all of them even when the cap
// moves the start past them (here a restart backlog of 60 events with a cap of 50). The rebuilt window is partial
// from the capped start.
func TestBackfillMessageCapKeepsSkipped(t *testing.T) {
	f := setupEngine(t)
	r := f.run(t, f.svc, EngineOptions{backfillMaxMsgs: 50})
	st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"},
		Windows: []Window{{Name: "a", DurationSeconds: 600}},
		Value:   "{'n': (state.value?.n ?? 0) + (trigger == 'tick' ? 0 : 1), 'a': window.a.count, 'p': window.a.partial}",
		Initial: json.RawMessage(`{"a":0,"n":0,"p":false}`), Backfill: BackfillReplay})
	f.backfilled(t, r, f.svc, st.ID)
	var s uint64
	for range 20 {
		s = f.pub(t, "evt.seq.a", "")
	}
	f.caughtUp(t, r, s)
	if v := string(get(t, f.svc, st.ID).Value); v != `{"a":20,"n":20,"p":false}` {
		t.Fatalf("before the change: %s", v)
	}
	a0 := windowStatus(t, f.svc, st.ID, "a")
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// A window-only change while the engine is down, then a backlog: 30 events, a pause, 30 more. The skip point is
	// the checkpoint (sequence s); 60 events follow it, more than the cap.
	updateState(t, f.svc, st.ID, func(in *Input) { in.Windows = append(in.Windows, Window{Name: "b", DurationSeconds: 600}) })
	for range 30 {
		f.pub(t, "evt.seq.a", "")
	}
	time.Sleep(2500 * time.Millisecond)
	var newest []uint64
	for range 30 {
		newest = append(newest, f.pub(t, "evt.seq.a", ""))
	}
	firstNew, err := func() (*jetstream.RawStreamMsg, error) {
		stream, err := f.js.Stream(context.Background(), streams.Events)
		if err != nil {
			return nil, err
		}
		return stream.GetMsg(context.Background(), newest[0])
	}()
	if err != nil {
		t.Fatal(err)
	}
	r = f.run(t, f.svc, EngineOptions{backfillMaxMsgs: 50})
	cur := f.backfilled(t, r, f.svc, st.ID)
	f.caughtUp(t, r, newest[len(newest)-1])
	if v := string(get(t, f.svc, st.ID).Value); v != `{"a":80,"n":80,"p":false}` {
		t.Fatalf("value %s, want every event counted once", v)
	}
	if a := windowStatus(t, f.svc, st.ID, "a"); a.CompleteFrom != a0.CompleteFrom {
		t.Fatalf("kept window a: complete_from %d, was %d", a.CompleteFrom, a0.CompleteFrom)
	}
	b := windowStatus(t, f.svc, st.ID, "b")
	if b.CompleteFrom <= a0.CompleteFrom || b.CompleteFrom > firstNew.Time.UnixMilli() {
		t.Fatalf("rebuilt window b: complete_from %d, want the capped start (at most %d)", b.CompleteFrom, firstNew.Time.UnixMilli())
	}
	if !strings.Contains(cur.Current.BackfillNote, "more than 50 messages") {
		t.Fatalf("note %q", cur.Current.BackfillNote)
	}
	bs, err := f.svc.Buckets(context.Background(), st.ID, "b")
	if err != nil {
		t.Fatal(err)
	}
	var nb int64
	for _, x := range bs {
		nb += x.Count
	}
	if nb != 60 {
		t.Fatalf("window b: %d events, want the 60 since the skip point", nb)
	}
}

// The hand-over reads the catch-up on to H: events the live engine processes after the catch-up asked for the
// hand-over (so past the catch-up's position, up to H) reach the state through the staging copy, exactly once.
func TestBackfillHandOverReadsToH(t *testing.T) {
	f := setupEngine(t)
	var all []uint64
	for range 20 {
		all = append(all, f.pub(t, "evt.seq.a", ""))
	}
	var (
		r     *running
		armed atomic.Bool
		mu    sync.Mutex
		burst []uint64
		herr  error
	)
	var rec recorder
	hook := func() {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for range 15 {
			ack, err := f.js.Publish(context.Background(), "evt.seq.a", nil)
			if err != nil {
				herr = err
				return
			}
			burst = append(burst, ack.Sequence)
		}
		deadline := time.Now().Add(15 * time.Second)
		for r.e.Status().Processed < burst[len(burst)-1] {
			if time.Now().After(deadline) {
				herr = errors.New("the live engine did not process the burst")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	r = f.run(t, f.svc, EngineOptions{beforeHandOver: hook, backfillEvent: rec.add})
	armed.Store(true)
	st := f.create(t, f.svc, Input{Name: "seq.replay", Filters: []string{"evt.seq.*"}, Value: "concat(state.value ?? [], [seq])",
		Initial: json.RawMessage("[]"), Backfill: BackfillReplay, BackfillSeconds: 600})
	f.backfilled(t, r, f.svc, st.ID)
	mu.Lock()
	if herr != nil {
		t.Fatal(herr)
	}
	if len(burst) == 0 {
		t.Fatal("the hand-over hook did not run")
	}
	all = append(all, burst...)
	mu.Unlock()
	s := f.pub(t, "evt.seq.a", "")
	all = append(all, s)
	f.caughtUp(t, r, s)
	if got := seqList(t, get(t, f.svc, st.ID).Value); !slices.Equal(got, all) {
		t.Fatalf("got %v\nwant %v (no gap, no double)", got, all)
	}
	if !rec.has("handover") {
		t.Fatalf("no catch-up hand-over: %v", rec.list())
	}
}

// Enabling a state rebuilds its windows from the range (§5.7.4), even unchanged ones: the events published while it
// was disabled must be in the window, and it is complete only from the rebuild.
func TestBackfillEnableRebuildsWindows(t *testing.T) {
	f := setupEngine(t)
	for i := range 10 {
		f.pub(t, "evt.door.x", fmt.Sprintf(`{"k":%d}`, i%2))
	}
	r := f.run(t, f.svc, EngineOptions{})
	st := f.create(t, f.svc, Input{Name: "door.off", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "[window.w.count, window.w.partial]", Backfill: BackfillReplay})
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[10,false]" {
		t.Fatalf("after create: %s", v)
	}
	updateState(t, f.svc, st.ID, func(in *Input) { in.Enabled = false })
	var s uint64
	for range 4 {
		s = f.pub(t, "evt.door.x", `{"k":1}`)
	}
	f.create(t, f.svc, Input{Name: "door.other", Filters: []string{"evt.door.*"}, Value: "1", Backfill: BackfillNone}) // a sentinel to wait on
	f.caughtUp(t, r, s)
	w0 := windowStatus(t, f.svc, st.ID, "w")
	updateState(t, f.svc, st.ID, func(in *Input) { in.Enabled = true })
	st = f.backfilled(t, r, f.svc, st.ID)
	if v := string(st.Current.Value); v != "[14,false]" {
		t.Fatalf("after enabling: %s, want every event of the range", v)
	}
	if w := windowStatus(t, f.svc, st.ID, "w"); w.CompleteFrom == w0.CompleteFrom {
		t.Fatalf("the window was kept: complete_from %d", w.CompleteFrom)
	}
}

// A catch-up over its time cap restarts with half the span (§5.7.4): 80 older events, a pause, 20 newer ones. The
// test clock puts the halved start between the two groups, so the first attempt (100 events, over the cap) is
// restarted and the second reads only the 20 newer ones and finishes. Without the halving it would read all of them
// again, overrun again and end in the fallback.
func TestBackfillTimeCapHalvesSpan(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	var lastOld uint64
	for range 80 {
		lastOld = f.pub(t, "evt.seq.a", "")
	}
	time.Sleep(2500 * time.Millisecond)
	var newest []uint64
	for range 20 {
		newest = append(newest, f.pub(t, "evt.seq.a", ""))
	}
	stream, err := f.js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	old, err := stream.GetMsg(ctx, lastOld)
	if err != nil {
		t.Fatal(err)
	}
	first, err := stream.GetMsg(ctx, newest[0])
	if err != nil {
		t.Fatal(err)
	}
	// The span is 600 s: the first start is now − 600 s, the halved one now − 300 s; put that between the groups.
	mid := old.Time.Add(first.Time.Sub(old.Time) / 2)
	f.clock.Add(time.Until(mid.Add(300 * time.Second)))
	var rec recorder
	r := f.run(t, f.svc, EngineOptions{backfillMaxTime: 500 * time.Millisecond, backfillMsg: func() { time.Sleep(10 * time.Millisecond) },
		backfillEvent: rec.add})
	st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "window.w.count", Backfill: BackfillReplay, BackfillSeconds: 600})
	st = f.backfilled(t, r, f.svc, st.ID)
	if got, want := rec.list(), []string{"start", "restart", "handover"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	if v := string(st.Current.Value); v != "20" {
		t.Fatalf("value %s, want the 20 events after the halved start", v)
	}
}

// A reset while the state's backfill runs is refused: the backfill would replace it (§5.4).
func TestBackfillResetRefused(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	for range 100 {
		f.pub(t, "evt.seq.a", "")
	}
	var rec recorder
	r := f.run(t, f.svc, EngineOptions{backfillMsg: func() { time.Sleep(10 * time.Millisecond) }, backfillEvent: rec.add})
	st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "window.w.count", Backfill: BackfillReplay})
	f.waitFor(t, "catch-up started", func() bool { return rec.has("start") })
	if _, err := f.svc.Reset(ctx, st.ID, admin); !errors.Is(err, ErrBackfilling) {
		t.Fatalf("reset during the backfill: %v, want ErrBackfilling", err)
	}
	f.backfilled(t, r, f.svc, st.ID)
	if _, err := f.svc.Reset(ctx, st.ID, admin); err != nil {
		t.Fatalf("reset after the backfill: %v", err)
	}
}

// The message cap never drops skipped events, whichever of the two needs asks for them: the rules that run only after
// the skip point (a window-only change that rebuilds every window, so none is kept), or a kept window (a rules change
// that re-derives the value). Both cases: 20 events counted, then 60 while the engine is down, with a cap of 50.
func TestBackfillMessageCapKeepsSkippedNeeds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Input)
		want   string // the value after the change
	}{
		{"rules after the skip point", func(in *Input) { in.Windows[0].Where = "true" }, `{"a":60,"n":80}`},
		{"kept window", func(in *Input) { in.Value = strings.Replace(in.Value, "'a':", "'z': 1, 'a':", 1) }, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupEngine(t)
			r := f.run(t, f.svc, EngineOptions{backfillMaxMsgs: 50})
			st := f.create(t, f.svc, Input{Name: "seq.count", Filters: []string{"evt.seq.*"},
				Windows: []Window{{Name: "a", DurationSeconds: 600}},
				Value:   "{'n': (state.value?.n ?? 0) + (trigger == 'tick' ? 0 : 1), 'a': window.a.count}",
				Initial: json.RawMessage(`{"a":0,"n":0}`), Backfill: BackfillReplay})
			f.backfilled(t, r, f.svc, st.ID)
			var s uint64
			for range 20 {
				s = f.pub(t, "evt.seq.a", "")
			}
			f.caughtUp(t, r, s)
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			updateState(t, f.svc, st.ID, tc.mutate)
			for range 30 {
				f.pub(t, "evt.seq.a", "")
			}
			time.Sleep(2500 * time.Millisecond)
			for range 30 {
				s = f.pub(t, "evt.seq.a", "")
			}
			r = f.run(t, f.svc, EngineOptions{backfillMaxMsgs: 50})
			f.backfilled(t, r, f.svc, st.ID)
			f.caughtUp(t, r, s)
			v := string(get(t, f.svc, st.ID).Value)
			if tc.want != "" && v != tc.want {
				t.Fatalf("value %s, want %s", v, tc.want)
			}
			bs, err := f.svc.Buckets(context.Background(), st.ID, "a")
			if err != nil {
				t.Fatal(err)
			}
			var n int64
			for _, b := range bs {
				n += b.Count
			}
			if want := map[bool]int64{true: 60, false: 80}[tc.want != ""]; n != want {
				t.Fatalf("window a: %d events, want %d", n, want)
			}
		})
	}
}

// A catch-up whose range holds no matching message on a non-empty stream hands over at once (§5.7.4): the consumer
// delivers nothing, so it is drained by its own sequences, not by the stream's. No failure is counted and no note is
// left. Without that it waited out the time cap four times, failed, and held up every other catch-up.
func TestBackfillEmptyRangeHandsOver(t *testing.T) {
	check := func(t *testing.T, f *efx, r *running, rec *recorder, id string, before float64) {
		t.Helper()
		start := time.Now()
		st := f.backfilled(t, r, f.svc, id)
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("hand-over took %s", d)
		}
		if got, want := rec.list(), []string{"start", "handover"}; !slices.Equal(got, want) {
			t.Fatalf("events %v, want %v", got, want)
		}
		if n := st.Current.BackfillNote; n != "" {
			t.Fatalf("note %q", n)
		}
		if counterValue(t, "pulse_state_backfill_failures_total") != before {
			t.Fatal("a failure was counted")
		}
	}
	opts := func(rec *recorder) EngineOptions {
		return EngineOptions{backfillMaxTime: 3 * time.Second, backfillEvent: rec.add}
	}
	// Matching events exist, but all older than the range: the stream is not empty and the range holds none.
	oldRange := func(t *testing.T, f *efx) {
		for range 5 {
			f.pub(t, "evt.seq.a", "")
		}
		f.clock.Add(time.Hour)
	}
	in := Input{Name: "seq.count", Filters: []string{"evt.seq.*"}, Windows: []Window{{Name: "w", DurationSeconds: 60}},
		Value: "window.w.count", Backfill: BackfillReplay, BackfillSeconds: 60}

	t.Run("first attempt", func(t *testing.T) {
		f := setupEngine(t)
		oldRange(t, f)
		before := counterValue(t, "pulse_state_backfill_failures_total")
		var rec recorder
		r := f.run(t, f.svc, opts(&rec))
		check(t, f, r, &rec, f.create(t, f.svc, in).ID, before)
	})
	t.Run("after a restart", func(t *testing.T) {
		f := setupEngine(t)
		oldRange(t, f)
		before := counterValue(t, "pulse_state_backfill_failures_total")
		var armed atomic.Bool
		armed.Store(true)
		o := opts(&recorder{})
		o.crash = crashAt("backfill:handover", &armed)
		r := f.run(t, f.svc, o)
		st := f.create(t, f.svc, in)
		if err := r.wait(t); !errors.Is(err, errCrashed) {
			t.Fatalf("run: %v", err)
		}
		var rec recorder
		r = f.run(t, f.svc, opts(&rec))
		check(t, f, r, &rec, st.ID, before)
	})
	t.Run("filter matching nothing", func(t *testing.T) {
		f := setupEngine(t)
		for range 5 {
			f.pub(t, "evt.seq.a", "")
		}
		before := counterValue(t, "pulse_state_backfill_failures_total")
		var rec recorder
		r := f.run(t, f.svc, opts(&rec))
		none := in
		none.Name, none.Filters, none.BackfillSeconds = "nothing.count", []string{"evt.nothing.*"}, 600
		check(t, f, r, &rec, f.create(t, f.svc, none).ID, before)
	})
}

// drainedFixture opens an ordered consumer over evt.d.* as the catch-up does, with n messages published first.
func drainedFixture(t *testing.T, f *efx, n int) (*catchup, jetstream.MessagesContext) {
	t.Helper()
	for range n {
		f.pub(t, "evt.d.a", "")
	}
	return drainedConsumer(t, f, 1)
}

func drainedConsumer(t *testing.T, f *efx, from uint64) (*catchup, jetstream.MessagesContext) {
	t.Helper()
	ctx := context.Background()
	cons, err := f.js.OrderedConsumer(ctx, streams.Events, jetstream.OrderedConsumerConfig{FilterSubjects: []string{"evt.d.*"},
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from})
	if err != nil {
		t.Fatal(err)
	}
	it, err := cons.Messages()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(it.Stop)
	return &catchup{cons: cons}, it
}

func mustDrained(t *testing.T, c *catchup, want bool, why string) {
	t.Helper()
	got, err := c.drained(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("drained = %v, want %v: %s", got, want, why)
	}
}

// drained is false while messages are still to be delivered (NumPending) and while delivered ones are buffered unseen
// (Delivered.Consumer), and true once every delivery has been received.
func TestCatchupDrainedWaitsForPendingAndBuffered(t *testing.T) {
	f := setupEngine(t)
	c, it := drainedFixture(t, f, 5)
	ctx := context.Background()
	info, err := c.cons.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumPending == 0 && info.Delivered.Consumer == 0 {
		// Messages() delivers on the first Next; before it nothing is delivered and everything is pending.
		t.Fatal("consumer has no pending messages")
	}
	mustDrained(t, c, false, "messages pending")

	// Take one without recording it: the rest is delivered into the iterator's buffer, nothing is pending, but none
	// is seen yet.
	msg, err := it.Next()
	if err != nil {
		t.Fatal(err)
	}
	md, _ := msg.Metadata()
	f.waitFor(t, "all delivered", func() bool {
		i, err := c.cons.Info(ctx)
		return err == nil && i.NumPending == 0 && i.Delivered.Consumer == 5
	})
	mustDrained(t, c, false, "delivered messages still buffered, none seen")

	c.received(md)
	f.waitFor(t, "all delivered", func() bool {
		i, err := c.cons.Info(ctx)
		return err == nil && i.NumPending == 0 && i.Delivered.Consumer == 5
	})
	mustDrained(t, c, false, "delivered messages still buffered")

	for range 4 {
		msg, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		md, _ := msg.Metadata()
		c.received(md)
	}
	mustDrained(t, c, true, "everything received")
}

// A recreated ordered consumer (a 409, missed heartbeats, a restart) has another name and its own count: when it has
// delivered nothing, the catch-up is drained at once, not at the time cap.
func TestCatchupDrainedAfterConsumerRecreate(t *testing.T) {
	f := setupEngine(t)
	c, it := drainedFixture(t, f, 3)
	for range 3 {
		msg, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		md, _ := msg.Metadata()
		c.received(md)
	}
	mustDrained(t, c, true, "all received")
	old := c.lastConsName
	// The new consumer starts past the last message, as a recreated one does when no later message matches.
	c2, _ := drainedConsumer(t, f, lastSeq(t, f)+1)
	c2.lastCons, c2.lastConsName = c.lastCons, old
	f.waitFor(t, "recreated consumer", func() bool {
		i, err := c2.cons.Info(context.Background())
		return err == nil && i.Name != old
	})
	mustDrained(t, c2, true, "recreated consumer delivered nothing")
}

// A recreated ordered consumer that has delivered messages the catch-up has not taken from its buffer yet is not
// drained: its own count says deliveries are in flight, and the old consumer's count says nothing about them.
func TestCatchupNotDrainedWithUnseenDeliveriesAfterRecreate(t *testing.T) {
	f := setupEngine(t)
	c, it := drainedFixture(t, f, 3)
	for range 3 {
		msg, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		md, _ := msg.Metadata()
		c.received(md)
	}
	old := c.lastConsName
	// Two more messages; the new consumer (another name) starts at the first of them, as a recreated one resumes.
	first := f.pub(t, "evt.d.a", "")
	f.pub(t, "evt.d.a", "")
	c2, it2 := drainedConsumer(t, f, first)
	c2.lastCons, c2.lastConsName = c.lastCons, old
	// Take one without recording it: the iterator pulls, the other is delivered into its buffer, nothing is seen.
	msg, err := it2.Next()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f.waitFor(t, "both delivered by the new consumer", func() bool {
		i, err := c2.cons.Info(ctx)
		return err == nil && i.Name != old && i.NumPending == 0 && i.Delivered.Consumer == 2
	})
	mustDrained(t, c2, false, "the recreated consumer delivered messages not seen yet")
	md, _ := msg.Metadata()
	c2.received(md)
	if msg, err = it2.Next(); err != nil {
		t.Fatal(err)
	}
	md, _ = msg.Metadata()
	c2.received(md)
	mustDrained(t, c2, true, "everything the new consumer delivered was received")
}

// While a backfill re-derives a state, reads (the read API answers from Lookup) return the committed old value: never
// a partial one. The new value appears at the hand-over.
func TestBackfillReadsOldValue(t *testing.T) {
	f := setupEngine(t)
	for i := range 200 {
		f.pub(t, "evt.door.x", fmt.Sprintf(`{"k":%d}`, i%4))
	}
	var rec recorder
	r := f.run(t, f.svc, EngineOptions{backfillMsg: func() { time.Sleep(3 * time.Millisecond) }, backfillEvent: rec.add})
	st := f.create(t, f.svc, Input{Name: "door.count", Filters: []string{"evt.door.*"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "window.w.count", Backfill: BackfillReplay})
	f.backfilled(t, r, f.svc, st.ID)
	if en, ok := r.e.Lookup("door.count"); !ok || string(en.Value) != "200" {
		t.Fatalf("after the first backfill: %s %v", en.Value, ok)
	}
	starts := func() int {
		n := 0
		for _, k := range rec.list() {
			if k == "start" {
				n++
			}
		}
		return n
	}
	updateState(t, f.svc, st.ID, func(in *Input) { in.Windows[0].Where = "payload?.k == 1" })
	f.waitFor(t, "second catch-up started", func() bool { return starts() == 2 })
	reads := 0
	deadline := time.Now().Add(30 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("the backfill did not hand over")
		}
		cur, err := f.svc.Get(context.Background(), st.ID)
		if err != nil {
			t.Fatal(err)
		}
		en, ok := r.e.Lookup("door.count")
		if !ok {
			t.Fatal("state missing during its backfill")
		}
		switch v := string(en.Value); v {
		case "200":
			reads++
		case "50":
		default:
			t.Fatalf("read %s during the backfill, want the old 200 or the new 50", v)
		}
		if string(en.Value) == "50" && !cur.Backfilling && r.e.Status().Backfills == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reads == 0 {
		t.Fatal("no read saw the backfill running")
	}
}
