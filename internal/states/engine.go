package states

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// Engine defaults (design §5.2, §5.5, §5.6).
const (
	DefaultCommitEvery      = 250 * time.Millisecond
	DefaultCommitMessages   = 200
	DefaultSweepEvery       = time.Second
	DefaultChangeEventEvery = time.Second
	// idleWait bounds how long the loop blocks waiting for a message, so control requests (reload, reset) and the
	// TTL sweep are served within it.
	idleWait = 50 * time.Millisecond
	// retryEvery is the pause before restarting a failed consumer or retrying a failed commit.
	retryEvery = time.Second
	// shutdownPublish bounds how long Run keeps publishing queued change events on shutdown. What is left is
	// republished at the next start (published_rev < revision), well inside PL-OPS-010's 20 s.
	shutdownPublish = 3 * time.Second
)

// Change causes (the "cause" of change notifications and change events, §5.6).
const (
	CauseEvent    = "event"
	CauseTick     = "tick"
	CauseTTL      = "ttl"
	CauseReset    = "reset"
	CauseBackfill = "backfill"
)

// EngineOptions configure the engine. Zero values take the defaults.
type EngineOptions struct {
	Log *slog.Logger
	// Now is the wall clock (tests inject one). Engine time is max(Now, newest processed stream time) while caught up,
	// and the newest processed stream time while the engine lags (§5.2).
	Now              func() time.Time
	CommitEvery      time.Duration
	CommitMessages   int
	SweepEvery       time.Duration
	ChangeEventEvery time.Duration
	// Signer signs change notifications and events (the key set's state signing key); nil uses a random key (tests).
	Signer *statesig.Signer
	// Keys verify change events already stored (the check at start before a re-publish); default: Signer's key.
	Keys []statesig.Key

	// crash, when set, is asked at each crash point ("commit:events", "commit:ttl", "commit:tick", "commit:reset",
	// "commit:reload", "commit:acks" (a commit recording published revisions), "after-commit"); true stops Run there at once, as a crash would: nothing more is committed or
	// published. Tests only.
	crash func(point string) bool
	// afterMessage, when set, runs after each processed message (tests: slow the engine down to make it lag).
	afterMessage func()
	// beforeSweep, when set, runs at the start of every TTL sweep (tests: publish an event the engine has not seen).
	beforeSweep func()
	// backfillMaxMsgs and backfillMaxTime replace the catch-up caps (BackfillMaxMessages, BackfillMaxTime) in tests;
	// backfillMsg, when set, runs in applyMsg after each message a catch-up applies (tests: slow a catch-up down), and backfillHold, when set, blocks the catch-up goroutine (never the engine loop) after each message it applies until the channel is closed (see HoldBackfill).
	backfillMaxMsgs int
	backfillMaxTime time.Duration
	backfillMsg     func()
	backfillHold    <-chan struct{}
	// backfillEvent, when set, is told about catch-ups: "start", "restart" (time cap), "cancel", "fallback" and
	// "handover", with the state's ID.
	backfillEvent func(kind, id string)
	// beforeHandOver, when set, runs in the catch-up goroutine each time it is about to ask the loop for the
	// hand-over (tests: let the live engine process events the hand-over must then read up to H).
	beforeHandOver func()
}

// Status is the engine's state for the admin API and metrics.
type Status struct {
	Running    bool
	CaughtUp   bool
	Checkpoint uint64    // last committed sequence
	Processed  uint64    // last processed sequence (committed or pending)
	EngineTime time.Time // max(wall clock, newest processed stream time) while caught up; the latter while lagging
	Lag        uint64    // messages matching the cover that are not delivered yet (the filtered consumer's num_pending)
	Cover      []string  // the shared consumer's filter subjects
	Wide       bool      // the cover degenerated to evt.>
	Backfills  int       // backfills pending or running (§5.4, §5.7.4)
}

// Engine evaluates every enabled state from one ordered consumer on EVENTS (design §5). All evaluation and every
// write of state values happen on its loop (Run); other goroutines talk to it through requests.
type Engine struct {
	svc *Service
	db  *store.DB
	js  jetstream.JetStream
	nc  *nats.Conn
	o   EngineOptions
	log *slog.Logger
	ev  *expr.Evaluator

	snap atomic.Pointer[snapshot]
	// newestPub is newestMs for readers on other goroutines (the clock of reads while the engine lags).
	newestPub atomic.Int64
	status    atomic.Pointer[Status]
	reqs      chan *request
	reload    chan struct{}
	pub       *publisher

	// Loop state: only the goroutine running Run touches these.
	defs       map[string]*stateDef
	vals       map[string]*val
	trie       *subjectTrie
	cover      []string
	wide       bool
	cons       jetstream.Consumer
	iter       jetstream.MessagesContext
	retryAt    time.Time
	lastSeq    uint64 // last processed sequence (committed or pending)
	committed  uint64 // last committed checkpoint
	newestMs   int64  // newest processed stream time
	numPending uint64
	pendingNP  bool // numPending is known from the last message (else ask the consumer when idle)
	caughtUp   bool
	pendingN   int // messages processed since the last commit
	firstAt    time.Time
	dirty      map[string]bool
	changed    map[string]bool // states whose active/value changed since the last commit
	reloadDue  bool
	snapStale  bool // the definitions changed but their commit failed: the next commit rebuilds the snapshot
	blocked    bool // the last commit failed: stop consuming until one succeeds
	lastSweep  time.Time
	waiting    []*request
	running    *request

	// State actions (ADR-0054): the loaded actions by state ID, the firings and runtime changes the next commit writes.
	actions    map[string][]*actionRule
	actQ       []outboxRow
	actDirty   map[string]bool
	actDropped []outboxRow // firings the last writeActions found no room for
	actReload  chan struct{}

	// Windows (§5.7), by state ID in definition order, and the min-heap of their expiry boundaries (§5.7.3).
	wins        map[string][]*window
	expiries    expiryHeap
	windowCount int
	winMem      int64 // estimated bytes held by windows
	stateMem    int64 // estimated bytes held by definitions, programs and values
	memPub      atomic.Int64
	winMemPub   atomic.Int64
	tickCount   atomic.Int64 // ticks committed (tests)

	// Backfills (§5.4, §5.7.4): the pending requests by state ID (state_backfills), and the catch-up running in its
	// own goroutine, if any (at most one at a time).
	jobs map[string]*bfJob
	bf   *catchup
	// staging marks a backfill's staging copy of the engine: it evaluates one state and never commits.
	staging bool
	// dry marks the engine of a dry run (DryRun): it counts no evaluation error metric. Unlike staging it is not a
	// backfill, whose errors are real.
	dry bool
	// trace, when set (the dry run only), records the results of the clear and set expressions of the event applied.
	trace *evalTrace
}

type request struct {
	ctx      context.Context
	caughtUp bool // wait until the engine has caught up (resets, §5.2)
	fn       func(ctx context.Context) error
	done     chan error
}

var errCrashed = errors.New("states: engine stopped by an injected crash")

type crashPanic struct{ point string }

// NewEngine returns an engine for the service's states. js and nc are pulsed's APP connection: change events are
// published into EVENTS with js, notifications on _sys.state.<name> with nc (nil disables notifications). The
// service's Reset and definition changes go through the engine from now on.
func NewEngine(svc *Service, js jetstream.JetStream, nc *nats.Conn, o EngineOptions) *Engine {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CommitEvery <= 0 {
		o.CommitEvery = DefaultCommitEvery
	}
	if o.CommitMessages <= 0 {
		o.CommitMessages = DefaultCommitMessages
	}
	if o.SweepEvery <= 0 {
		o.SweepEvery = DefaultSweepEvery
	}
	if o.ChangeEventEvery <= 0 {
		o.ChangeEventEvery = DefaultChangeEventEvery
	}
	if o.Signer == nil {
		s, err := statesig.GenerateSigner()
		if err != nil {
			panic(fmt.Sprintf("states: generate a signing key: %v", err))
		}
		o.Signer = s
	}
	if len(o.Keys) == 0 {
		o.Keys = []statesig.Key{o.Signer.Key()}
	}
	log := o.Log.With("component", "states")
	ev := expr.NewEvaluator()
	ev.Log = log
	e := &Engine{svc: svc, db: svc.db, js: js, nc: nc, o: o, log: log, ev: ev,
		reqs: make(chan *request), reload: make(chan struct{}, 1), actReload: make(chan struct{}, 1), actDirty: map[string]bool{}}
	e.snap.Store(&snapshot{byName: map[string]*Entry{}})
	e.status.Store(&Status{})
	e.pub = newPublisher(e)
	svc.engine = e
	return e
}

// Reload makes the engine reread the definitions (after a create, update or delete). It does not block.
func (e *Engine) Reload() {
	select {
	case e.reload <- struct{}{}:
	default:
	}
}

// Status returns the engine's current status.
func (e *Engine) Status() Status { return *e.status.Load() }

// do runs fn on the engine's loop and waits for it.
func (e *Engine) do(ctx context.Context, caughtUp bool, fn func(ctx context.Context) error) error {
	r := &request{ctx: ctx, caughtUp: caughtUp, fn: fn, done: make(chan error, 1)}
	select {
	case e.reqs <- r:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Flush applies pending definition changes and commits the pending window now. It does not wait for the engine to
// catch up.
func (e *Engine) Flush(ctx context.Context) error {
	return e.do(ctx, false, func(ctx context.Context) error {
		if e.reloadDue {
			if err := e.applyReload(ctx); err != nil {
				return err
			}
		}
		return e.commit(ctx, "commit:events", nil)
	})
}

// reset clears a state to its initial value through the commit path (§5.2): it waits until the engine has caught up,
// and commits the pending event window, the reset and also(tx) (the audit entry) in one transaction. The time is
// engine time.
func (e *Engine) reset(ctx context.Context, id string, also func(tx *sql.Tx, wasActive bool) error) error {
	return e.do(ctx, true, func(ctx context.Context) error {
		if e.reloadDue {
			if err := e.applyReload(ctx); err != nil {
				return err
			}
		}
		d, v := e.defs[id], e.vals[id]
		if d == nil || v == nil {
			return ErrNotFound
		}
		if e.backfilling(id) {
			return ErrBackfilling
		}
		was := v.active
		saved, wasDirty, wasChanged := *v, e.dirty[id], e.changed[id]
		acts := e.saveActions(id)
		e.transition(id, false, d.initial, e.nowMs(), CauseReset, nil)
		err := e.commit(ctx, "commit:reset", func(tx *sql.Tx) error { return also(tx, was) })
		if err != nil {
			// Neither the reset nor its audit entry was committed: the value must not reach the database with the
			// next commit (without the audit entry), nor be announced or served as a reset.
			*v = saved
			e.restoreActions(acts)
			if !wasDirty {
				delete(e.dirty, id)
			}
			if !wasChanged {
				delete(e.changed, id)
			}
		}
		return err
	})
}

// Run evaluates states until ctx ends, then commits the pending window and returns (within PL-OPS-010's 20 s). It
// returns early only when the database cannot be read at start.
func (e *Engine) Run(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			cp, ok := r.(crashPanic)
			if !ok {
				panic(r)
			}
			e.log.Warn("states: injected crash", "point", cp.point)
			e.stopCatchup()
			e.stopConsumer()
			e.pub.stop(0)
			e.failRequests(errCrashed)
			err = errCrashed
		}
		e.setStatus(false)
	}()
	if err := e.start(ctx); err != nil {
		return err
	}
	e.pub.run(ctx)
	for ctx.Err() == nil {
		e.step(ctx)
	}
	e.shutdown() //nolint:contextcheck // the final commit and publish outlive Run's ctx (it is done)
	return nil
}

// failRequests answers every request with err. The running request is also in e.waiting (and requests served
// earlier in the same pass may be too), so the answers do not block: done holds one answer, and a request answered
// already keeps its first one.
func (e *Engine) failRequests(err error) {
	answer := func(r *request) {
		select {
		case r.done <- err:
		default:
		}
	}
	if e.running != nil {
		answer(e.running)
		e.running = nil
	}
	for _, r := range e.waiting {
		answer(r)
	}
	e.waiting = nil
	for {
		select {
		case r := <-e.reqs:
			answer(r)
		default:
			return
		}
	}
}

func (e *Engine) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.stopCatchup()                                             // nothing of it is committed; the request stays and runs again at the next start
	if err := e.commit(ctx, "commit:events", nil); err != nil { //nolint:contextcheck // the final commit outlives Run's ctx
		e.log.Warn("states: final commit", "err", err)
	}
	e.stopConsumer()
	e.failRequests(errors.New("states: engine stopped"))
	e.pub.stop(shutdownPublish)
	// Record what the publisher managed to publish; the rest is republished at the next start.
	if e.pub.hasAcks() {
		if err := e.commit(ctx, "commit:events", nil); err != nil { //nolint:contextcheck // as above
			e.log.Warn("states: final commit of published revisions", "err", err)
		}
	}
}

// start loads the checkpoint, definitions and values, retrying until ctx ends if NATS or the database fail.
func (e *Engine) start(ctx context.Context) error {
	for {
		err := e.load(ctx)
		if err == nil {
			return nil
		}
		e.log.Warn("states: start", "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryEvery):
		}
	}
}

func (e *Engine) load(ctx context.Context) error {
	s, err := e.js.Stream(ctx, streams.Events)
	if err != nil {
		return fmt.Errorf("EVENTS stream: %w", err)
	}
	st := s.CachedInfo().State
	var cp int64
	err = e.db.R().QueryRowContext(ctx, "SELECT last_seq FROM state_engine WHERE id = 1").Scan(&cp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// First start: begin after the stream's last sequence; per-state backfill provides history (§5.5).
		cp = int64(st.LastSeq) //nolint:gosec // sequences fit int64
		if err := e.db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO state_engine(id, last_seq, updated_at) VALUES (1, ?, ?)", cp, store.Ms(e.o.Now()))
			return err
		}); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	e.lastSeq, e.committed = uint64(cp), uint64(cp) //nolint:gosec // checkpoints are non-negative
	if e.lastSeq > st.LastSeq {
		// EVENTS was restored from an older backup or recreated: nothing after the stream's end can be replayed.
		e.log.Warn("states: checkpoint is ahead of the EVENTS stream; continuing from the stream's last sequence",
			"checkpoint", e.lastSeq, "last_seq", st.LastSeq)
		e.lastSeq = st.LastSeq
		if err := e.writeCheckpoint(ctx, e.lastSeq); err != nil {
			return err
		}
		e.committed = e.lastSeq
		if err := e.backfillAll(ctx, "checkpoint ahead of the stream"); err != nil {
			return err
		}
	} else if st.FirstSeq > 0 && e.lastSeq+1 < st.FirstSeq {
		// Old events were discarded (max_bytes): continue from the first available sequence, keeping the values.
		e.log.Info("states: checkpoint is behind the EVENTS stream's first sequence; continuing from it",
			"checkpoint", e.lastSeq, "first_seq", st.FirstSeq)
	}
	e.defs, e.vals = map[string]*stateDef{}, map[string]*val{}
	e.dirty, e.changed = map[string]bool{}, map[string]bool{}
	e.wins, e.expiries, e.windowCount, e.winMem = map[string][]*window{}, nil, 0, 0
	if err := e.loadDefinitions(ctx); err != nil {
		return err
	}
	e.actions, e.actQ, e.actDirty = nil, nil, map[string]bool{}
	if err := e.loadActions(ctx); err != nil {
		return err
	}
	// Backfills requested before this start (a crash before they finished) resume (§5.4).
	if err := e.loadJobs(ctx); err != nil {
		return err
	}
	// A definition change committed before this start (pulsed stopped before the engine reloaded) is reconciled here.
	if err := e.reconcileInitial(ctx); err != nil {
		return err
	}
	e.rebuildSnapshot()
	e.setStatus(true)
	e.pub.republishPending()
	return nil
}

func (e *Engine) writeCheckpoint(ctx context.Context, seq uint64) error {
	return e.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE state_engine SET last_seq = ?, updated_at = ? WHERE id = 1", int64(seq), store.Ms(e.o.Now())) //nolint:gosec // sequences fit int64
		return err
	})
}

// step is one iteration of the loop: control requests, at most one message (or an idle wait), the commit when due,
// the TTL sweep when caught up.
func (e *Engine) step(ctx context.Context) {
	select {
	case <-e.actReload:
		if err := e.loadActions(ctx); err != nil {
			e.log.Warn("states: reload actions", "err", err)
			e.reloadActionsSoon()
		}
	default:
	}
	e.serveRequests(ctx)
	if e.reloadDue {
		if err := e.applyReload(ctx); err != nil {
			e.log.Warn("states: reload definitions", "err", err)
		}
	}
	e.runBackfills(ctx)
	if e.iter == nil && len(e.cover) > 0 && !e.blocked && !e.o.Now().Before(e.retryAt) {
		if err := e.startConsumer(ctx); err != nil {
			e.log.Warn("states: start consumer", "err", err)
			e.retryAt = e.o.Now().Add(retryEvery)
		}
	}
	wait := idleWait
	if e.pendingN > 0 {
		wait = min(wait, max(time.Millisecond, e.o.CommitEvery-e.o.Now().Sub(e.firstAt)))
	}
	if next := e.nextBoundary(); next != 0 && e.caughtUp {
		// Wake for the next decay tick (after the clock skew the consumer check needs, §5.7.3).
		if e.cons != nil {
			next += sweepSkew.Milliseconds()
		}
		wait = min(wait, max(time.Millisecond, time.Duration(next-e.tickClock())*time.Millisecond))
	}
	if e.iter != nil && !e.blocked {
		msg, err := e.iter.Next(jetstream.NextMaxWait(wait))
		switch {
		case err == nil:
			e.handle(msg)
			if e.o.afterMessage != nil {
				e.o.afterMessage()
			}
		case errors.Is(err, nats.ErrTimeout):
			e.idle(ctx)
		default:
			e.log.Warn("states: consumer stopped; restarting", "err", err)
			e.stopConsumer()
			e.retryAt = e.o.Now().Add(retryEvery)
		}
	} else {
		if len(e.cover) == 0 {
			e.caughtUp, e.numPending = true, 0
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-t.C:
		case r := <-e.reqs:
			e.waiting = append(e.waiting, r)
		case <-e.reload:
			e.reloadDue = true
		}
		t.Stop()
	}
	if ctx.Err() != nil {
		return // shutdown commits the window
	}
	// The sweep commits the pending window with its own effects (§5.2), so it goes first.
	if e.caughtUp && !e.blocked && e.o.Now().Sub(e.lastSweep) >= e.o.SweepEvery {
		e.lastSweep = e.o.Now()
		e.sweep(ctx)
	}
	// Decay ticks commit the pending window with their effects too (§5.7.3).
	e.ticks(ctx)
	if e.commitDue() {
		if err := e.commit(ctx, "commit:events", nil); err != nil {
			e.log.Warn("states: commit", "err", err)
		}
	}
	e.setStatus(true)
}

func (e *Engine) serveRequests(ctx context.Context) {
drain:
	for {
		select {
		case r := <-e.reqs:
			e.waiting = append(e.waiting, r)
		case <-e.reload:
			e.reloadDue = true
		default:
			break drain
		}
	}
	if len(e.waiting) == 0 {
		return
	}
	rest := e.waiting[:0:0]
	for _, r := range e.waiting {
		switch {
		case r.ctx.Err() != nil:
			r.done <- r.ctx.Err()
		case r.caughtUp && !e.caughtUp:
			rest = append(rest, r) // resets wait while the engine lags (§5.2)
		default:
			e.running = r
			err := r.fn(ctx)
			e.running = nil
			r.done <- err
		}
	}
	e.waiting = rest
}

func (e *Engine) commitDue() bool {
	if e.blocked {
		return e.o.Now().Sub(e.firstAt) >= retryEvery
	}
	if e.pendingN >= e.o.CommitMessages || len(e.dirty) > 0 && e.pendingN == 0 {
		return true
	}
	if (e.pendingN > 0 || len(e.dirty) > 0) && e.o.Now().Sub(e.firstAt) >= e.o.CommitEvery {
		return true
	}
	return e.pub.hasAcks()
}

// idle runs when no message arrived within the wait: with an unknown backlog it asks the consumer for num_pending.
func (e *Engine) idle(ctx context.Context) {
	if e.pendingNP && e.numPending == 0 {
		e.caughtUp = true
		return
	}
	info, err := e.cons.Info(ctx)
	if err != nil {
		return
	}
	e.numPending, e.pendingNP = info.NumPending, true
	e.caughtUp = info.NumPending == 0
}

func (e *Engine) startConsumer(ctx context.Context) error {
	s, err := e.js.Stream(ctx, streams.Events)
	if err != nil {
		return err
	}
	st := s.CachedInfo().State
	start := e.lastSeq + 1
	if start < st.FirstSeq {
		e.log.Info("states: checkpoint is behind the EVENTS stream's first sequence; continuing from it",
			"checkpoint", e.lastSeq, "first_seq", st.FirstSeq)
		start = st.FirstSeq
	}
	cons, err := e.js.OrderedConsumer(ctx, streams.Events, jetstream.OrderedConsumerConfig{
		FilterSubjects: slices.Clone(e.cover), DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: start,
		InactiveThreshold: time.Minute,
	})
	if err != nil {
		return err
	}
	it, err := cons.Messages(jetstream.PullMaxMessages(4 * DefaultCommitMessages))
	if err != nil {
		return err
	}
	e.cons, e.iter = cons, it
	e.pendingNP, e.caughtUp = false, false
	e.log.Info("states: consumer started", "start_seq", start, "filters", len(e.cover), "wide", e.wide)
	return nil
}

func (e *Engine) stopConsumer() {
	if e.iter != nil {
		e.iter.Stop()
	}
	e.iter, e.cons = nil, nil
}

// nowMs is engine time (§5.2, §5.7.3): max(wall clock, newest processed stream time) while caught up, the newest
// processed stream time while lagging.
func (e *Engine) nowMs() int64 {
	wall := store.Ms(e.o.Now())
	if !e.caughtUp && e.newestMs > 0 {
		return e.newestMs
	}
	return max(wall, e.newestMs)
}

func (e *Engine) maybeCrash(point string) {
	if e.o.crash != nil && e.o.crash(point) {
		panic(crashPanic{point})
	}
}

func (e *Engine) setStatus(running bool) {
	e.newestPub.Store(e.newestMs)
	e.winMemPub.Store(e.winMem)
	e.memPub.Store(e.stateMem)
	e.status.Store(&Status{Running: running, CaughtUp: e.caughtUp, Checkpoint: e.committed, Processed: e.lastSeq,
		EngineTime: store.FromMs(e.nowMs()), Lag: e.numPending, Cover: slices.Clone(e.cover), Wide: e.wide, Backfills: len(e.jobs)})
}

// sweep clears set states whose TTL has passed (§5.5), through the commit path. It runs only while caught up, and
// the commit includes the pending event window.
func (e *Engine) sweep(ctx context.Context) {
	if e.o.beforeSweep != nil {
		e.o.beforeSweep()
	}
	now := e.nowMs()
	if e.cons != nil {
		horizon, ok := e.sweepHorizon(ctx)
		if !ok {
			return // an event is on its way: it is processed first, the sweep follows
		}
		now = min(now, horizon)
	}
	n := 0
	for _, id := range e.sortedIDs() {
		v := e.vals[id]
		if v != nil && e.defs[id].st.Enabled && !e.backfilling(id) && v.active && v.expiresAt > 0 && v.expiresAt <= now { // disabled states keep their value; a backfill applies TTL itself
			e.expire(id, v)
			n++
		}
	}
	if e.checkHeld(now) {
		n++
	}
	if n == 0 {
		return
	}
	if err := e.commit(ctx, "commit:ttl", nil); err != nil {
		e.log.Warn("states: commit TTL sweep", "err", err)
	}
}

// sweepSkew is the clock difference between pulsed and the NATS server that a sweep tolerates.
const sweepSkew = time.Second

// sweepHorizon confirms with the consumer that nothing matching the cover is undelivered or delivered but not yet
// processed, and returns the engine time up to which states may expire. "Caught up" comes from the last delivered
// message and can be stale: an event stored since then, with a stream time just before a state's expiry, would be
// applied after the sweep had cleared the state (a clear and set flap that a replay does not have). An event stored
// after this check has a stream time after it (less the clock skew), so every expiry up to the horizon precedes it
// in stream order too.
func (e *Engine) sweepHorizon(ctx context.Context) (int64, bool) {
	t0 := store.Ms(e.o.Now())
	info, err := e.cons.Info(ctx)
	if err != nil {
		return 0, false
	}
	e.numPending, e.pendingNP = info.NumPending, true
	if info.NumPending > 0 {
		e.caughtUp = false
		return 0, false
	}
	if info.Delivered.Stream > e.lastSeq {
		return 0, false
	}
	return t0 - sweepSkew.Milliseconds(), true
}

// expire clears a state whose TTL passed, at its expiry time: the result is the same whether the sweeper or a later
// event (replay after a crash, processing a backlog) notices it, so replays stay identical to live processing.
func (e *Engine) expire(id string, v *val) {
	d := e.defs[id]
	if d == nil {
		return
	}
	e.transition(id, false, d.initial, v.expiresAt, CauseTTL, nil)
}

func (e *Engine) sortedIDs() []string {
	ids := make([]string, 0, len(e.defs))
	for id := range e.defs {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(e.defs[a].st.Name, e.defs[b].st.Name) })
	return ids
}
