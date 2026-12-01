package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/goleak"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/clients"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/testutil/natstest"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// clock is a wall clock that tests can move forward.
type clock struct{ off atomic.Int64 }

func (c *clock) Now() time.Time      { return time.Now().Add(time.Duration(c.off.Load())) }
func (c *clock) Add(d time.Duration) { c.off.Add(int64(d)) }

type efx struct {
	env   *natstest.Env
	js    jetstream.JetStream
	nc    *nats.Conn
	db    *store.DB
	svc   *Service
	clock *clock
	// signer is the state signing key every run uses unless the test sets EngineOptions.Signer (as pulsed's key set
	// keeps it across restarts).
	signer *statesig.Signer
}

func setupEngine(t *testing.T) *efx {
	t.Helper()
	env := natstest.Start(t)
	ctx := context.Background()
	signer, err := statesig.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	f := &efx{env: env, clock: &clock{}, signer: signer}
	f.db, f.svc = f.openDB(t, "pulse.db")
	if _, err := clients.New(f.db, env.Keys, sysapi.New(env.SysConn()), nil).Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.nc = env.AppConn()
	f.js, _ = jetstream.New(f.nc)
	if _, err := streams.EnsureEvents(ctx, f.js, 256<<20, false, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *efx) openDB(t *testing.T, name string) (*store.DB, *Service) {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), name)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc, err := New(db, defaults)
	if err != nil {
		t.Fatal(err)
	}
	return db, svc
}

// settle drops the pending backfill requests, as if every state's backfill had run already. The tests that use it
// cover live processing from a checkpoint (replay after a crash, ticks, change events); backfills have their own
// tests (backfill_test.go).
func settle(t testing.TB, db *store.DB) {
	t.Helper()
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM state_backfills")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// startFrom makes the engine of db start at seq instead of the stream's end (first start).
func startFrom(t *testing.T, db *store.DB, seq uint64) {
	t.Helper()
	if err := db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO state_engine(id, last_seq, updated_at) VALUES (1, ?, 0) ON CONFLICT(id) DO UPDATE SET last_seq = excluded.last_seq", seq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type running struct {
	e    *Engine
	stop func() error
	exit chan struct{}
	err  error
}

// wait returns Run's result once it has returned.
func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-r.exit:
		return r.err
	case <-time.After(30 * time.Second):
		t.Fatal("engine did not stop")
		return nil
	}
}

func (f *efx) run(t *testing.T, svc *Service, o EngineOptions) *running {
	t.Helper()
	if o.Now == nil {
		o.Now = f.clock.Now
	}
	if o.CommitEvery == 0 {
		o.CommitEvery = 20 * time.Millisecond
	}
	if o.SweepEvery == 0 {
		o.SweepEvery = 50 * time.Millisecond
	}
	if o.ChangeEventEvery == 0 {
		o.ChangeEventEvery = time.Second
	}
	if o.Signer == nil {
		o.Signer = f.signer
	}
	e := NewEngine(svc, f.js, f.nc, o)
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{e: e, exit: make(chan struct{})}
	go func() { r.err = e.Run(ctx); close(r.exit) }()
	r.stop = func() error {
		cancel()
		select {
		case <-r.exit:
			if errors.Is(r.err, errCrashed) {
				return nil
			}
			return r.err
		case <-time.After(30 * time.Second):
			return errors.New("engine did not stop")
		}
	}
	t.Cleanup(func() { _ = r.stop() })
	f.waitFor(t, "engine running", func() bool { return e.Status().Running })
	return r
}

func (f *efx) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (f *efx) pub(t *testing.T, subject, data string) uint64 {
	t.Helper()
	m := nats.NewMsg(subject)
	m.Data = []byte(data)
	m.Header.Set(envelope.HeaderType, "test.v1")
	ack, err := f.js.PublishMsg(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return ack.Sequence
}

// lastSeq returns EVENTS' last sequence.
func lastSeq(t *testing.T, f *efx) uint64 {
	t.Helper()
	s, err := f.js.Stream(context.Background(), streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	return s.CachedInfo().State.LastSeq
}

// caughtUp waits until the engine committed every message up to seq.
func (f *efx) caughtUp(t *testing.T, r *running, seq uint64) {
	t.Helper()
	f.waitFor(t, fmt.Sprintf("checkpoint %d", seq), func() bool {
		s := r.e.Status()
		return s.Checkpoint >= seq && s.CaughtUp
	})
}

func (f *efx) create(t *testing.T, svc *Service, in Input) *State {
	t.Helper()
	in.Enabled = true
	st, err := svc.Create(context.Background(), in, admin)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func get(t *testing.T, svc *Service, id string) CurrentValue {
	t.Helper()
	st, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return st.Current
}

func carDef() Input {
	return Input{Name: "car.driving", Filters: []string{"evt.car.driving.started", "evt.car.driving.stopped"},
		Set: "subject == 'evt.car.driving.started'", Clear: "subject == 'evt.car.driving.stopped'",
		Value: "{'driving': true, 'trip': payload?.trip ?? ''}", Initial: json.RawMessage(`{"driving": false}`), ChangeEvents: true}
}

// §4.1: set, clear, clear wins, value from the payload, since/changed_at at stream times, errors counted.
func TestEngineSemantics(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	car := f.create(t, f.svc, carDef())
	both := f.create(t, f.svc, Input{Name: "both", Filters: []string{"evt.both.>"}, Set: "true", Clear: "tokens[2] == 'x'",
		Value: "'on'", Initial: json.RawMessage(`"off"`)})
	counter := f.create(t, f.svc, Input{Name: "spaces.active", Filters: []string{"evt.office.room.*"},
		Value: "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))", Initial: json.RawMessage("0")})
	broken := f.create(t, f.svc, Input{Name: "broken", Filters: []string{"evt.car.driving.started"}, Value: "int(payload.trip)"})
	disabled := f.create(t, f.svc, Input{Name: "off", Filters: []string{"evt.car.driving.started"}})
	if _, err := f.svc.Update(ctx, disabled.ID, Input{Name: "off", Filters: []string{"evt.car.driving.started"}, Version: disabled.Version}, admin); err != nil {
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{})

	s1 := f.pub(t, "evt.car.driving.started", `{"trip":"home"}`)
	f.caughtUp(t, r, s1)
	c := get(t, f.svc, car.ID)
	if !c.Active || string(c.Value) != `{"driving":true,"trip":"home"}` || c.Revision != 1 || c.SourceSeq != int64(s1) ||
		c.Since.IsZero() || !c.Since.Equal(c.ChangedAt) || c.Matched != 1 || c.SourceSubject != "evt.car.driving.started" {
		t.Fatalf("after started: %+v", c)
	}
	since := c.Since
	// Same value again: no change, no revision, since and changed_at stay.
	s2 := f.pub(t, "evt.car.driving.started", `{"trip":"home"}`)
	f.caughtUp(t, r, s2)
	if c := get(t, f.svc, car.ID); c.Revision != 1 || !c.Since.Equal(since) || c.Matched != 2 {
		t.Fatalf("repeated value changed the state: %+v", c)
	}
	// A different value while set: changed_at moves, since does not.
	s3 := f.pub(t, "evt.car.driving.started", `{"trip":"work"}`)
	f.caughtUp(t, r, s3)
	if c := get(t, f.svc, car.ID); c.Revision != 2 || !c.Since.Equal(since) || !c.ChangedAt.After(since) && !c.ChangedAt.Equal(since) {
		t.Fatalf("value change: %+v", c)
	}
	s4 := f.pub(t, "evt.car.driving.stopped", "")
	f.caughtUp(t, r, s4)
	if c := get(t, f.svc, car.ID); c.Active || string(c.Value) != `{"driving":false}` || c.Revision != 3 || c.SourceSeq != int64(s4) {
		t.Fatalf("after stopped: %+v", c)
	}

	// Clear wins when both set and clear are true.
	s5 := f.pub(t, "evt.both.y", "")
	f.caughtUp(t, r, s5)
	if c := get(t, f.svc, both.ID); !c.Active || string(c.Value) != `"on"` {
		t.Fatalf("both set: %+v", c)
	}
	s6 := f.pub(t, "evt.both.x", "")
	f.caughtUp(t, r, s6)
	if c := get(t, f.svc, both.ID); c.Active || string(c.Value) != `"off"` {
		t.Fatalf("clear must win: %+v", c)
	}

	// Reducer over state.value, clamped at 0.
	var last uint64
	for _, a := range []string{"started", "started", "stopped", "stopped", "stopped", "started"} {
		last = f.pub(t, "evt.office.room."+a, "")
	}
	f.caughtUp(t, r, last)
	if c := get(t, f.svc, counter.ID); string(c.Value) != "1" || c.Matched != 6 {
		t.Fatalf("counter: %+v", c)
	}

	// The broken state counts its errors and keeps its value; the error text keeps no payload data.
	if c := get(t, f.svc, broken.ID); c.Errors != 3 || c.Active || !strings.HasPrefix(c.LastError, "value: ") || strings.Contains(c.LastError, "home") || strings.Contains(c.LastError, "work") {
		t.Fatalf("broken: %+v", c)
	}
	// The disabled state ignored everything.
	if c := get(t, f.svc, disabled.ID); c.Matched != 0 || c.Active {
		t.Fatalf("disabled: %+v", c)
	}
	// Reads come from the snapshot.
	if en, ok := r.e.Lookup("car.driving"); !ok || en.Active || string(en.Value) != `{"driving":false}` || en.Revision != 3 {
		t.Fatalf("snapshot: %+v %v", en, ok)
	}
}

func TestSanitizeError(t *testing.T) {
	got := sanitizeError(errors.New("value: strconv.ParseInt: parsing \"secret-trip\": invalid syntax (1:1)\n | int(payload.trip)\n | ^"))
	if strings.Contains(got, "secret") || strings.Contains(got, "\n") || !strings.Contains(got, "invalid syntax") {
		t.Fatalf("%q", got)
	}
	long := sanitizeError(errors.New(strings.Repeat("é", 300)))
	if len(long) > MaxLastErrorBytes || !utf8Valid(long) {
		t.Fatalf("%d bytes", len(long))
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "?") == s }

// snapshotValues returns every state's committed value by name, for comparing runs.
func snapshotValues(t *testing.T, svc *Service) map[string]CurrentValue {
	t.Helper()
	all, err := svc.all(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]CurrentValue{}
	for _, st := range all {
		c := st.Current
		c.PublishedRev = 0         // depends on the publisher's timing, not on evaluation
		c.BackfillAt = time.Time{} // wall clock
		out[st.Name] = c
	}
	return out
}

func sameValues(t *testing.T, got, want map[string]CurrentValue) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d states, want %d", len(got), len(want))
	}
	for n, w := range want {
		g := got[n]
		gj, _ := json.Marshal(g)
		wj, _ := json.Marshal(w)
		if string(gj) != string(wj) || g.cause != w.cause {
			t.Errorf("state %s:\n got %s (%s)\nwant %s (%s)", n, gj, g.cause, wj, w.cause)
		}
	}
}

func scenarioDefs() []Input {
	ttl := carDef()
	ttl.Name, ttl.TTLSeconds = "car.ttl", 3600
	return []Input{
		carDef(), ttl,
		{Name: "spaces.active", Filters: []string{"evt.office.room.*"}, Value: "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))",
			Initial: json.RawMessage("0"), ChangeEvents: true},
		{Name: "broken", Filters: []string{"evt.car.driving.started"}, Value: "int(payload.trip)"},
	}
}

func publishScenario(t *testing.T, f *efx) uint64 {
	t.Helper()
	var last uint64
	for i := range 40 {
		switch i % 4 {
		case 0:
			last = f.pub(t, "evt.car.driving.started", fmt.Sprintf(`{"trip":"t%d"}`, i))
		case 1:
			last = f.pub(t, "evt.office.room.started", "")
		case 2:
			last = f.pub(t, "evt.noise.x.y", "")
		case 3:
			if i%8 == 3 {
				last = f.pub(t, "evt.car.driving.stopped", "")
			} else {
				last = f.pub(t, "evt.office.room.stopped", "")
			}
		}
	}
	return last
}

// reference evaluates the same stream from sequence 0 on a fresh database without crashes.
func reference(t *testing.T, f *efx, last uint64, after func(r *running)) map[string]CurrentValue {
	t.Helper()
	db, svc := f.openDB(t, "reference.db")
	for _, in := range scenarioDefs() {
		in.ChangeEvents = false // keep the reference's change events out of the stream
		f.create(t, svc, in)
	}
	startFrom(t, db, 0)
	r := f.run(t, svc, EngineOptions{})
	f.caughtUp(t, r, last)
	if after != nil {
		after(r)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	return snapshotValues(t, svc)
}

func crashAt(point string, armed *atomic.Bool) func(string) bool {
	return func(p string) bool { return p == point && armed.CompareAndSwap(true, false) }
}

// A crash between the window and its commit replays to identical values: no event is applied twice or lost.
func TestEngineCrashReplaysIdentically(t *testing.T) {
	f := setupEngine(t)
	for _, in := range scenarioDefs() {
		in.ChangeEvents = false
		f.create(t, f.svc, in)
	}
	startFrom(t, f.db, 0)
	var armed atomic.Bool
	r := f.run(t, f.svc, EngineOptions{CommitEvery: time.Hour, CommitMessages: 10_000, crash: crashAt("commit:events", &armed)})
	last := publishScenario(t, f)
	f.waitFor(t, "processed", func() bool { return r.e.Status().Processed >= last })
	armed.Store(true)
	if err := r.e.Flush(context.Background()); !errors.Is(err, errCrashed) {
		t.Fatalf("flush: %v", err)
	}
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	var cp int64
	_ = f.db.R().QueryRow("SELECT last_seq FROM state_engine").Scan(&cp)
	if cp != 0 {
		t.Fatalf("the crashed window was committed: checkpoint %d", cp)
	}
	r2 := f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r2, last)
	if err := r2.stop(); err != nil {
		t.Fatal(err)
	}
	sameValues(t, snapshotValues(t, f.svc), reference(t, f, last, nil))
}

// A restart resumes at the checkpoint: events published while stopped are processed once.
func TestEngineRestartResumes(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	f.pub(t, "evt.car.driving.started", `{"trip":"x"}`)
	s = f.pub(t, "evt.car.driving.stopped", "")
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, car.ID); c.Matched != 3 || c.Active || c.Revision != 3 {
		t.Fatalf("%+v", c)
	}
}

// First start begins after the stream's end (the state's history comes from its backfill, not from a replay); a
// checkpoint ahead of the stream moves back to its end and backfills every enabled state; a checkpoint behind the
// first sequence continues from it with the values kept.
func TestEngineCheckpointAheadAndBehind(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	old := f.pub(t, "evt.car.driving.started", "{}")
	r := f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "first start backfill", func() bool { return r.e.Status().Backfills == 0 && get(t, f.svc, car.ID).Active })
	if st := r.e.Status(); st.Checkpoint < old {
		t.Fatalf("first start checkpoint %d, want at least the stream's end %d", st.Checkpoint, old)
	}
	if c := get(t, f.svc, car.ID); c.Matched != 1 || c.SourceSeq != int64(old) || c.cause != CauseBackfill { //nolint:gosec // small
		t.Fatalf("first start: %+v (%s)", c, c.cause)
	}
	_ = r.stop()

	// Ahead: EVENTS restored from an older backup. The stored value is stale; the backfill re-derives it.
	end := lastSeq(t, f)
	startFrom(t, f.db, end+1000)
	if err := f.db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE state_values SET active = 0, value = '{"driving":false}'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r = f.run(t, f.svc, EngineOptions{})
	if cp := r.e.Status().Checkpoint; cp != end {
		t.Fatalf("checkpoint ahead: %d, want the stream's last sequence %d", cp, end)
	}
	f.waitFor(t, "backfill after the checkpoint correction", func() bool { return r.e.Status().Backfills == 0 && get(t, f.svc, car.ID).Active })
	m := get(t, f.svc, car.ID).Matched
	s := f.pub(t, "evt.car.driving.started", `{"trip":"after"}`)
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, car.ID); c.Matched != m+1 || !strings.Contains(string(c.Value), "after") {
		t.Fatalf("after ahead: %+v", c)
	}
	_ = r.stop()

	// Behind: everything up to now discarded.
	stream, err := f.js.Stream(context.Background(), streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	f.pub(t, "evt.car.driving.stopped", "") // never seen: purged below
	if err := stream.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	m = get(t, f.svc, car.ID).Matched
	s = f.pub(t, "evt.car.driving.started", `{"trip":"behind"}`)
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, car.ID); c.Matched != m+1 || !c.Active || !strings.Contains(string(c.Value), "behind") {
		t.Fatalf("after behind: %+v", c)
	}
}

// Changing a state's filters recomputes the cover and restarts the consumer at the checkpoint.
func TestEngineReconfiguresOnFilterChange(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	st := f.create(t, f.svc, Input{Name: "door", Filters: []string{"evt.home.door.opened"}, Value: "subject"})
	r := f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "cover", func() bool { return strings.Join(r.e.Status().Cover, ",") == "evt.home.door.opened" })
	in := Input{Name: "door", Filters: []string{"evt.home.door.opened", "evt.home.door.*"}, Value: "subject", Enabled: true, Version: st.Version}
	if _, err := f.svc.Update(ctx, st.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "new cover", func() bool { return strings.Join(r.e.Status().Cover, ",") == "evt.home.door.*" })
	s := f.pub(t, "evt.home.door.closed", "")
	f.caughtUp(t, r, s)
	if c := get(t, f.svc, st.ID); string(c.Value) != `"evt.home.door.closed"` {
		t.Fatalf("%+v", c)
	}
	// A wide cover is reported.
	if _, err := f.svc.Create(ctx, Input{Name: "x", Filters: []string{"evt.*.y"}, Enabled: true}, admin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, Input{Name: "z", Filters: []string{"evt.a.*"}, Enabled: true}, admin); err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "wide cover", func() bool { return r.e.Status().Wide })
	// Deleting every state empties the cover.
	for _, n := range []string{"door", "x", "z"} {
		got, _ := f.svc.GetByName(ctx, n)
		if err := f.svc.Delete(ctx, got.ID, admin); err != nil {
			t.Fatal(err)
		}
	}
	f.waitFor(t, "empty cover", func() bool { return len(r.e.Status().Cover) == 0 })
	if _, ok := r.e.Lookup("door"); ok {
		t.Fatal("a deleted state is still served")
	}
}

// TTL: reads apply the expiry at once; the sweeper commits it (cause ttl, at the expiry time).
func TestEngineTTL(t *testing.T) {
	f := setupEngine(t)
	in := carDef()
	in.TTLSeconds = 10
	car := f.create(t, f.svc, in)
	r := f.run(t, f.svc, EngineOptions{SweepEvery: time.Hour})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	c := get(t, f.svc, car.ID)
	if !c.Active || c.ExpiresAt.Sub(c.Since) != 10*time.Second {
		t.Fatalf("%+v", c)
	}
	f.clock.Add(11 * time.Second)
	en, _ := r.e.Lookup("car.driving")
	if en.Active || string(en.Value) != `{"driving":false}` || !en.Since.Equal(c.ExpiresAt) || !en.ExpiresAt.IsZero() {
		t.Fatalf("read must apply the expiry: %+v", en)
	}
	if c := get(t, f.svc, car.ID); !c.Active {
		t.Fatal("the sweeper ran although it is hourly")
	}
	_ = r.stop()
	f.run(t, f.svc, EngineOptions{SweepEvery: 20 * time.Millisecond})
	f.waitFor(t, "sweep", func() bool { return !get(t, f.svc, car.ID).Active })
	c2 := get(t, f.svc, car.ID)
	if !c2.Since.Equal(c.ExpiresAt) || !c2.ExpiresAt.IsZero() || c2.Revision != c.Revision+1 || c2.cause != CauseTTL {
		t.Fatalf("swept: %+v (%s)", c2, c2.cause)
	}
}

// requireSigned fails unless every message verifies with keys (default: the test's signing key).
func requireSigned(t *testing.T, f *efx, msgs []*jetstream.RawStreamMsg, keys ...statesig.Key) {
	t.Helper()
	if len(keys) == 0 {
		keys = []statesig.Key{f.signer.Key()}
	}
	for _, m := range msgs {
		if err := statesig.Verify(m.Subject, m.Header, m.Data, keys); err != nil {
			t.Fatalf("change event %s seq %d (%s): %v", m.Subject, m.Sequence, m.Header.Get(envelope.HeaderID), err)
		}
	}
}

func publishedChanges(t *testing.T, f *efx, subject string) []*jetstream.RawStreamMsg {
	t.Helper()
	ctx := context.Background()
	s, err := f.js.Stream(ctx, streams.Events)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []*jetstream.RawStreamMsg
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && seq > 0; seq++ {
		m, err := s.GetMsg(ctx, seq)
		if err != nil {
			continue
		}
		if m.Subject == subject {
			out = append(out, m)
		}
	}
	return out
}

// _sys.state.<name> and the stored change event are sent only after the commit, with the documented envelope.
func TestEngineNotificationsAfterCommit(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	quiet := carDef()
	quiet.Name, quiet.ChangeEvents = "car.quiet", false
	f.create(t, f.svc, quiet)
	type seen struct {
		doc       ChangeDoc
		committed int64
	}
	got := make(chan seen, 16)
	sub, err := f.nc.Subscribe("_sys.state.>", func(m *nats.Msg) {
		var d ChangeDoc
		_ = json.Unmarshal(m.Data, &d)
		var rev int64
		_ = f.db.R().QueryRow("SELECT v.revision FROM state_values v JOIN states s ON s.id = v.state_id WHERE s.name = ?", d.Name).Scan(&rev)
		if m.Header.Get(envelope.HeaderType) != ChangeType {
			d.Name = "bad type"
		}
		if err := statesig.VerifyMsg(m, []statesig.Key{f.signer.Key()}); err != nil {
			d.Name = "unsigned: " + err.Error()
		}
		got <- seen{d, rev}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	f.caughtUp(t, r, s)
	names := map[string]bool{}
	for range 2 {
		select {
		case x := <-got:
			if x.committed < x.doc.Revision || x.doc.Revision != 1 || x.doc.Cause != CauseEvent || x.doc.Seq != int64(s) || !x.doc.Active {
				t.Fatalf("notification before its commit or malformed: %+v", x)
			}
			names[x.doc.Name] = true
		case <-time.After(5 * time.Second):
			t.Fatal("no notification")
		}
	}
	if !names["car.driving"] || !names["car.quiet"] {
		t.Fatalf("notifications for %v", names)
	}
	f.waitFor(t, "change event", func() bool { return len(publishedChanges(t, f, "evt.pulse.state.changed.car.driving")) == 1 })
	m := publishedChanges(t, f, "evt.pulse.state.changed.car.driving")[0]
	var d ChangeDoc
	if err := json.Unmarshal(m.Data, &d); err != nil {
		t.Fatal(err)
	}
	if m.Header.Get(envelope.HeaderID) != ChangeMsgID(car.ID, 1) || m.Header.Get(envelope.HeaderType) != "pulse.state.changed.v1" ||
		m.Header.Get(envelope.HeaderSource) != "pulsed" || d.Name != "car.driving" || string(d.Value) != `{"driving":true,"trip":"a"}` || d.Revision != 1 {
		t.Fatalf("change event: %v %s", m.Header, m.Data)
	}
	if strings.Contains(string(m.Data), "payload") {
		t.Fatal("change event carries the payload")
	}
	requireSigned(t, f, []*jetstream.RawStreamMsg{m})
	// change_events: false publishes none (the notification still went out above).
	time.Sleep(300 * time.Millisecond)
	if n := len(publishedChanges(t, f, "evt.pulse.state.changed.car.quiet")); n != 0 {
		t.Fatalf("%d change events for a state without change_events", n)
	}
	f.waitFor(t, "published_rev", func() bool { return get(t, f.svc, car.ID).PublishedRev == 1 })
}

// At most one change event per state per second: further changes are coalesced into the latest value.
func TestEngineChangeEventsCoalesced(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	r := f.run(t, f.svc, EngineOptions{ChangeEventEvery: 2 * time.Second})
	var last uint64
	for i := range 6 {
		last = f.pub(t, "evt.car.driving.started", fmt.Sprintf(`{"trip":"t%d"}`, i))
		f.caughtUp(t, r, last) // each in its own commit window
	}
	f.waitFor(t, "first change event", func() bool { return len(publishedChanges(t, f, "evt.pulse.state.changed.car.driving")) >= 1 })
	if n := len(publishedChanges(t, f, "evt.pulse.state.changed.car.driving")); n != 1 {
		t.Fatalf("%d change events inside the rate limit", n)
	}
	f.waitFor(t, "coalesced change event", func() bool { return len(publishedChanges(t, f, "evt.pulse.state.changed.car.driving")) == 2 })
	ms := publishedChanges(t, f, "evt.pulse.state.changed.car.driving")
	var d ChangeDoc
	_ = json.Unmarshal(ms[1].Data, &d)
	if d.Revision != 6 || !strings.Contains(string(d.Value), "t5") || ms[1].Header.Get(envelope.HeaderID) != ChangeMsgID(car.ID, 6) {
		t.Fatalf("coalesced event: %s", ms[1].Data)
	}
	f.waitFor(t, "published_rev", func() bool { return get(t, f.svc, car.ID).PublishedRev == 6 })
}

// The engine never reads its own change events, even with an evt.> cover: no feedback loop.
func TestEngineSkipsOwnChangeEvents(t *testing.T) {
	f := setupEngine(t)
	all := f.create(t, f.svc, Input{Name: "all.events", Filters: []string{"evt.>"}, Value: "(state.value ?? 0) + 1",
		Initial: json.RawMessage("0"), ChangeEvents: true})
	r := f.run(t, f.svc, EngineOptions{ChangeEventEvery: 10 * time.Millisecond})
	if !r.e.Status().Wide {
		t.Fatal("an evt.> filter must be reported as a wide cover")
	}
	var last uint64
	for range 3 {
		last = f.pub(t, "evt.a.b.c", "")
		f.caughtUp(t, r, last)
		time.Sleep(50 * time.Millisecond)
	}
	f.waitFor(t, "change events", func() bool { return len(publishedChanges(t, f, "evt.pulse.state.changed.all.events")) == 3 })
	time.Sleep(300 * time.Millisecond)
	if c := get(t, f.svc, all.ID); string(c.Value) != "3" || c.Matched != 3 {
		t.Fatalf("the state counted its own change events: %+v", c)
	}
}

// A crash after the commit but before publishing republishes the latest value at start; a crash after publishing but
// before published_rev was recorded does not publish it again. No duplicates either way.
func TestEngineChangeEventsAfterCrash(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	settle(t, f.db)
	subject := "evt.pulse.state.changed.car.driving"

	var armed atomic.Bool
	armed.Store(true)
	r := f.run(t, f.svc, EngineOptions{crash: crashAt("after-commit", &armed)})
	s := f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	if c := get(t, f.svc, car.ID); c.Revision != 1 || c.PublishedRev != 0 {
		t.Fatalf("committed: %+v", c)
	}
	if n := len(publishedChanges(t, f, subject)); n != 0 {
		t.Fatalf("published before the crash point: %d", n)
	}
	r = f.run(t, f.svc, EngineOptions{})
	f.caughtUp(t, r, s)
	f.waitFor(t, "republished", func() bool { return get(t, f.svc, car.ID).PublishedRev == 1 })
	if n := len(publishedChanges(t, f, subject)); n != 1 {
		t.Fatalf("%d change events after the restart, want 1", n)
	}
	_ = r.stop()

	// Published, then a crash before published_rev reaches the database.
	armed.Store(false)
	var crashNext atomic.Bool
	crashNext.Store(true)
	r = f.run(t, f.svc, EngineOptions{crash: func(p string) bool { return crashNext.Load() && p == "commit:acks" }})
	f.pub(t, "evt.car.driving.stopped", "")
	f.waitFor(t, "second change event", func() bool { return len(publishedChanges(t, f, subject)) == 2 })
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	if c := get(t, f.svc, car.ID); c.Revision != 2 || c.PublishedRev != 1 {
		t.Fatalf("before restart: %+v", c)
	}
	r = f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "recorded", func() bool { return get(t, f.svc, car.ID).PublishedRev == 2 })
	time.Sleep(200 * time.Millisecond)
	if n := len(publishedChanges(t, f, subject)); n != 2 {
		t.Fatalf("%d change events, want 2 (no duplicate)", n)
	}
	requireSigned(t, f, publishedChanges(t, f, subject))
	_ = r.stop()
}

// The signing key survives restarts in the key set; after a rotation the previous public key stays listed. A crash
// between publishing and recording, then a start with a new key: the stored event still verifies (old key), so it is
// recognised and not published again; the next change is signed with the new key.
func TestEngineChangeEventsSignedAcrossKeyRotation(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	subject := "evt.pulse.state.changed.car.driving"
	var crashNext atomic.Bool
	crashNext.Store(true)
	r := f.run(t, f.svc, EngineOptions{crash: func(p string) bool { return crashNext.Load() && p == "commit:acks" }})
	f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	f.waitFor(t, "change event", func() bool { return len(publishedChanges(t, f, subject)) == 1 })
	if err := r.wait(t); !errors.Is(err, errCrashed) {
		t.Fatalf("run: %v", err)
	}
	if c := get(t, f.svc, car.ID); c.Revision != 1 || c.PublishedRev != 0 {
		t.Fatalf("before restart: %+v", c)
	}
	old := f.signer.Key()
	rotated, err := statesig.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	keys := []statesig.Key{rotated.Key(), old}
	r = f.run(t, f.svc, EngineOptions{Signer: rotated, Keys: keys})
	f.waitFor(t, "recorded", func() bool { return get(t, f.svc, car.ID).PublishedRev == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := len(publishedChanges(t, f, subject)); n != 1 {
		t.Fatalf("%d change events after the restart, want 1", n)
	}
	s := f.pub(t, "evt.car.driving.stopped", "")
	f.caughtUp(t, r, s)
	f.waitFor(t, "second change event", func() bool { return len(publishedChanges(t, f, subject)) == 2 })
	ms := publishedChanges(t, f, subject)
	requireSigned(t, f, ms[:1], old)
	requireSigned(t, f, ms[1:], rotated.Key())
	if err := statesig.Verify(ms[1].Subject, ms[1].Header, ms[1].Data, []statesig.Key{old}); !errors.Is(err, statesig.ErrUnknownKey) {
		t.Fatalf("new event verified with the old key: %v", err)
	}
}

// Resets go through the engine: audited in the same transaction, at engine time; changed_at moves only with the value.
func TestEngineReset(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	in := carDef()
	in.Value = "{'driving': false}" // set, with the initial value
	car := f.create(t, f.svc, in)
	if _, err := f.svc.Reset(ctx, "missing", admin); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "")
	f.caughtUp(t, r, s)
	before := get(t, f.svc, car.ID)
	if !before.Active {
		t.Fatalf("%+v", before)
	}
	got, err := f.svc.Reset(ctx, car.ID, admin)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Current
	if c.Active || c.Revision != 2 || !c.ChangedAt.Equal(before.ChangedAt) || !c.Since.After(before.Since) || c.cause != CauseReset {
		t.Fatalf("reset: %+v", c)
	}
	again, _ := f.svc.Reset(ctx, car.ID, admin)
	if again.Current.Revision != 2 {
		t.Fatalf("reset of a cleared state changed it: %+v", again.Current)
	}
	es, _ := audit.List(ctx, f.db, audit.Filter{Action: "state.reset", Limit: 10})
	if len(es) != 2 || es[1].Details["was_active"] != true || es[0].Details["was_active"] != false {
		t.Fatalf("audit: %+v", es)
	}
}

// A changed initial value is reported by a cleared state through the engine's commit.
func TestEngineInitialChangeWhileCleared(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	in := carDef()
	st := f.create(t, f.svc, in)
	r := f.run(t, f.svc, EngineOptions{})
	in.Initial, in.Version, in.Enabled = json.RawMessage(`{"driving":"no"}`), st.Version, true
	st2, err := f.svc.Update(ctx, st.ID, in, admin)
	if err != nil {
		t.Fatal(err)
	}
	f.waitFor(t, "new initial", func() bool { return string(get(t, f.svc, st.ID).Value) == `{"driving":"no"}` })
	if c := get(t, f.svc, st.ID); c.Revision != 1 || c.cause != CauseBackfill {
		t.Fatalf("%+v", c)
	}
	in.Version, in.Description = st2.Version, "same initial"
	if _, err := f.svc.Update(ctx, st.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	if err := r.e.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if c := get(t, f.svc, st.ID); c.Revision != 1 {
		t.Fatalf("revision bumped without a value change: %+v", c)
	}
}

// Crashes injected between the pending event window and a TTL sweep or a reset replay to the values of a run without
// a crash: no event is applied twice.
func TestEngineCrashAroundTTLAndReset(t *testing.T) {
	for _, point := range []string{"commit:ttl", "commit:reset"} {
		t.Run(point, func(t *testing.T) {
			f := setupEngine(t)
			ctx := context.Background()
			for _, in := range scenarioDefs() {
				in.ChangeEvents = false
				f.create(t, f.svc, in)
			}
			startFrom(t, f.db, 0)
			var armed atomic.Bool
			// Long commit interval: the crash point's commit carries the pending window of events.
			r := f.run(t, f.svc, EngineOptions{CommitEvery: time.Hour, CommitMessages: 10_000, SweepEvery: 10 * time.Millisecond,
				crash: crashAt(point, &armed)})
			last := publishScenario(t, f)
			f.waitFor(t, "processed", func() bool { s := r.e.Status(); return s.Processed >= last && s.CaughtUp })
			armed.Store(true)
			switch point {
			case "commit:ttl":
				f.clock.Add(2 * time.Hour) // car.ttl expires; the sweep commits with the pending window and crashes
			case "commit:reset":
				st, _ := f.svc.GetByName(ctx, "spaces.active")
				if _, err := f.svc.Reset(ctx, st.ID, admin); !errors.Is(err, errCrashed) {
					t.Fatalf("reset: %v", err)
				}
			}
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
			if point == "commit:ttl" {
				f.waitFor(t, "ttl", func() bool { st, _ := f.svc.GetByName(ctx, "car.ttl"); return !st.Current.Active })
			}
			_ = r2.stop()
			want := reference(t, f, last, func(rr *running) {
				if point == "commit:ttl" {
					f.waitFor(t, "reference ttl", func() bool { return !snapshotValues(t, rr.e.svc)["car.ttl"].Active })
				}
			})
			sameValues(t, snapshotValues(t, f.svc), want)
		})
	}
}

// While the engine lags (num_pending > 0 on its consumer), no TTL sweep or reset runs and engine time is the newest
// processed stream time; once caught up they run.
func TestEngineWaitsWhileLagging(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	in := carDef()
	in.TTLSeconds = 10
	car := f.create(t, f.svc, in)
	f.create(t, f.svc, Input{Name: "busy", Filters: []string{"evt.busy.>"}, Value: "seq"})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	_ = r.stop()

	var last uint64
	for range 60 {
		last = f.pub(t, "evt.busy.x.y", "")
	}
	f.clock.Add(time.Hour) // the car's TTL passed long ago by the wall clock
	slow := make(chan struct{})
	r = f.run(t, f.svc, EngineOptions{SweepEvery: 5 * time.Millisecond, afterMessage: func() { <-slow }})
	resetDone := make(chan error, 1)
	go func() { _, err := f.svc.Reset(ctx, car.ID, admin); resetDone <- err }()
	// Let a few messages through: the engine lags.
	for range 5 {
		slow <- struct{}{}
	}
	st := r.e.Status()
	if st.CaughtUp || st.Lag == 0 {
		t.Fatalf("not lagging: %+v", st)
	}
	if wall := f.clock.Now(); !st.EngineTime.Before(wall.Add(-30 * time.Minute)) {
		t.Fatalf("engine time %s while lagging must be the newest stream time, not the wall clock %s", st.EngineTime, wall)
	}
	select {
	case err := <-resetDone:
		t.Fatalf("reset ran while lagging: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if c := get(t, f.svc, car.ID); !c.Active {
		t.Fatal("the TTL sweep ran while lagging")
	}
	close(slow)
	if err := <-resetDone; err != nil {
		t.Fatal(err)
	}
	f.caughtUp(t, r, last)
	c := get(t, f.svc, car.ID)
	if c.Active {
		t.Fatalf("%+v", c)
	}
}

// Caught up means the filtered consumer has nothing pending: TTL fires on time while unrelated subjects keep publishing.
func TestEngineTTLWithBusyUnrelatedSubjects(t *testing.T) {
	f := setupEngine(t)
	in := carDef()
	in.TTLSeconds = 10
	car := f.create(t, f.svc, in)
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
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
				m := nats.NewMsg("evt.noise.busy.x")
				_, _ = f.js.PublishMsg(context.Background(), m)
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()
	time.Sleep(200 * time.Millisecond)
	f.clock.Add(11 * time.Second)
	f.waitFor(t, "TTL while busy", func() bool { return !get(t, f.svc, car.ID).Active })
	if !r.e.Status().CaughtUp {
		t.Fatal("unrelated subjects made the engine lag")
	}
}

// The engine stops within PL-OPS-010's 20 s, committing its window.
func TestEngineStops(t *testing.T) {
	f := setupEngine(t)
	car := f.create(t, f.svc, carDef())
	r := f.run(t, f.svc, EngineOptions{CommitEvery: time.Hour, CommitMessages: 10_000})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.waitFor(t, "processed", func() bool { return r.e.Status().Processed >= s })
	start := time.Now()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("stop took %s", d)
	}
	if c := get(t, f.svc, car.ID); !c.Active {
		t.Fatal("the final window was not committed")
	}
}

// goleak: the engine leaves no goroutine behind (consumer, publisher, loop).
func TestEngineNoLeaks(t *testing.T) {
	f := setupEngine(t)
	f.create(t, f.svc, carDef())
	ignore := goleak.IgnoreCurrent()
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	f.waitFor(t, "change event", func() bool { return len(publishedChanges(t, f, "evt.pulse.state.changed.car.driving")) == 1 })
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// The embedded test server keeps the ordered consumer's server-side goroutines until its inactive threshold;
	// they are the server's, not the engine's.
	goleak.VerifyNone(t, ignore,
		goleak.IgnoreAnyFunction("github.com/nats-io/nats-server/v2/server.(*consumer).loopAndGatherMsgs"),
		goleak.IgnoreAnyFunction("github.com/nats-io/nats-server/v2/server.(*consumer).processInboundAcks"),
		goleak.IgnoreAnyFunction("github.com/nats-io/nats-server/v2/server.(*consumer).processInboundNextMsgReqs"))
}

// PL-OPS-010: with NATS down and change events queued, Run still returns within its bound (the drain is a hard
// deadline for the publish in flight too). What was not published is republished after the restart, once.
func TestEngineStopsWithNATSDownAndQueuedChangeEvents(t *testing.T) {
	f := setupEngine(t)
	const n = 6
	ids := make([]string, n)
	for i := range n {
		on, off := fmt.Sprintf("evt.dev.s%d.on", i), fmt.Sprintf("evt.dev.s%d.off", i)
		st := f.create(t, f.svc, Input{Name: fmt.Sprintf("dev.s%d", i), Filters: []string{on, off},
			Set: "subject == '" + on + "'", Clear: "subject == '" + off + "'", Value: "{'on': true}",
			Initial: json.RawMessage(`{"on": false}`), ChangeEvents: true})
		ids[i] = st.ID
	}
	subject := func(i int) string { return fmt.Sprintf("evt.pulse.state.changed.dev.s%d", i) }
	r := f.run(t, f.svc, EngineOptions{ChangeEventEvery: time.Hour})
	var s uint64
	for i := range n {
		s = f.pub(t, fmt.Sprintf("evt.dev.s%d.on", i), "")
	}
	f.caughtUp(t, r, s)
	for i := range n {
		f.waitFor(t, "first change events", func() bool { return len(publishedChanges(t, f, subject(i))) == 1 })
	}
	for i := range n {
		s = f.pub(t, fmt.Sprintf("evt.dev.s%d.off", i), "")
	}
	f.caughtUp(t, r, s) // revision 2 of every state is committed and queued behind the rate limit
	f.waitFor(t, "published revisions recorded", func() bool { return get(t, f.svc, ids[n-1]).PublishedRev == 1 })

	f.env.Shutdown()
	start := time.Now()
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 12*time.Second {
		t.Fatalf("stop took %s with NATS down, want about the %s drain bound", d, shutdownPublish)
	}
	for i := range n {
		if c := get(t, f.svc, ids[i]); c.Revision != 2 || c.PublishedRev != 1 {
			t.Fatalf("state %d: %+v", i, c)
		}
	}

	f.env.Restart()
	f.run(t, f.svc, EngineOptions{ChangeEventEvery: time.Hour})
	for i := range n {
		f.waitFor(t, "republished", func() bool { return get(t, f.svc, ids[i]).PublishedRev == 2 })
	}
	for i := range n {
		msgs := publishedChanges(t, f, subject(i))
		if len(msgs) != 2 || msgs[0].Header.Get(envelope.HeaderID) == msgs[1].Header.Get(envelope.HeaderID) {
			t.Fatalf("state %d: %d change events after the restart, want 2 distinct revisions", i, len(msgs))
		}
		requireSigned(t, f, msgs)
	}
}

// A failed reset (here: its audit entry cannot be written) is rolled back in memory: the next commit does not write it,
// readers never see it, and no reset change is announced; a later reset is audited.
func TestEngineFailedResetIsRolledBack(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	in := carDef()
	in.Value = "{'driving': true}"
	car := f.create(t, f.svc, in)
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	before := get(t, f.svc, car.ID)
	if !before.Active {
		t.Fatalf("%+v", before)
	}
	boom := errors.New("injected audit failure")
	if err := r.e.reset(ctx, car.ID, func(*sql.Tx, bool) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("reset: %v", err)
	}
	if en, _ := r.e.Lookup("car.driving"); !en.Active || en.Revision != before.Revision {
		t.Fatalf("readers see the failed reset: %+v", en)
	}
	// An event that commits a window later must not carry the failed reset along.
	s = f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	if err := r.e.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	c := get(t, f.svc, car.ID)
	if !c.Active || c.cause == CauseReset || c.Revision != before.Revision {
		t.Fatalf("the failed reset landed on the next commit: %+v", c)
	}
	if es, _ := audit.List(ctx, f.db, audit.Filter{Action: "state.reset", Limit: 10}); len(es) != 0 {
		t.Fatalf("audit rows after a failed reset: %+v", es)
	}
	// The engine is not stuck: a reset works and is audited.
	if _, err := f.svc.Reset(ctx, car.ID, admin); err != nil {
		t.Fatal(err)
	}
	c = get(t, f.svc, car.ID)
	if c.Active || c.cause != CauseReset {
		t.Fatalf("%+v", c)
	}
	if es, _ := audit.List(ctx, f.db, audit.Filter{Action: "state.reset", Limit: 10}); len(es) != 1 {
		t.Fatalf("audit rows: %+v", es)
	}
}

// A changed initial value that was committed while no engine ran is applied at the next start (load), not only by a
// reload.
func TestEngineInitialChangeAppliedAtStart(t *testing.T) {
	f := setupEngine(t)
	ctx := context.Background()
	in := carDef()
	st := f.create(t, f.svc, in)
	r := f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "running", func() bool { return r.e.Status().Running })
	_ = r.stop()
	in.Initial, in.Version, in.Enabled = json.RawMessage(`{"driving":"no"}`), st.Version, true
	if _, err := f.svc.Update(ctx, st.ID, in, admin); err != nil {
		t.Fatal(err)
	}
	if c := get(t, f.svc, st.ID); string(c.Value) != `{"driving":false}` {
		t.Fatalf("Update wrote the value: %+v", c)
	}
	r = f.run(t, f.svc, EngineOptions{})
	f.waitFor(t, "new initial", func() bool { return string(get(t, f.svc, st.ID).Value) == `{"driving":"no"}` })
	if c := get(t, f.svc, st.ID); c.Revision != 1 || c.cause != CauseBackfill {
		t.Fatalf("%+v", c)
	}
	if en, _ := r.e.Lookup("car.driving"); string(en.Value) != `{"driving":"no"}` {
		t.Fatalf("snapshot: %+v", en)
	}
}

// The TTL sweep cannot clear a state ahead of an event it has not seen: the event is stored (with a stream time before
// the expiry) after the last delivered message, while the wall clock is already past the expiry. The sweep waits for
// the consumer to be drained, so the state is renewed by the event and expires once, at the renewed expiry, as in a
// replay.
func TestEngineSweepWaitsForUndeliveredEvent(t *testing.T) {
	f := setupEngine(t)
	in := carDef()
	in.TTLSeconds = 3600
	car := f.create(t, f.svc, in)
	var armed atomic.Bool
	r := f.run(t, f.svc, EngineOptions{SweepEvery: 10 * time.Millisecond, beforeSweep: func() {
		if armed.CompareAndSwap(true, false) {
			m := nats.NewMsg("evt.car.driving.started")
			m.Data = []byte(`{"trip":"b"}`)
			if _, err := f.js.PublishMsg(context.Background(), m); err != nil {
				t.Error(err)
			}
		}
	}})
	s := f.pub(t, "evt.car.driving.started", `{"trip":"a"}`)
	f.caughtUp(t, r, s)
	f.clock.Add(2 * time.Hour) // past the expiry by the wall clock; the second event's stream time is before it
	armed.Store(true)
	f.waitFor(t, "expired after the renewal", func() bool { return !get(t, f.svc, car.ID).Active })
	time.Sleep(300 * time.Millisecond)
	c := get(t, f.svc, car.ID)
	// set (a), set (b: renewed, not cleared first), ttl: a flap would add a clear and a set.
	if c.Revision != 3 || c.cause != CauseTTL {
		t.Fatalf("revision %d cause %s, want 3 and ttl: the sweep ran ahead of the undelivered event", c.Revision, c.cause)
	}
}

// While the engine lags, reads apply expiry at engine time: a backlog event can still renew the TTL the wall clock has
// passed, so a reader must not see a clear the engine will not commit.
func TestEngineReadsUseEngineTimeWhileLagging(t *testing.T) {
	f := setupEngine(t)
	in := carDef()
	in.TTLSeconds = 10
	car := f.create(t, f.svc, in)
	f.create(t, f.svc, Input{Name: "busy", Filters: []string{"evt.busy.>"}, Value: "seq"})
	r := f.run(t, f.svc, EngineOptions{})
	s := f.pub(t, "evt.car.driving.started", "{}")
	f.caughtUp(t, r, s)
	_ = r.stop()
	var last uint64
	for range 60 {
		last = f.pub(t, "evt.busy.x.y", "")
	}
	f.clock.Add(time.Hour)
	slow := make(chan struct{})
	r = f.run(t, f.svc, EngineOptions{SweepEvery: 5 * time.Millisecond, afterMessage: func() { <-slow }})
	if en, _ := r.e.Lookup("car.driving"); !en.Active {
		t.Fatalf("expired on read before any backlog event was processed: %+v", en)
	}
	for range 5 {
		slow <- struct{}{}
	}
	if st := r.e.Status(); st.CaughtUp {
		t.Fatalf("not lagging: %+v", st)
	}
	if en, _ := r.e.Lookup("car.driving"); !en.Active {
		t.Fatalf("expired on read by the wall clock while lagging: %+v", en)
	}
	for _, en := range r.e.Entries() {
		if en.Name == "car.driving" && !en.Active {
			t.Fatalf("Entries expired by the wall clock while lagging: %+v", en)
		}
	}
	close(slow)
	f.caughtUp(t, r, last)
	f.waitFor(t, "expired once caught up", func() bool { return !get(t, f.svc, car.ID).Active })
	if en, _ := r.e.Lookup("car.driving"); en.Active {
		t.Fatalf("%+v", en)
	}
}
