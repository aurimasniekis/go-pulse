package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// wclock is a wall clock set to absolute times (ms).
type wclock struct{ ms atomic.Int64 }

func (c *wclock) Now() time.Time { return time.UnixMilli(c.ms.Load()) }
func (c *wclock) Set(ms int64)   { c.ms.Store(ms) }

// wfx drives an engine without NATS: events are fed at chosen stream times and ticks run at chosen wall-clock times,
// through the engine's own evaluation, tick and commit code.
type wfx struct {
	t     testing.TB
	db    *store.DB
	svc   *Service
	e     *Engine
	clock *wclock
	seq   uint64
}

// base is a stream time aligned to every bucket width (a whole day), so the tests can name exact boundaries.
const base = int64(20833) * 86_400_000

func newWfx(t testing.TB, defs ...Input) *wfx {
	t.Helper()
	return newWfxAt(t, t.TempDir(), defs...)
}

// newWfxAt is newWfx with the database in dir.
func newWfxAt(t testing.TB, dir string, defs ...Input) *wfx {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "w.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := New(db, defaults)
	if err != nil {
		t.Fatal(err)
	}
	f := &wfx{t: t, db: db, svc: svc, clock: &wclock{}}
	f.clock.Set(base)
	for _, in := range defs {
		in.Enabled = true
		if _, err := svc.Create(context.Background(), in, admin); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO state_engine(id, last_seq, updated_at) VALUES (1, 0, 0)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	settle(t, db) // no NATS here: the windows start empty and pending, as before a backfill
	f.e = f.engine()
	return f
}

// engine starts a new engine on the fixture's database (a restart), loaded and caught up.
func (f *wfx) engine() *Engine {
	f.t.Helper()
	e := NewEngine(f.svc, nil, nil, EngineOptions{Now: f.clock.Now})
	e.defs, e.vals = map[string]*stateDef{}, map[string]*val{}
	e.dirty, e.changed = map[string]bool{}, map[string]bool{}
	e.wins = map[string][]*window{}
	var cp int64
	if err := f.db.R().QueryRow("SELECT last_seq FROM state_engine").Scan(&cp); err != nil {
		f.t.Fatal(err)
	}
	e.lastSeq, e.committed = uint64(cp), uint64(cp)
	if err := e.loadDefinitions(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	e.rebuildSnapshot()
	e.caughtUp = true
	f.seq = max(f.seq, uint64(cp))
	return e
}

// event processes one event at stream time at and commits it.
func (f *wfx) event(at int64, subject, payload string) {
	f.t.Helper()
	f.process(at, subject, payload)
	f.commit()
}

func (f *wfx) process(at int64, subject, payload string) {
	f.seq++
	seq := f.seq
	f.e.process(seq, at, subject, func() *expr.Env {
		p, text := expr.ParsePayload([]byte(payload))
		return &expr.Env{Event: expr.Event{Subject: subject, Tokens: strings.Split(subject, "."), Payload: p, Text: text,
			Size: int64(len(payload)), Time: time.UnixMilli(at).UTC(), Seq: int64(seq), Trigger: expr.TriggerEvent}} //nolint:gosec // small
	})
}

func (f *wfx) commit() {
	f.t.Helper()
	if err := f.e.commit(context.Background(), "commit:events", nil); err != nil {
		f.t.Fatal(err)
	}
}

// tickAt sets the wall clock to at and runs the due ticks.
func (f *wfx) tickAt(at int64) {
	f.t.Helper()
	f.clock.Set(at)
	f.e.ticks(context.Background())
}

func (f *wfx) state(name string) *State {
	f.t.Helper()
	st, err := f.svc.GetByName(context.Background(), name)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *wfx) value(name string) string { return string(f.state(name).Current.Value) }

// views returns a state's windows as expressions see them at time t.
func (f *wfx) views(name string, t int64) map[string]expr.Window {
	return f.e.windowViews(f.state(name).ID, t)
}

// stored returns a window's buckets and keys as stored.
func (f *wfx) stored(name, window string) (string, map[string]int64) {
	f.t.Helper()
	st := f.state(name)
	bs, err := f.svc.Buckets(context.Background(), st.ID, window)
	if err != nil {
		f.t.Fatal(err)
	}
	keys, err := f.svc.windowKeys(context.Background(), st.ID, window)
	if err != nil {
		f.t.Fatal(err)
	}
	var sb strings.Builder
	for _, b := range bs {
		fmt.Fprintf(&sb, "%d:%d/%g", b.Bucket, b.Count, b.Sum)
		if b.Min != nil {
			fmt.Fprintf(&sb, "/%g..%g", *b.Min, *b.Max)
		}
		sb.WriteString(" ")
	}
	return sb.String(), keys
}

// The examples of §4.3 as table tests: (a) last event, (b) reducer, (c) a decaying count, (d) logic over a reducer and
// two windows. Times are stream times for events and wall-clock times for ticks.
func TestWindowExamples(t *testing.T) {
	type step struct {
		at      int64
		subject string // "" = tick
		payload string
		want    string
	}
	cases := []struct {
		name  string
		def   Input
		steps []step
	}{
		{"a last event", Input{Name: "phone.battery", Filters: []string{"evt.phone.battery"},
			Value: "{'level': payload?.level, 'charging': payload?.charging ?? false}"}, []step{
			{base + 1000, "evt.phone.battery", `{"level":80}`, `{"charging":false,"level":80}`},
			{base + 2000, "evt.phone.battery", `{"level":79,"charging":true}`, `{"charging":true,"level":79}`},
			{base + 3_600_000, "", "", `{"charging":true,"level":79}`}, // no windows, no ticks
		}},
		{"b reducer", Input{Name: "spaces.active", Filters: []string{"evt.office.room.started", "evt.office.room.stopped"},
			Value: "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))", Initial: json.RawMessage("0")}, []step{
			{base + 1000, "evt.office.room.started", "", "1"},
			{base + 2000, "evt.office.room.started", "", "2"},
			{base + 3000, "evt.office.room.stopped", "", "1"},
			{base + 4000, "evt.office.room.stopped", "", "0"},
			{base + 5000, "evt.office.room.stopped", "", "0"},
			{base + 6000, "evt.office.room.started", "", "1"},
		}},
		{"c decaying count", Input{Name: "home.door.opens_10m", Filters: []string{"evt.home.door.>"},
			Windows: []Window{{Name: "opens", DurationSeconds: 600, Where: "payload?.state == 'open'"}},
			Value:   "window.opens.count", Initial: json.RawMessage("0")}, []step{
			{base + 3000, "evt.home.door.front", `{"state":"open"}`, "1"},
			{base + 4000, "evt.home.door.front", `{"state":"closed"}`, "1"},
			{base + 65_000, "evt.home.door.back", `{"state":"open"}`, "2"},
			{base + 599_999, "", "", "2"},
			{base + 600_000, "", "", "1"}, // the 10 s bucket of the first open leaves
			{base + 659_999, "", "", "1"},
			{base + 660_000, "", "", "0"},
		}},
		{"d logic", Input{Name: "spaces.summary", Filters: []string{"evt.office.room.>"},
			Windows: []Window{{Name: "starts_1h", DurationSeconds: 3600, Where: "tokens[3] == 'started'"},
				{Name: "seen_1d", DurationSeconds: 86400, Key: "payload?.space ?? ''"}},
			Value: `let prev   = state.value?.active ?? 0;
let active = trigger == 'tick' ? prev
           : max(0, prev + (tokens[3] == 'started' ? 1 : tokens[3] == 'stopped' ? -1 : 0));
{
  'active':     active,
  'starts_1h':  window.starts_1h.count,
  'seen_today': window.seen_1d.distinct,
  'busy':       active > 0 || window.starts_1h.count >= 5
}`, Initial: json.RawMessage(`{"active":0,"starts_1h":0,"seen_today":0,"busy":false}`)}, []step{
			{base + 1000, "evt.office.room.started", `{"space":"a"}`, `{"active":1,"busy":true,"seen_today":1,"starts_1h":1}`},
			{base + 2000, "evt.office.room.started", `{"space":"b"}`, `{"active":2,"busy":true,"seen_today":2,"starts_1h":2}`},
			{base + 3000, "evt.office.room.stopped", `{"space":"a"}`, `{"active":1,"busy":true,"seen_today":2,"starts_1h":2}`},
			// The hour's 1-minute buckets leave: the starts go, the reducer keeps its count, the day still has both.
			{base + 3_600_000, "", "", `{"active":1,"busy":true,"seen_today":2,"starts_1h":0}`},
			{base + 3_700_000, "evt.office.room.stopped", `{"space":"b"}`, `{"active":0,"busy":false,"seen_today":2,"starts_1h":0}`},
			// The day's 24-minute bucket of the first three events leaves; b was seen again later.
			{base + 86_400_000, "", "", `{"active":0,"busy":false,"seen_today":1,"starts_1h":0}`},
			{base + 86_400_000 + 1_440_000*3, "", "", `{"active":0,"busy":false,"seen_today":0,"starts_1h":0}`},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newWfx(t, c.def)
			for i, s := range c.steps {
				if s.subject == "" {
					f.tickAt(s.at)
				} else {
					f.event(s.at, s.subject, s.payload)
				}
				st := f.state(c.def.Name)
				if got := string(st.Current.Value); got != s.want {
					t.Fatalf("step %d (at +%d ms): value %s, want %s", i, s.at-base, got, s.want)
				}
				if st.Current.Errors != 0 {
					t.Fatalf("step %d: %d errors: %s", i, st.Current.Errors, st.Current.LastError)
				}
			}
		})
	}
}

func doorDef() Input {
	return Input{Name: "door", Filters: []string{"evt.home.door.>"},
		Windows: []Window{{Name: "opens", DurationSeconds: 600, Where: "payload?.state == 'open'"}},
		Value:   "window.opens.count", Initial: json.RawMessage("0")}
}

// (c) decays to 0 exactly at the boundary at which the last event's bucket leaves, at that time (changed_at, cause
// tick); boundaries where nothing leaves cause no tick; a clock that steps back does not re-grow the window.
func TestWindowDecayFakeClock(t *testing.T) {
	f := newWfx(t, doorDef())
	f.event(base+3_000, "evt.home.door.front", `{"state":"open"}`)
	f.event(base+95_000, "evt.home.door.front", `{"state":"open"}`)
	if v := f.value("door"); v != "2" {
		t.Fatalf("value %s", v)
	}
	ticks := f.e.tickCount.Load()
	// Every boundary up to the first bucket's leaving passes with nothing leaving: no tick, no commit.
	for at := base + 100_000; at < base+600_000; at += 10_000 {
		f.tickAt(at)
	}
	f.tickAt(base + 599_999)
	if n := f.e.tickCount.Load(); n != ticks {
		t.Fatalf("%d ticks while nothing left the window", n-ticks)
	}
	rev := f.state("door").Current.Revision
	f.tickAt(base + 600_000)
	st := f.state("door")
	if string(st.Current.Value) != "1" || st.Current.cause != CauseTick || !st.Current.ChangedAt.Equal(time.UnixMilli(base+600_000)) ||
		st.Current.Revision != rev+1 {
		t.Fatalf("first decay: %+v (%s)", st.Current, st.Current.cause)
	}
	if b, _ := f.stored("door", "opens"); b != fmt.Sprintf("%d:1/1 ", base/10_000+9) {
		t.Fatalf("stored buckets after the tick: %q", b)
	}
	// Half-way to the second bucket's boundary the clock steps back by five minutes: nothing comes back, no tick.
	f.tickAt(base + 650_000)
	ticks = f.e.tickCount.Load()
	f.tickAt(base + 350_000)
	if v := f.value("door"); v != "1" || f.e.tickCount.Load() != ticks {
		t.Fatalf("after the clock stepped back: %s, %d ticks", v, f.e.tickCount.Load()-ticks)
	}
	if w := f.views("door", base+350_000)["opens"]; w.Count != 1 {
		t.Fatalf("view after the step back: %+v", w)
	}
	// Exactly at the boundary of the second bucket (+90 s → bucket 9 leaves at +690 s) it reaches 0.
	f.tickAt(base + 689_999)
	if v := f.value("door"); v != "1" {
		t.Fatalf("before the boundary: %s", v)
	}
	f.tickAt(base + 690_000)
	st = f.state("door")
	if string(st.Current.Value) != "0" || !st.Current.ChangedAt.Equal(time.UnixMilli(base+690_000)) {
		t.Fatalf("decayed: %+v", st.Current)
	}
	if b, _ := f.stored("door", "opens"); b != "" {
		t.Fatalf("buckets left after the window emptied: %q", b)
	}
	// An empty window has no boundary: nothing is scheduled.
	if next := f.e.nextBoundary(); next != 0 {
		t.Fatalf("next boundary %d with an empty window", next-base)
	}
}

// Ticks catch up in one step: after a long pause the windows drop everything that left, and the state evaluates once,
// at the latest boundary at which something left (the same window content as at engine time).
func TestWindowCatchUpTick(t *testing.T) {
	f := newWfx(t, doorDef())
	for i := range 5 {
		f.event(base+int64(i)*60_000, "evt.home.door.front", `{"state":"open"}`)
	}
	rev := f.state("door").Current.Revision
	f.tickAt(base + 2*3_600_000)
	st := f.state("door")
	if string(st.Current.Value) != "0" || st.Current.Revision != rev+1 ||
		!st.Current.ChangedAt.Equal(time.UnixMilli(base+4*60_000+600_000)) {
		t.Fatalf("catch-up: %+v", st.Current)
	}
}

// count, sum, min, max, avg, distinct and partial as expressions see them.
func TestWindowAggregates(t *testing.T) {
	f := newWfx(t, Input{Name: "power", Filters: []string{"evt.power.>"},
		Windows: []Window{{Name: "w", DurationSeconds: 60, Value: "payload.watts", Key: "payload.space"}, {Name: "n", DurationSeconds: 60}},
		Value: "[window.w.count, window.w.sum, window.w.min, window.w.max, window.w.avg, window.w.distinct, window.w.partial, " +
			"window.n.count, window.n.sum, window.n.min, window.n.avg, window.w.duration == duration('1m')]"})
	f.event(base+100, "evt.power.a", `{"watts":3,"space":"x"}`)
	f.event(base+200, "evt.power.a", `{"watts":-1,"space":"y"}`)
	f.event(base+1_500, "evt.power.a", `{"watts":10.5,"space":"x"}`)
	if v, want := f.value("power"), "[3,12.5,-1,10.5,4.166666666666667,2,true,3,3,null,null,true]"; v != want {
		t.Fatalf("value %s, want %s", v, want)
	}
	if b, keys := f.stored("power", "w"); b != fmt.Sprintf("%d:2/2/-1..3 %d:1/10.5/10.5..10.5 ", base/1000, base/1000+1) ||
		len(keys) != 2 || keys["x"] != base+1_500 {
		t.Fatalf("stored %q %v", b, keys)
	}
	if b, _ := f.stored("power", "n"); b != fmt.Sprintf("%d:2/2 %d:1/1 ", base/1000, base/1000+1) {
		t.Fatalf("stored without value: %q", b)
	}
}

// Distinct keys: at most 256 per window; a new key evicts the oldest and counts it in overflow.
func TestWindowDistinctOverflow(t *testing.T) {
	f := newWfx(t, Input{Name: "keys", Filters: []string{"evt.k.>"},
		Windows: []Window{{Name: "w", DurationSeconds: 3600, Key: "payload.k"}}, Value: "window.w.distinct"})
	for i := range 300 {
		f.process(base+int64(i), "evt.k.x", fmt.Sprintf(`{"k":"key-%03d"}`, i))
	}
	f.process(base+400, "evt.k.x", `{"k":"key-299"}`) // known: no eviction
	f.commit()
	if v := f.value("keys"); v != "256" {
		t.Fatalf("distinct %s", v)
	}
	_, keys := f.stored("keys", "w")
	if len(keys) != 256 || keys["key-043"] != 0 || keys["key-044"] != base+44 || keys["key-299"] != base+400 {
		t.Fatalf("%d keys stored", len(keys))
	}
	ws, _ := f.svc.Windows(context.Background(), f.state("keys").ID)
	if ws[0].Overflow != 44 {
		t.Fatalf("overflow %d", ws[0].Overflow)
	}
}

// A bucket sum that would overflow to ±Inf is an evaluation error of that state (counted, scrubbed): the event is not
// added to that window, other windows and states go on, and the commit succeeds.
func TestWindowNonFiniteIsAnEvaluationError(t *testing.T) {
	f := newWfx(t,
		Input{Name: "big", Filters: []string{"evt.big.>"}, Windows: []Window{{Name: "s", DurationSeconds: 60, Value: "payload.x"},
			{Name: "c", DurationSeconds: 60}}, Value: "[window.s.count, window.s.sum, window.c.count, payload.x]"},
		Input{Name: "other", Filters: []string{"evt.big.>"}, Value: "payload.x"})
	f.event(base+10, "evt.big.a", `{"x":1.5e308}`)
	f.event(base+20, "evt.big.a", `{"x":1.5e308}`)
	st := f.state("big")
	if string(st.Current.Value) != "[1,1.5e+308,1,1.5e+308]" || st.Current.Errors != 1 || !strings.Contains(st.Current.LastError, "non-finite") ||
		strings.Contains(st.Current.LastError, "1.5e+308") {
		t.Fatalf("big: %s %+v", st.Current.Value, st.Current)
	}
	if o := f.state("other"); string(o.Current.Value) != "1.5e+308" || o.Current.Errors != 0 {
		t.Fatalf("other: %+v", o.Current)
	}
	if !errors.Is(fmt.Errorf("window s: %w", ErrNonFinite), ErrNonFinite) {
		t.Fatal("wrapping")
	}
	if b, _ := f.stored("big", "s"); b != fmt.Sprintf("%d:1/1.5e+308/1.5e+308..1.5e+308 ", base/1000) {
		t.Fatalf("stored %q", b)
	}
	// A window expression error is counted the same way; the event stays out of every window of the state and the
	// value (which reads the payload) does not run.
	f.event(base+30, "evt.big.a", `{"x":"text"}`)
	if st := f.state("big"); string(st.Current.Value) != "[1,1.5e+308,1,1.5e+308]" || st.Current.Errors != 2 || strings.Contains(st.Current.LastError, "text") {
		t.Fatalf("after a window value error: %s %+v", st.Current.Value, st.Current)
	}
	_ = math.MaxFloat64
}

// An evaluation error in any window expression leaves the state unchanged and is counted once: the event is added to
// no window of the state and no rule runs (§4.1, §5.5).
func TestWindowExpressionErrorSkipsTheEventForTheState(t *testing.T) {
	f := newWfx(t, Input{Name: "two", Filters: []string{"evt.two.>"}, Windows: []Window{
		{Name: "a", DurationSeconds: 60},
		{Name: "b", DurationSeconds: 60, Where: "int(payload.s) >= 0"}},
		Set: "true", Value: "[window.a.count, window.b.count, payload.s]", Initial: json.RawMessage(`[0,0,""]`)})
	f.event(base+10, "evt.two.a", `{"s":"1"}`)
	if v := f.value("two"); v != `[1,1,"1"]` {
		t.Fatalf("first: %s", v)
	}
	// int() fails on "zz": window b's where errors, window a (listed first) must not count it, and the rules must not
	// run (the value reads the payload, so a value evaluated anyway would end in "zz").
	f.event(base+20, "evt.two.a", `{"s":"zz"}`)
	st := f.state("two")
	if string(st.Current.Value) != `[1,1,"1"]` || st.Current.Errors != 1 {
		t.Fatalf("after a window where error: %s %+v", st.Current.Value, st.Current)
	}
	if a, _ := f.stored("two", "a"); a != fmt.Sprintf("%d:1/1 ", base/1000) {
		t.Fatalf("window a stored %q", a)
	}
}

// partial: a window whose backfill is pending (complete_from -1) is partial; with a complete_from it is partial
// until the window no longer reaches back before it, and that boundary ticks.
func TestWindowPartial(t *testing.T) {
	f := newWfx(t, Input{Name: "p", Filters: []string{"evt.p.>"}, Windows: []Window{{Name: "w", DurationSeconds: 600}},
		Value: "[window.w.count, window.w.partial]"})
	f.event(base+40_000, "evt.p.x", "")
	if v := f.value("p"); v != "[1,true]" {
		t.Fatalf("pending: %s", v)
	}
	if err := f.db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE state_windows SET complete_from = ?", base+30_000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.e = f.engine()
	f.event(base+45_000, "evt.p.x", "")
	if v := f.value("p"); v != "[2,true]" {
		t.Fatalf("partial: %s", v)
	}
	f.tickAt(base + 619_999)
	if v := f.value("p"); v != "[2,true]" {
		t.Fatalf("before the boundary: %s", v)
	}
	f.tickAt(base + 620_000) // the window now starts at +30 s
	if v := f.value("p"); v != "[2,false]" {
		t.Fatalf("complete: %s", v)
	}
	f.tickAt(base + 640_000)
	if v := f.value("p"); v != "[0,false]" {
		t.Fatalf("empty: %s", v)
	}
}

// Buckets and keys survive a restart: a new engine reads them back and decays the same way.
func TestWindowRestart(t *testing.T) {
	def := doorDef()
	def.Windows[0].Key = "subject"
	def.Value = "[window.opens.count, window.opens.distinct]"
	f := newWfx(t, def)
	f.event(base+3_000, "evt.home.door.front", `{"state":"open"}`)
	f.event(base+70_000, "evt.home.door.back", `{"state":"open"}`)
	before, keys := f.stored("door", "opens")
	f.e = f.engine()
	after, keys2 := f.stored("door", "opens")
	if before != after || len(keys) != 2 || len(keys2) != 2 {
		t.Fatalf("%q %v / %q %v", before, keys, after, keys2)
	}
	if w := f.e.windowViews(f.state("door").ID, base+70_000)["opens"]; w.Count != 2 || w.Distinct != 2 {
		t.Fatalf("reloaded: %+v", w)
	}
	f.tickAt(base + 600_000)
	if v := f.value("door"); v != "[1,1]" {
		t.Fatalf("after restart and tick: %s", v)
	}
}

// A window whose definition the API changed while the engine held uncommitted buckets for it: the old content does
// not land in the new window's row, which the engine then reloads empty; unchanged windows keep their buckets.
func TestWindowDefinitionChangeWhilePending(t *testing.T) {
	def := doorDef()
	def.Windows = append(def.Windows, Window{Name: "all", DurationSeconds: 600})
	f := newWfx(t, def)
	f.event(base+1_000, "evt.home.door.front", `{"state":"open"}`)
	f.process(base+2_000, "evt.home.door.front", `{"state":"open"}`) // pending
	st := f.state("door")
	in := def
	in.Enabled, in.Version = true, st.Version
	in.Windows = []Window{{Name: "opens", DurationSeconds: 1200, Where: "payload?.state == 'open'"}, def.Windows[1]}
	if _, err := f.svc.Update(context.Background(), st.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	f.commit() // the pending event is committed; its bucket of the old "opens" is not written into the new row
	if b, _ := f.stored("door", "opens"); b != "" {
		t.Fatalf("old content in the new window: %q", b)
	}
	if b, _ := f.stored("door", "all"); b != fmt.Sprintf("%d:2/2 ", base/10_000) {
		t.Fatalf("kept window: %q", b)
	}
	if err := f.e.applyReload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := f.views("door", base+2_000); w["opens"].Count != 0 || !w["opens"].Partial || w["all"].Count != 2 {
		t.Fatalf("after reload: %+v", w)
	}
	// A filter change rebuilds every window, even with an unchanged definition (same def_hash).
	f.process(base+3_000, "evt.home.door.front", `{"state":"open"}`)
	st = f.state("door")
	in.Version, in.Filters = st.Version, []string{"evt.home.>"}
	if _, err := f.svc.Update(context.Background(), st.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	f.commit()
	if b, _ := f.stored("door", "all"); b != "" {
		t.Fatalf("filter change kept old buckets: %q", b)
	}
}

// Disabled states are frozen: their windows neither decay nor tick.
func TestWindowDisabledStateIsFrozen(t *testing.T) {
	f := newWfx(t, doorDef(), Input{Name: "other", Filters: []string{"evt.other"}}) // keeps the cover non-empty (no NATS here)
	f.event(base+3_000, "evt.home.door.front", `{"state":"open"}`)
	st := f.state("door")
	in := doorDef()
	in.Version = st.Version
	if _, err := f.svc.Update(context.Background(), st.ID, in, admin); err != nil { // Enabled false
		t.Fatal(err)
	}
	if err := f.e.applyReload(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.tickAt(base + 3_600_000)
	if v := f.value("door"); v != "1" {
		t.Fatalf("a disabled state decayed: %s", v)
	}
	if b, _ := f.stored("door", "opens"); b == "" {
		t.Fatal("a disabled state's buckets were pruned")
	}
}

// errCtx reports itself cancelled but never closes Done: the database reads in loadDefinitions go through and the
// compile's own context checks stop it, as when the engine stops in the middle of a reload.
type errCtx struct{ context.Context }

func (errCtx) Err() error { return context.Canceled }

// A compile stopped by the engine's context is not kept as the definition's compile error: the next load, with the
// same definition version, compiles it.
func TestLoadDefinitionsDoesNotCacheContextErrors(t *testing.T) {
	f := newWfx(t, Input{Name: "a.b", Filters: []string{"evt.a.>"}, Set: "true", Value: "1"})
	e := NewEngine(f.svc, nil, nil, EngineOptions{Now: f.clock.Now})
	e.defs, e.vals = map[string]*stateDef{}, map[string]*val{}
	if err := e.loadDefinitions(errCtx{context.Background()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("load with a cancelled context: %v, want context.Canceled", err)
	}
	if len(e.defs) != 0 {
		t.Fatalf("a stopped compile was kept: %d definitions", len(e.defs))
	}
	if err := e.loadDefinitions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.defs) != 1 {
		t.Fatalf("%d definitions, want 1", len(e.defs))
	}
	for _, d := range e.defs {
		if d.compileErr != nil {
			t.Fatalf("compile error after the reload: %v", d.compileErr)
		}
	}
}
