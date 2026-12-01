package states

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Windowed states for the engine tests (§5.7): a decaying count, a keyed sum over 10 minutes, a reducer with the tick
// guard, and a window whose value expression fails on some events.
func windowDefs() []Input {
	return []Input{
		{Name: "door.count", Filters: []string{"evt.home.door.>"}, Windows: []Window{{Name: "opens", DurationSeconds: 60, Where: "payload?.state == 'open'"}},
			Value: "window.opens.count", Initial: json.RawMessage("0")},
		{Name: "door.ten", Filters: []string{"evt.home.door.>"}, Windows: []Window{{Name: "w", DurationSeconds: 600, Value: "payload?.n ?? 0", Key: "subject"}},
			Value: "[window.w.count, window.w.sum, window.w.max, window.w.distinct]"},
		{Name: "spaces.summary", Filters: []string{"evt.office.room.*"}, Windows: []Window{{Name: "starts", DurationSeconds: 60, Where: "tokens[3] == 'started'"}},
			Value: "let prev = state.value?.active ?? 0; let a = trigger == 'tick' ? prev : max(0, prev + (tokens[3] == 'started' ? 1 : -1)); " +
				"{'active': a, 'starts': window.starts.count}", Initial: json.RawMessage(`{"active":0,"starts":0}`)},
		{Name: "door.broken", Filters: []string{"evt.home.door.>"}, Windows: []Window{{Name: "w", DurationSeconds: 60, Value: "payload.n"}},
			Value: "window.w.sum"},
	}
}

func publishWindowScenario(t *testing.T, f *efx) uint64 {
	t.Helper()
	var last uint64
	for i := range 40 {
		switch i % 4 {
		case 0:
			last = f.pub(t, "evt.home.door.front", fmt.Sprintf(`{"state":"open","n":%d}`, i))
		case 1:
			last = f.pub(t, "evt.office.room.started", "")
		case 2:
			last = f.pub(t, "evt.noise.x.y", "")
		case 3:
			if i%8 == 3 {
				last = f.pub(t, "evt.home.door.back", `{"state":"closed"}`) // no n: door.broken counts an error
			} else {
				last = f.pub(t, "evt.office.room.stopped", "")
			}
		}
	}
	return last
}

// windowDump returns every window's stored buckets and keys, by state and window name.
func windowDump(t *testing.T, svc *Service) map[string]string {
	t.Helper()
	ctx := context.Background()
	all, err := svc.all(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, st := range all {
		for _, w := range st.Windows {
			bs, err := svc.Buckets(ctx, st.ID, w.Name)
			if err != nil {
				t.Fatal(err)
			}
			keys, err := svc.windowKeys(ctx, st.ID, w.Name)
			if err != nil {
				t.Fatal(err)
			}
			var sb strings.Builder
			for _, b := range bs {
				fmt.Fprintf(&sb, "%d:%d/%g", b.Bucket, b.Count, b.Sum)
				if b.Min != nil {
					fmt.Fprintf(&sb, "/%g..%g", *b.Min, *b.Max)
				}
				sb.WriteString(" ")
			}
			ks := make([]string, 0, len(keys))
			for k, at := range keys {
				ks = append(ks, fmt.Sprintf("%s@%d", k, at))
			}
			sort.Strings(ks)
			out[st.Name+"/"+w.Name] = sb.String() + "keys " + strings.Join(ks, ",")
		}
	}
	return out
}

func sameWindows(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d windows, want %d", len(got), len(want))
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("window %s:\n got %s\nwant %s", k, got[k], w)
		}
	}
}

// windowReference evaluates the stream from sequence 0 on a fresh database without crashes, then runs after.
func windowReference(t *testing.T, f *efx, last uint64, after func(r *running, svc *Service)) (map[string]CurrentValue, map[string]string) {
	t.Helper()
	db, svc := f.openDB(t, "reference.db")
	for _, in := range windowDefs() {
		f.create(t, svc, in)
	}
	settle(t, db)
	startFrom(t, db, 0)
	r := f.run(t, svc, EngineOptions{})
	f.caughtUp(t, r, last)
	if after != nil {
		after(r, svc)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	return snapshotValues(t, svc), windowDump(t, svc)
}

func committedValue(t *testing.T, svc *Service, name string) string {
	t.Helper()
	st, err := svc.GetByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return string(st.Current.Value)
}

// A crash between the pending window and its commit replays to the same values and the same buckets and keys.
func TestEngineWindowCrashReplaysIdentically(t *testing.T) {
	f := setupEngine(t)
	for _, in := range windowDefs() {
		f.create(t, f.svc, in)
	}
	settle(t, f.db)
	startFrom(t, f.db, 0)
	var armed atomic.Bool
	r := f.run(t, f.svc, EngineOptions{CommitEvery: time.Hour, CommitMessages: 10_000, crash: crashAt("commit:events", &armed)})
	last := publishWindowScenario(t, f)
	f.waitFor(t, "processed", func() bool { return r.e.Status().Processed >= last })
	armed.Store(true)
	if err := r.e.Flush(context.Background()); !errors.Is(err, errCrashed) {
		t.Fatalf("flush: %v", err)
	}
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	if d := windowDump(t, f.svc); d["door.ten/w"] != "keys " {
		t.Fatalf("the crashed window's buckets were committed: %v", d)
	}
	r2 := f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r2, last)
	if err := r2.stop(); err != nil {
		t.Fatal(err)
	}
	gotV, gotW := snapshotValues(t, f.svc), windowDump(t, f.svc)
	wantV, wantW := windowReference(t, f, last, nil)
	sameValues(t, gotV, wantV)
	sameWindows(t, gotW, wantW)
	if c := gotV["door.broken"]; c.Errors == 0 {
		t.Fatalf("door.broken: %+v", c)
	}
}

// A tick never commits on top of uncommitted event effects: its commit carries the pending window, and a crash there
// replays (events, then the catch-up tick once caught up) to the values and buckets of a run without a crash.
func TestEngineCrashBeforeTickCommit(t *testing.T) {
	f := setupEngine(t)
	for _, in := range windowDefs() {
		f.create(t, f.svc, in)
	}
	settle(t, f.db)
	startFrom(t, f.db, 0)
	var armed atomic.Bool
	r := f.run(t, f.svc, EngineOptions{CommitEvery: time.Hour, CommitMessages: 10_000, crash: crashAt("commit:tick", &armed)})
	last := publishWindowScenario(t, f)
	f.waitFor(t, "processed", func() bool { s := r.e.Status(); return s.Processed >= last && s.CaughtUp })
	armed.Store(true)
	f.clock.Add(3 * time.Minute) // the 1-minute windows empty; the 10-minute window keeps its buckets
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	var cp int64
	_ = f.db.R().QueryRow("SELECT last_seq FROM state_engine").Scan(&cp)
	if cp != 0 {
		t.Fatalf("checkpoint %d committed before the crash", cp)
	}
	r2 := f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r2, last)
	f.waitFor(t, "catch-up tick", func() bool { return committedValue(t, f.svc, "door.count") == "0" })
	if err := r2.stop(); err != nil {
		t.Fatal(err)
	}
	gotV, gotW := snapshotValues(t, f.svc), windowDump(t, f.svc)
	if c := gotV["door.count"]; c.cause != CauseTick {
		t.Fatalf("door.count: %+v (%s)", c, c.cause)
	}
	if !strings.HasPrefix(string(gotV["spaces.summary"].Value), `{"active":0,"starts":0}`) && !strings.Contains(string(gotV["spaces.summary"].Value), `"starts":0`) {
		t.Fatalf("spaces.summary: %s", gotV["spaces.summary"].Value)
	}
	wantV, wantW := windowReference(t, f, last, func(rr *running, svc *Service) {
		f.waitFor(t, "reference tick", func() bool { return committedValue(t, svc, "door.count") == "0" })
	})
	sameValues(t, gotV, wantV)
	sameWindows(t, gotW, wantW)
}

// After downtime the backlog is processed at stream times with no tick (engine time is the newest processed stream
// time); once caught up one catch-up tick runs, and the result equals an engine that ran live over the same events.
func TestEngineWindowRestartCatchUp(t *testing.T) {
	f := setupEngine(t)
	for _, in := range windowDefs() {
		in.ChangeEvents = false
		f.create(t, f.svc, in)
	}
	liveDB, liveSvc := f.openDB(t, "live.db")
	for _, in := range windowDefs() {
		f.create(t, liveSvc, in)
	}
	first := f.pub(t, "evt.noise.start.x", "")
	settle(t, f.db)
	settle(t, liveDB)
	startFrom(t, f.db, first)
	startFrom(t, liveDB, first)
	live := f.run(t, liveSvc, EngineOptions{})
	last := publishWindowScenario(t, f)
	f.caughtUp(t, live, last)

	f.clock.Add(3 * time.Minute)
	f.waitFor(t, "live decay", func() bool { return committedValue(t, liveSvc, "door.count") == "0" })
	slow := make(chan struct{})
	r := f.run(t, f.svc, EngineOptions{afterMessage: func() { <-slow }})
	for range 5 {
		slow <- struct{}{}
	}
	st := r.e.Status()
	if st.CaughtUp || st.Lag == 0 {
		t.Fatalf("not lagging: %+v", st)
	}
	if wall := f.clock.Now(); !st.EngineTime.Before(wall.Add(-time.Minute)) {
		t.Fatalf("engine time %s while lagging must be the newest stream time, not the wall clock %s", st.EngineTime, wall)
	}
	time.Sleep(100 * time.Millisecond)
	if n := r.e.tickCount.Load(); n != 0 {
		t.Fatalf("%d ticks while lagging", n)
	}
	close(slow)
	f.caughtUp(t, r, last)
	f.waitFor(t, "catch-up tick", func() bool { return committedValue(t, f.svc, "door.count") == "0" })
	if n := r.e.tickCount.Load(); n != 1 {
		t.Fatalf("%d ticks, want one catch-up tick", n)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if err := live.stop(); err != nil {
		t.Fatal(err)
	}
	sameValues(t, snapshotValues(t, f.svc), snapshotValues(t, liveSvc))
	sameWindows(t, windowDump(t, f.svc), windowDump(t, liveSvc))
}

// Caught up means the filtered consumer has nothing pending: windows decay on time while unrelated subjects keep
// publishing.
func TestEngineDecayWithBusyUnrelatedSubjects(t *testing.T) {
	f := setupEngine(t)
	f.create(t, f.svc, windowDefs()[0])
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.home.door.front", `{"state":"open"}`)
	f.caughtUp(t, r, s)
	f.waitFor(t, "count", func() bool { return committedValue(t, f.svc, "door.count") == "1" })
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = f.js.PublishMsg(context.Background(), nats.NewMsg("evt.noise.busy.x"))
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()
	time.Sleep(200 * time.Millisecond)
	f.clock.Add(2 * time.Minute)
	f.waitFor(t, "decay while busy", func() bool { return committedValue(t, f.svc, "door.count") == "0" })
	if !r.e.Status().CaughtUp {
		t.Fatal("unrelated subjects made the engine lag")
	}
}

// A newest stream time ahead of the wall clock (a clock stepped back) must not make a boundary look due that the
// consumer check's horizon (wall - 1 s) does not release: the engine would ask the consumer again every millisecond
// while decay stood still. Decay waits until the wall clock is 1 s past the boundary, then resumes (§5.9).
func TestEngineClockStepBackDoesNotSpin(t *testing.T) {
	f := setupEngine(t)
	f.create(t, f.svc, windowDefs()[0])
	var calls atomic.Int64
	sub, err := f.nc.Subscribe("$JS.API.CONSUMER.INFO.>", func(*nats.Msg) { calls.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	var eng atomic.Pointer[Engine]
	var armed atomic.Bool
	var boundary atomic.Int64
	// Runs in the engine goroutine: pushes the newest stream time past the first decay boundary, as an event stored
	// ahead of a wall clock that stepped back would.
	r := f.run(t, f.svc, EngineOptions{beforeSweep: func() {
		if e := eng.Load(); e != nil && armed.Load() {
			if b := e.nextBoundary(); b != 0 {
				boundary.Store(b)
				e.newestMs = b + 5000
			}
		}
	}})
	eng.Store(r.e)
	s := f.pub(t, "evt.home.door.front", `{"state":"open"}`)
	f.caughtUp(t, r, s)
	f.waitFor(t, "count", func() bool { return committedValue(t, f.svc, "door.count") == "1" })
	armed.Store(true)
	f.waitFor(t, "newest ahead", func() bool { return boundary.Load() != 0 })
	armed.Store(false)
	before := calls.Load()
	time.Sleep(time.Second)
	if n := calls.Load() - before; n > 50 {
		t.Fatalf("%d consumer checks in one second while the wall clock is before the boundary", n)
	}
	if v := committedValue(t, f.svc, "door.count"); v != "1" {
		t.Fatalf("decayed early: %s", v)
	}
	f.clock.Add(70 * time.Second) // wall clock past boundary + 1 s
	f.waitFor(t, "decay resumes", func() bool { return committedValue(t, f.svc, "door.count") == "0" })
}
