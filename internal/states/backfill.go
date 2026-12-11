package states

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/synadia-io/orbit.go/jetstreamext"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
)

// Backfill (docs/design/states.md §5.4, §5.7.4, §5.10).
//
// A backfill re-derives a state's value from history and rebuilds its pending windows. The request is a row in
// state_backfills, written in the transaction that creates, enables or changes the state; the engine deletes it in
// the commit that installs the result, so a crash in between resumes the backfill at the next start.
//
// While a request is pending the live engine skips the state (no events, ticks, TTL sweeps or resets), and the
// request records skip_from, the last sequence whose effects the stored value holds. The result is built in a staging
// copy of the state (its value and windows) by one of two paths:
//
//   - On the engine's loop (no history range to read): with backfill "last", the newest message of each subject up to
//     the checkpoint C, in sequence order (GetLastMsgsFor, at most MaxLastSubjects subjects); with "none", the initial
//     value. The loop does nothing else meanwhile, and the result commits with checkpoint C.
//   - In a catch-up goroutine (window rebuilds, "replay", and events skipped before a restart): a temporary ordered
//     consumer on the state's filters reads from the start of the range while the live engine runs on. It applies
//     only sequences the live engine has already processed; when it has applied all of them, it asks the loop for the
//     hand-over: the loop commits its pending window (checkpoint H), the catch-up reads on to H (nothing past it), and
//     the staging copy is installed and committed with the request deleted, in one transaction. The live engine then
//     applies every sequence after H to the state. So each sequence reaches the state exactly once: by the staging
//     copy up to H, by the live engine after it.
//
// Per event of a catch-up: windows being rebuilt take every event of the range; kept windows already hold everything
// up to skip_from and take only later events; the rules (clear, set, value) run on every event when the value is
// re-derived from history ("last" or "replay"), otherwise (window rebuilds only, or "none") only after skip_from.

// Backfill limits (§5.4, §5.7.4).
const (
	// MaxLastSubjects is the most subjects a "last" backfill reads; beyond it the state starts from its initial value
	// and the backfill note says why.
	MaxLastSubjects = 1000
	// BackfillMaxMessages caps a catch-up: when more messages match from the start of the range, the start moves
	// forward until at most this many remain, so the newest events stay complete. The events the live engine skipped
	// since the request are read in any case (it would have read them itself).
	BackfillMaxMessages = 200_000
	// BackfillMaxTime caps one catch-up read; an overrun restarts it with the span halved, at most backfillRestarts
	// times, after which the backfill fails (the windows then hold only the events since the request).
	BackfillMaxTime  = 60 * time.Second
	backfillRestarts = 3
	// defaultReplay is the range of a "replay" backfill with backfill_seconds 0 and no window.
	defaultReplay = 24 * time.Hour
	// handOverRead bounds the read the loop does during a hand-over; past it the hand-over is retried later.
	handOverRead = 5 * time.Second
	// syncBudget bounds the time the loop spends on backfills without a history range per step.
	syncBudget = 100 * time.Millisecond
	// bisectStep is the resolution of moving a catch-up's start forward under the message cap.
	bisectStep = time.Second
)

var (
	errStale    = errors.New("states: backfill request changed")
	errNotYet   = errors.New("states: hand-over not complete")
	errOverTime = errors.New("states: catch-up exceeded its time cap")
)

// bfJob is a pending backfill request (a state_backfills row).
type bfJob struct {
	id          string
	gen         int64
	rederive    bool
	skipFrom    uint64
	skipFromMs  int64 // newest processed stream time when the engine took the request over (0: unknown)
	reason      string
	requestedAt int64
	retryAt     time.Time
	claimed     bool // skipFrom is set: the live engine skips the state after it
}

// backfilling reports whether the live engine skips the state: a backfill of the enabled state is pending.
func (e *Engine) backfilling(id string) bool {
	if e.jobs[id] == nil {
		return false
	}
	d := e.defs[id]
	return d != nil && d.st.Enabled
}

// backfillAll requests a backfill of every enabled state and resets all their windows to be rebuilt (the checkpoint
// was ahead of the stream: EVENTS was restored or recreated, §5.5). It runs before the definitions are loaded.
func (e *Engine) backfillAll(ctx context.Context, reason string) error {
	e.log.Warn("states: backfilling every enabled state", "reason", reason)
	now := store.Ms(e.o.Now())
	return e.db.Write(ctx, func(tx *sql.Tx) error {
		const enabled = "SELECT id FROM states WHERE enabled = 1"
		for _, q := range []string{
			"DELETE FROM state_window_buckets WHERE state_id IN (" + enabled + ")",
			"DELETE FROM state_window_keys WHERE state_id IN (" + enabled + ")",
			"UPDATE state_windows SET complete_from = -1, overflow = 0 WHERE state_id IN (" + enabled + ")",
			// The sequences of the old stream mean nothing now: skip_from is taken again from the new checkpoint.
			"UPDATE state_backfills SET skip_from = NULL, skip_from_ms = NULL",
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO state_backfills(state_id, gen, rederive, reason, requested_at)
			SELECT id, 1, 1, ?, ? FROM states WHERE enabled = 1
			ON CONFLICT(state_id) DO UPDATE SET gen = gen + 1, rederive = 1, reason = excluded.reason, requested_at = excluded.requested_at`,
			reason, now)
		return err
	})
}

// loadJobs reads the pending backfill requests (after the definitions). A request the engine sees for the first time
// gets skip_from = the committed checkpoint, written at once: the caller committed the pending window first, so the
// stored value holds every event up to it, and the live engine skips the state from now on. A running catch-up
// whose request changed or went away is cancelled; it starts again from the new request.
func (e *Engine) loadJobs(ctx context.Context) error {
	rows, err := e.db.R().QueryContext(ctx, "SELECT state_id, gen, rederive, skip_from, skip_from_ms, reason, requested_at FROM state_backfills")
	if err != nil {
		return err
	}
	defer rows.Close()
	jobs := map[string]*bfJob{}
	var claim []*bfJob
	for rows.Next() {
		j := &bfJob{}
		var rd int
		var sf, sfm sql.NullInt64
		if err := rows.Scan(&j.id, &j.gen, &rd, &sf, &sfm, &j.reason, &j.requestedAt); err != nil {
			return err
		}
		j.rederive = rd == 1
		d := e.defs[j.id]
		if d == nil {
			continue
		}
		old := e.jobs[j.id]
		if old != nil && old.gen == j.gen {
			j.retryAt = old.retryAt
		}
		switch {
		case sf.Valid:
			j.skipFrom, j.skipFromMs, j.claimed = uint64(sf.Int64), sfm.Int64, true //nolint:gosec // sequences are non-negative
		case old != nil && old.claimed:
			j.skipFrom, j.skipFromMs, j.claimed = old.skipFrom, old.skipFromMs, true // a renewed request keeps the original skip point
			claim = append(claim, j)
		case d.st.Enabled:
			j.skipFrom, j.skipFromMs, j.claimed = e.committed, e.newestMs, true
			claim = append(claim, j)
		}
		jobs[j.id] = j
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(claim) > 0 {
		if err := e.db.Write(ctx, func(tx *sql.Tx) error {
			for _, j := range claim {
				if _, err := tx.ExecContext(ctx, "UPDATE state_backfills SET skip_from = ?, skip_from_ms = ? WHERE state_id = ? AND skip_from IS NULL",
					int64(j.skipFrom), j.skipFromMs, j.id); err != nil { //nolint:gosec // sequences fit int64
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if c := e.bf; c != nil && !c.handedOver {
		if j := jobs[c.job.id]; j == nil || j.gen != c.job.gen || e.defs[c.job.id] != c.def || !c.def.st.Enabled {
			e.cancelCatchup()
		}
	}
	e.jobs = jobs
	return nil
}

// bfPlan is what a backfill does for its state.
type bfPlan struct {
	rebuild     map[string]bool // windows to rebuild (their complete_from is pending)
	rangeMs     int64           // how far back from engine time the catch-up reads; 0: no history range
	lastPhase   bool            // first apply the newest message of each subject before the range
	fromInitial bool            // the value starts from the initial value (re-derived)
	rulesFrom   uint64          // the rules run on events after this sequence
	sync        bool            // no consumer needed: runs on the loop
	cover       []string        // the state's filters without overlaps (one consumer cannot take overlapping filters)
}

func (e *Engine) plan(j *bfJob) bfPlan {
	d := e.defs[j.id]
	st := d.st
	p := bfPlan{rebuild: map[string]bool{}, fromInitial: j.rederive, lastPhase: j.rederive && st.Backfill == BackfillLast,
		rulesFrom: j.skipFrom}
	var longest int64
	for _, w := range e.wins[j.id] {
		longest = max(longest, w.def.durMs)
		if w.completeFrom < 0 {
			p.rebuild[w.def.name] = true
			p.rangeMs = max(p.rangeMs, w.def.durMs)
		}
	}
	if j.rederive && st.Backfill == BackfillReplay {
		r := int64(st.BackfillSeconds) * 1000
		if r == 0 {
			r = longest
		}
		if r == 0 {
			r = defaultReplay.Milliseconds()
		}
		p.rangeMs = max(p.rangeMs, r)
	}
	if j.rederive && st.Backfill != BackfillNone {
		p.rulesFrom = 0
	}
	// Without a range, the loop can do it alone when nothing was skipped, or when the newest message of each
	// subject up to the checkpoint is the whole answer (no window that would need the skipped events).
	p.sync = p.rangeMs == 0 && (j.skipFrom >= e.lastSeq || p.lastPhase && len(e.wins[j.id]) == 0)
	p.cover, _ = coverFilters(st.Filters)
	return p
}

// runBackfills starts the pending backfills: those without a history range on the loop (within syncBudget per step),
// the others as a catch-up, one at a time, oldest request first.
func (e *Engine) runBackfills(ctx context.Context) {
	e.reapCatchup()
	if len(e.jobs) == 0 || e.blocked || e.staging {
		return
	}
	now := e.o.Now()
	queue := make([]*bfJob, 0, len(e.jobs))
	for id, j := range e.jobs {
		if e.backfilling(id) && !now.Before(j.retryAt) && (e.bf == nil || e.bf.job.id != id) {
			queue = append(queue, j)
		}
	}
	slices.SortFunc(queue, func(a, b *bfJob) int {
		if c := cmp.Compare(a.requestedAt, b.requestedAt); c != 0 {
			return c
		}
		return strings.Compare(e.defs[a.id].st.Name, e.defs[b.id].st.Name)
	})
	start := time.Now()
	for _, j := range queue {
		p := e.plan(j)
		if !p.sync {
			if e.bf == nil {
				e.startCatchup(ctx, j, p)
			}
			continue
		}
		if err := e.backfillSync(ctx, j, p); err != nil {
			e.log.Warn("states: backfill", "state", e.defs[j.id].st.Name, "err", err)
			j.retryAt = e.o.Now().Add(retryEvery)
		}
		if time.Since(start) > syncBudget || e.blocked {
			return
		}
	}
}

// backfillSync runs a backfill without a history range on the loop (§5.4): it commits the pending window (checkpoint
// C), re-derives the value from the newest message of each subject up to C ("last") or from the initial value, and
// commits the result with the request deleted.
func (e *Engine) backfillSync(ctx context.Context, j *bfJob, p bfPlan) error {
	started := time.Now()
	if err := e.commit(ctx, "commit:events", nil); err != nil {
		return err
	}
	stg := e.stage(j.id, e.defs[j.id], e.vals[j.id], e.wins[j.id], e.ev)
	if p.fromInitial {
		stg.transition(j.id, false, e.defs[j.id].initial, e.nowMs(), CauseBackfill, nil)
	}
	var note string
	if p.lastPhase && e.lastSeq > 0 {
		n, err := stg.lastMessages(ctx, j.id, p.cover, jetstreamext.GetLastMsgsUpToSeq(e.lastSeq))
		if err != nil {
			return err
		}
		note = n
	}
	return e.install(ctx, j, stg, note, started, false)
}

// stage returns a staging copy of the engine holding one state: a copy of its value and of its windows (windows marked
// rebuilt start empty), evaluated by ev. It never commits; install moves its result into the engine.
func (e *Engine) stage(id string, d *stateDef, v *val, wins []*window, ev *expr.Evaluator) *Engine {
	s := &Engine{svc: e.svc, db: e.db, js: e.js, o: e.o, log: e.log, ev: ev, staging: true, caughtUp: true,
		defs: map[string]*stateDef{id: d}, vals: map[string]*val{}, wins: map[string][]*window{},
		dirty: map[string]bool{}, changed: map[string]bool{}, trie: &subjectTrie{}}
	cp := *v
	s.vals[id] = &cp
	byName := map[string]*winDef{}
	for _, wd := range d.winDefs {
		byName[wd.name] = wd
	}
	ws := make([]*window, 0, len(wins))
	for _, w := range wins {
		nw := w.clone(byName[w.def.name])
		nw.rebuilt = w.rebuilt
		ws = append(ws, nw)
	}
	if len(ws) > 0 {
		s.wins[id] = ws
	}
	for _, f := range d.st.Filters {
		s.trie.add(f, id)
	}
	return s
}

// apply evaluates one stored event for the staged state (seq, stream time ts): rules and the windows to feed as the
// backfill's plan says (see the package comment above).
func (s *Engine) apply(id string, seq uint64, ts int64, subject string, mkEnv func() *expr.Env, rules bool, feed func(*window) bool) {
	s.newestMs = max(s.newestMs, ts)
	s.lastSeq = seq
	if strings.HasPrefix(subject, ChangeEventPrefix) || len(s.trie.match(subject)) == 0 {
		return
	}
	s.applyEventWith(id, mkEnv(), feed, rules)
	metrics.StateBackfillMessages.Inc()
}

// noWindow feeds no window: the newest message of each subject is older than every rebuilt window's range, and kept
// windows already hold it.
func noWindow(*window) bool { return false }

// lastMessages applies the newest stored message of each subject matching cover (up to the given sequence or time),
// in sequence order, with the rules only: those messages are older than every window's range. Reads use the stored
// subject, sequence and time from the direct-get headers the server appended (query.StoredMeta). Beyond
// MaxLastSubjects subjects, or when the server cuts the answer short (max bytes), nothing is applied and the note says
// why (the state starts from its initial value).
func (s *Engine) lastMessages(ctx context.Context, id string, cover []string, upTo jetstreamext.GetLastForOpt) (string, error) {
	it, err := jetstreamext.GetLastMsgsFor(ctx, s.js, streams.Events, cover, upTo, jetstreamext.GetLastMsgsBatchSize(MaxLastSubjects))
	if err != nil {
		return "", err
	}
	type item struct {
		subject string
		seq     uint64
		t       time.Time
		h       nats.Header
		data    []byte
	}
	var items []item
	var remaining uint64
	for m, err := range it {
		if err != nil {
			switch {
			case errors.Is(err, jetstreamext.ErrNoMessages):
			case errors.Is(err, jetstreamext.ErrBatchUnsupported):
				// The server answers "413 Too Many Results" (more than 1 024 subjects) without the batch headers,
				// which the client reports this way; batch get itself is supported by every server pulsed runs with.
				metrics.StateBackfillPartial.Inc()
				return subjectCapNote, nil
			default:
				return "", err
			}
			break
		}
		subject, seq, t := query.StoredMeta(m)
		remaining = lastHeaderUint(m.Header, "Nats-Num-Pending")
		h := m.Header
		query.StripReadHeaders(h)
		items = append(items, item{subject, seq, t, h, m.Data})
	}
	if remaining > 0 {
		metrics.StateBackfillPartial.Inc()
		if uint64(len(items))+remaining > MaxLastSubjects {
			return subjectCapNote, nil
		}
		return "the newest messages did not fit in one read (server byte limit); the state starts from its initial value", nil
	}
	slices.SortFunc(items, func(a, b item) int { return cmp.Compare(a.seq, b.seq) })
	for _, m := range items {
		s.apply(id, m.seq, m.t.UnixMilli(), m.subject, func() *expr.Env { return newEnv(m.subject, m.h, m.data, m.t, m.seq) }, true, noWindow)
	}
	return "", nil
}

var subjectCapNote = fmt.Sprintf("more than %d subjects match the filters; the state starts from its initial value", MaxLastSubjects)

// lastHeaderUint parses the last value of a header (the one the server appended).
func lastHeaderUint(h nats.Header, key string) uint64 {
	vs := h[key]
	if len(vs) == 0 {
		return 0
	}
	n, _ := strconv.ParseUint(vs[len(vs)-1], 10, 64)
	return n
}

// install moves a staging copy's result into the engine and commits it with the request deleted (one transaction,
// with the pending event window and checkpoint). On failure the engine's copy is restored and the request stays.
//
// retick re-evaluates the value once, as a decay tick at engine time (§4.1: set, clear and the window expressions do
// not run), when windows were rebuilt but the value was not re-derived: the value then reads the rebuilt windows
// instead of waiting for the next event.
//
// When windows were rebuilt and the value was re-derived, the value was last evaluated at the newest replayed event's
// stream time. A rebuilt window there can still reach back before its complete_from (the start of the read, anchored
// to engine time when the catch-up started), so the value reads partial although the window at engine time does not.
// The decay tick the live engine would run for that boundary is already due: run it here, at the latest boundary
// passed (as ticks does), so the hand-over neither commits nor announces the stale flag (ADR-0051).
func (e *Engine) install(ctx context.Context, j *bfJob, stg *Engine, note string, started time.Time, retick bool) error {
	id := j.id
	d, old, oldWins := e.defs[id], e.vals[id], e.wins[id]
	nv := stg.vals[id]
	if t := max(e.nowMs(), stg.newestMs); retick {
		stg.pruneState(id, t)
		stg.tick(id, t)
	} else if slices.ContainsFunc(stg.wins[id], func(w *window) bool { return w.rebuilt }) {
		if at := stg.pruneState(id, t); at > 0 {
			stg.tick(id, at)
		}
	}
	// TTL: a set state whose expiry precedes the newest processed event is cleared at its expiry, as the sweeper
	// would have done (later events cannot renew it: their stream times are later). A later expiry is the sweeper's.
	if nv.active && nv.expiresAt > 0 && nv.expiresAt <= max(e.newestMs, stg.newestMs) {
		stg.expire(id, nv)
	}
	changed := old.active != nv.active || !bytes.Equal(old.value, nv.value)
	nv.revision, nv.publishedRev, nv.cause = old.revision, old.publishedRev, old.cause
	if changed {
		nv.revision++
		nv.cause = CauseBackfill
	}
	byName := map[string]*winDef{}
	for _, wd := range d.winDefs {
		byName[wd.name] = wd
	}
	ws := make([]*window, 0, len(stg.wins[id]))
	for _, w := range stg.wins[id] {
		w.def, w.queued = byName[w.def.name], 0 // the engine's compiled definitions
		ws = append(ws, w)
	}
	wasDirty, wasChanged := e.dirty[id], e.changed[id]
	acts := e.saveActions(id)
	e.dropWindows(id)
	e.putWindows(id, ws)
	e.vals[id] = nv
	e.markDirty(id)
	if changed {
		e.changed[id] = true
		e.onInstall(id, nv) // a backfill fires nothing; it ends a firing alert (ADR-0054)
	}
	at := store.Ms(e.o.Now())
	err := e.commit(ctx, "commit:backfill", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE state_values SET backfill_note = ?, backfill_at = ? WHERE state_id = ?", note, at, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM state_backfills WHERE state_id = ? AND gen = ?", id, j.gen)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			// The definition was saved again (a new generation) or deleted since the engine last reloaded: this
			// result belongs to the old request. Nothing of it commits; the reload brings the new request.
			return errStale
		}
		return nil
	})
	if err != nil {
		e.dropWindows(id)
		for _, w := range oldWins {
			w.queued = 0
		}
		e.putWindows(id, oldWins)
		e.vals[id] = old
		e.restoreActions(acts)
		if !wasDirty {
			delete(e.dirty, id)
		}
		if !wasChanged {
			delete(e.changed, id)
		}
		return err
	}
	delete(e.jobs, id)
	metrics.StateBackfillSeconds.Observe(time.Since(started).Seconds())
	e.log.Info("states: backfill done", "state", d.st.Name, "reason", j.reason, "changed", changed, "note", note,
		"took", time.Since(started))
	return nil
}

// putWindows installs a state's windows and schedules their expiries.
func (e *Engine) putWindows(id string, ws []*window) {
	if len(ws) == 0 {
		return
	}
	e.wins[id] = ws
	for _, w := range ws {
		e.winMem += w.memBytes()
		e.windowCount++
		e.schedule(id, w)
	}
}

// Catch-up (§5.7.4) ------------------------------------------------------------------------------------------------

// catchup is a backfill reading a history range with its own ordered consumer, in its own goroutine. The goroutine
// owns everything below except job, def and plan, which it only reads; during a hand-over the loop uses its consumer
// and staging copy while the goroutine waits for the loop's answer.
type catchup struct {
	e      *Engine
	job    *bfJob
	def    *stateDef
	plan   bfPlan
	base   *Engine // the state as the backfill starts (staging copy, own compiled programs); each attempt copies it
	nowMs  int64   // engine time at the start
	cancel context.CancelFunc
	done   chan struct{}
	start  time.Time
	// handedOver is set on the loop when the result is installed.
	handedOver bool

	// One attempt's read.
	stg      *Engine
	cons     jetstream.Consumer
	iter     jetstream.MessagesContext
	lastSeen uint64 // last delivered sequence (applied or not matching)
	// lastCons and lastConsName are the consumer sequence and the consumer of the newest message received: the consumer's
	// delivered count is compared with them to see that nothing is in flight, which holds when no message matches.
	lastCons     uint64
	lastConsName string
	held         jetstream.Msg // delivered past the live engine's position; applied at the hand-over if it is ≤ H
}

func (e *Engine) startCatchup(ctx context.Context, j *bfJob, p bfPlan) {
	d := e.defs[j.id]
	// A program belongs to the evaluator that compiled it, and an evaluator to one goroutine: the catch-up compiles
	// the definition again with its own (one more copy of one state's programs while it runs, within R-07's bound
	// per state).
	ev := expr.NewEvaluator()
	ev.Log = e.log
	sd := (&Engine{ev: ev, log: e.log}).compileCtx(ctx, d.st)
	if isCtxErr(sd.compileErr) {
		return // stopping: not a compile error of the definition; the request stays for the next start
	}
	wins := make([]*window, 0, len(e.wins[j.id]))
	for _, w := range e.wins[j.id] {
		if p.rebuild[w.def.name] {
			nw := newWindow(w.def, w.hash, CompleteFromPending)
			nw.rebuilt = true
			wins = append(wins, nw)
		} else {
			wins = append(wins, w)
		}
	}
	// Only the loop cancels a catch-up (cancelCatchup, stopCatchup): a cancel from Run's context could stop the
	// goroutine's consumer while the loop is in the middle of its hand-over.
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &catchup{e: e, job: j, def: d, plan: p, nowMs: e.nowMs(), cancel: cancel, done: make(chan struct{}), start: time.Now()}
	c.base = e.stage(j.id, sd, e.vals[j.id], wins, ev)
	e.bf = c
	e.backfillEvent("start", j.id)
	e.log.Info("states: catch-up started", "state", d.st.Name, "reason", j.reason, "range", time.Duration(p.rangeMs)*time.Millisecond,
		"rebuild", len(p.rebuild))
	go c.run(cctx) //nolint:gosec,contextcheck // stopped by cancelCatchup/stopCatchup
}

// cancelCatchup stops the running catch-up (its request changed or went away) and waits for it; nothing of it is
// committed. Called on the loop.
func (e *Engine) cancelCatchup() {
	c := e.bf
	if c == nil {
		return
	}
	e.bf = nil
	c.cancel()
	<-c.done
	if !c.handedOver {
		e.backfillEvent("cancel", c.job.id)
	}
}

func (e *Engine) backfillEvent(kind, id string) {
	if e.o.backfillEvent != nil {
		e.o.backfillEvent(kind, id)
	}
}

// stopCatchup is cancelCatchup at shutdown or a crash.
func (e *Engine) stopCatchup() { e.cancelCatchup() }

func (c *catchup) run(ctx context.Context) {
	defer close(c.done)
	defer c.stopConsumer(ctx)
	e := c.e
	maxTime := BackfillMaxTime
	if e.o.backfillMaxTime > 0 {
		maxTime = e.o.backfillMaxTime
	}
	startMs := c.nowMs - c.plan.rangeMs
	attempt := 0
	for ctx.Err() == nil {
		err := c.attempt(ctx, attempt, startMs, maxTime)
		switch {
		case err == nil, errors.Is(err, errStale), ctx.Err() != nil:
			return
		case errors.Is(err, errOverTime):
			if attempt == backfillRestarts {
				metrics.StateBackfillFailures.Inc()
				e.log.Warn("states: catch-up failed: over its time cap after restarts", "state", c.def.st.Name, "restarts", backfillRestarts)
				e.backfillEvent("fallback", c.job.id)
				c.fallback(ctx)
				return
			}
			attempt++
			e.backfillEvent("restart", c.job.id)
			now := max(e.o.Now().UnixMilli(), e.newestPub.Load())
			startMs += (now - startMs) / 2 // halve the span (§5.7.4)
			e.log.Info("states: catch-up over its time cap; restarting with half the span", "state", c.def.st.Name, "attempt", attempt)
		default:
			e.log.Warn("states: catch-up", "state", c.def.st.Name, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryEvery):
			}
		}
	}
}

// position is where an attempt starts reading (a sequence), the complete_from of its rebuilt windows, and the notes on
// what limited it.
type position struct {
	startMs      int64
	bySeq        uint64
	completeFrom int64
	notes        []string
}

// position finds the first sequence of the range starting at startMs, applies the message cap (moving the start
// forward), and reaches back to the events the live engine skipped when they are older than the range.
func (c *catchup) position(ctx context.Context, startMs int64) (position, error) {
	e := c.e
	p := position{startMs: startMs, completeFrom: startMs}
	if c.plan.rangeMs == 0 {
		// No history range: only the events the live engine skipped since the request, which it would have read
		// anyway (not capped).
		p.bySeq = c.job.skipFrom + 1
		return p, nil
	}
	limit := uint64(BackfillMaxMessages)
	if e.o.backfillMaxMsgs > 0 {
		limit = uint64(e.o.backfillMaxMsgs) //nolint:gosec // positive
	}
	np, first, err := c.pending(ctx, startMs, 0)
	if err != nil {
		return p, err
	}
	if np > limit {
		// Move the start forward until at most limit messages remain to the stream's end (an upper bound of the
		// span up to the hand-over), bisecting on the start time (§5.7.4).
		lo, hi := startMs, max(e.o.Now().UnixMilli(), e.newestPub.Load())
		hiFirst := uint64(0)
		for hi-lo > bisectStep.Milliseconds() {
			mid := lo + (hi-lo)/2
			n, f, err := c.pending(ctx, mid, 0)
			if err != nil {
				return p, err
			}
			if n > limit {
				lo = mid
			} else {
				hi, hiFirst = mid, f
			}
		}
		if hiFirst == 0 {
			if _, hiFirst, err = c.pending(ctx, hi, 0); err != nil {
				return p, err
			}
		}
		p.startMs, p.completeFrom, first = hi, hi, hiFirst
		metrics.StateBackfillPartial.Inc()
		p.notes = append(p.notes, fmt.Sprintf("more than %d messages in the range; the read starts at %s", limit,
			store.FromMs(hi).UTC().Format(time.RFC3339)))
	}
	if c.needsSkipped() && c.job.skipFrom+1 < first {
		// Events the live engine skipped since skip_from are older than the start (a long backlog, or the message cap
		// moved the start past them): read from the first of them, without the cap. The rules after skip_from and the
		// kept windows need every one of them, and the live engine would have read them anyway. Rebuilt windows keep
		// complete_from at the start above: the older events they also take only make them more complete.
		first = c.job.skipFrom + 1
	}
	p.bySeq = first
	s, err := e.js.Stream(ctx, streams.Events)
	if err != nil {
		return p, err
	}
	if st := s.CachedInfo().State; st.FirstSeq > 1 && st.FirstTime.UnixMilli() > p.completeFrom {
		// History before the stream's first message was discarded (max_bytes): the windows are complete from there.
		p.completeFrom = st.FirstTime.UnixMilli()
		metrics.StateBackfillPartial.Inc()
		p.notes = append(p.notes, "older events were discarded from EVENTS; the history starts at "+st.FirstTime.UTC().Format(time.RFC3339))
	}
	return p, nil
}

// needsSkipped reports whether the events the live engine skipped since skip_from must be read even when they are
// older than the range: the rules run only after skip_from, or kept windows need them.
func (c *catchup) needsSkipped() bool {
	if c.plan.rulesFrom > 0 {
		return true
	}
	for _, w := range c.base.wins[c.job.id] {
		if !w.rebuilt {
			return true
		}
	}
	return false
}

// pending creates a short-lived consumer on the state's filters from a stream time (or a sequence) and returns its
// num_pending (the messages from there to the end of the stream) and the sequence it starts at (its info reports
// one less as delivered). It is deleted at once, so a catch-up never holds more than one consumer on EVENTS.
func (c *catchup) pending(ctx context.Context, startMs int64, seq uint64) (np, first uint64, err error) {
	cfg := jetstream.ConsumerConfig{FilterSubjects: c.plan.cover, AckPolicy: jetstream.AckNonePolicy,
		InactiveThreshold: 30 * time.Second, MemoryStorage: true}
	if seq > 0 {
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, seq
	} else {
		t := store.FromMs(max(startMs, 0))
		cfg.DeliverPolicy, cfg.OptStartTime = jetstream.DeliverByStartTimePolicy, &t
	}
	cons, err := c.e.js.CreateConsumer(ctx, streams.Events, cfg)
	if err != nil {
		return 0, 0, err
	}
	info := cons.CachedInfo()
	if err := c.e.js.DeleteConsumer(context.WithoutCancel(ctx), streams.Events, info.Name); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		c.e.log.Warn("states: delete catch-up probe consumer", "err", err)
	}
	return info.NumPending, info.Delivered.Stream + 1, nil
}

// attempt runs one catch-up read from startMs and hands over. It returns nil once handed over.
func (c *catchup) attempt(ctx context.Context, n int, startMs int64, maxTime time.Duration) error {
	e := c.e
	deadline := time.Now().Add(maxTime)
	pos, err := c.position(ctx, startMs)
	if err != nil {
		return err
	}
	id := c.job.id
	c.stg = e.stage(id, c.base.defs[id], c.base.vals[id], c.base.wins[id], c.base.ev)
	for _, w := range c.stg.wins[id] {
		if w.rebuilt {
			w.completeFrom = pos.completeFrom
		}
	}
	if c.plan.fromInitial {
		c.stg.transition(id, false, c.def.initial, c.nowMs, CauseBackfill, nil)
	}
	if c.plan.lastPhase && pos.bySeq > 1 {
		note, err := c.stg.lastMessages(ctx, id, c.plan.cover, jetstreamext.GetLastMsgsUpToSeq(pos.bySeq-1))
		if err != nil {
			return err
		}
		if note != "" {
			pos.notes = append(pos.notes, note)
		}
	}
	if err := c.open(ctx, pos); err != nil {
		return err
	}
	defer c.stopConsumer(ctx)
	return c.read(ctx, deadline, strings.Join(pos.notes, "; "))
}

func (c *catchup) open(ctx context.Context, pos position) error {
	cfg := jetstream.OrderedConsumerConfig{FilterSubjects: c.plan.cover, InactiveThreshold: time.Minute,
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: max(pos.bySeq, 1)}
	cons, err := c.e.js.OrderedConsumer(ctx, streams.Events, cfg)
	if err != nil {
		return err
	}
	it, err := cons.Messages(jetstream.PullMaxMessages(4 * DefaultCommitMessages))
	if err != nil {
		return err
	}
	c.cons, c.iter, c.lastSeen, c.held = cons, it, 0, nil
	c.lastCons, c.lastConsName = 0, ""
	return nil
}

// stopConsumer stops the read and deletes its consumer (also when ctx is cancelled: the delete outlives it).
func (c *catchup) stopConsumer(ctx context.Context) {
	if c.iter != nil {
		c.iter.Stop()
	}
	if c.cons != nil {
		if info := c.cons.CachedInfo(); info != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := c.e.js.DeleteConsumer(ctx, streams.Events, info.Name); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
				c.e.log.Debug("states: delete catch-up consumer", "err", err)
			}
			cancel()
		}
	}
	c.cons, c.iter, c.held = nil, nil, nil
}

// processed is the live engine's last processed sequence: the catch-up applies nothing past it before the hand-over.
func (c *catchup) processed() uint64 { return c.e.Status().Processed }

// read applies the range up to the live engine's position, then asks the loop for the hand-over.
func (c *catchup) read(ctx context.Context, deadline time.Time, note string) error {
	e := c.e
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errOverTime
		}
		ready := c.held != nil
		if !ready {
			msg, err := c.iter.Next(jetstream.NextMaxWait(min(100*time.Millisecond, max(time.Millisecond, time.Until(deadline)))))
			switch {
			case err == nil:
				md, merr := msg.Metadata()
				if merr != nil {
					return merr
				}
				c.received(md)
				if seq := md.Sequence.Stream; seq <= c.lastSeen {
					continue
				} else if seq > c.processed() {
					c.held = msg // the live engine has not processed it yet
					ready = true
				} else {
					c.applyMsg(msg, md, false)
					continue
				}
			case errors.Is(err, nats.ErrTimeout):
				done, ierr := c.drained(ctx)
				if ierr != nil {
					return ierr
				}
				ready = done
			default:
				return err
			}
		}
		if !ready {
			continue
		}
		if e.o.beforeHandOver != nil {
			e.o.beforeHandOver()
		}
		err := e.do(ctx, false, func(lctx context.Context) error { return e.handOver(lctx, c, note) })
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errNotYet):
			select { // the live engine could not commit, or the read to H took too long: read on, then retry
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		default:
			return err
		}
	}
}

// received records the consumer position of a message taken from the iterator.
func (c *catchup) received(md *jetstream.MsgMetadata) {
	c.lastCons, c.lastConsName = md.Sequence.Consumer, md.Consumer
}

// drained reports whether every message on the filters stored so far has been delivered and seen. It compares consumer
// sequences: the stream sequence of the last delivery is no help when no message matches the filters (nothing is
// delivered, so nothing is ever seen). A recreated ordered consumer (another name) has its own count, which the old
// one's says nothing about: it is drained when it has delivered nothing, and else once it is read on.
func (c *catchup) drained(ctx context.Context) (bool, error) {
	info, err := c.cons.Info(ctx)
	if err != nil {
		return false, err
	}
	if info.NumPending != 0 {
		return false, nil
	}
	if c.lastCons == 0 {
		return info.Delivered.Consumer == 0, nil
	}
	if info.Name != c.lastConsName {
		return info.Delivered.Consumer == 0, nil // recreated: nothing it delivered is in flight, and it has no count of ours
	}
	return info.Delivered.Consumer <= c.lastCons, nil
}

// applyMsg applies one message to the staging copy. onLoop is true when the engine's loop calls it (the hand-over's read-on):
// the test hold (EngineOptions.backfillHold) only ever blocks the catch-up goroutine, never the loop.
func (c *catchup) applyMsg(msg jetstream.Msg, md *jetstream.MsgMetadata, onLoop bool) {
	seq := md.Sequence.Stream
	c.lastSeen = seq
	skip := c.job.skipFrom
	c.stg.apply(c.job.id, seq, md.Timestamp.UnixMilli(), msg.Subject(), func() *expr.Env { return buildEnv(msg, md) },
		seq > c.plan.rulesFrom, func(w *window) bool { return w.rebuilt || seq > skip })
	if c.e.o.backfillMsg != nil {
		c.e.o.backfillMsg()
	}
	if h := c.e.o.backfillHold; h != nil && !onLoop {
		<-h
	}
}

// handOver runs on the engine's loop while the catch-up goroutine waits (§5.7.4 step 3): commit the pending window
// (checkpoint H), read the catch-up consumer on to H, install the staging copy and commit it with the request
// deleted. Every sequence up to H is then in the staged state exactly once and the live engine applies those after
// H. errNotYet asks the goroutine to read on and come back.
func (e *Engine) handOver(ctx context.Context, c *catchup, note string) error {
	if e.bf != c || e.defs[c.job.id] != c.def || e.jobs[c.job.id] == nil || e.jobs[c.job.id].gen != c.job.gen {
		return errStale
	}
	if err := e.commit(ctx, "commit:events", nil); err != nil {
		return errNotYet
	}
	h := e.lastSeq
	stop := time.Now().Add(handOverRead)
	for {
		if c.held != nil {
			md, err := c.held.Metadata()
			if err != nil {
				return err
			}
			if md.Sequence.Stream > h {
				break // the live engine applies it after H
			}
			msg := c.held
			c.held = nil
			c.applyMsg(msg, md, true)
		}
		if c.lastSeen >= h {
			break
		}
		if time.Now().After(stop) {
			return errNotYet // what was applied is ≤ H, so it stays valid for a later hand-over
		}
		msg, err := c.iter.Next(jetstream.NextMaxWait(50 * time.Millisecond))
		if err == nil {
			md, merr := msg.Metadata()
			if merr != nil {
				return merr
			}
			c.received(md)
			if md.Sequence.Stream > c.lastSeen {
				c.held = msg
			}
			continue
		}
		if !errors.Is(err, nats.ErrTimeout) {
			return err
		}
		if done, err := c.drained(ctx); err != nil {
			return err
		} else if done {
			break
		}
	}
	c.held = nil
	e.maybeCrash("backfill:handover")
	if err := e.install(ctx, c.job, c.stg, note, c.start, !c.job.rederive && len(c.plan.rebuild) > 0); err != nil {
		return err
	}
	e.backfillEvent("handover", c.job.id)
	c.handedOver = true // e.bf is cleared once the goroutine has stopped its consumer (reapCatchup)
	return nil
}

// reapCatchup clears e.bf once the catch-up goroutine has ended, so the next catch-up's consumer never overlaps it.
func (e *Engine) reapCatchup() {
	if c := e.bf; c != nil {
		select {
		case <-c.done:
			e.bf = nil
		default:
		}
	}
}

// fallback runs after the time cap failed backfillRestarts times (§5.7.4 Failure): the state is caught up only with the
// events the live engine skipped since the request (from skip_from), so nothing is lost; rebuilt windows hold those
// events only and are partial from where they start; the value is the initial one when it was to be re-derived. The
// note and pulse_state_backfill_failures_total report the failure; saving the definition again retries.
func (c *catchup) fallback(ctx context.Context) {
	e := c.e
	c.plan.rangeMs, c.plan.rulesFrom = 0, c.job.skipFrom
	from := c.job.skipFromMs + 1
	if c.job.skipFromMs <= 0 {
		from = c.nowMs
	}
	note := fmt.Sprintf("the catch-up did not finish within %s after %d restarts; windows hold events from %s only",
		BackfillMaxTime, backfillRestarts, store.FromMs(from).UTC().Format(time.RFC3339))
	for ctx.Err() == nil {
		err := c.fallbackOnce(ctx, from, note)
		if err == nil || errors.Is(err, errStale) || ctx.Err() != nil {
			return
		}
		e.log.Warn("states: catch-up fallback", "state", c.def.st.Name, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryEvery):
		}
	}
}

func (c *catchup) fallbackOnce(ctx context.Context, from int64, note string) error {
	id := c.job.id
	c.stg = c.e.stage(id, c.base.defs[id], c.base.vals[id], c.base.wins[id], c.base.ev)
	for _, w := range c.stg.wins[id] {
		if w.rebuilt {
			w.completeFrom = from
		}
	}
	if c.plan.fromInitial {
		c.stg.transition(id, false, c.def.initial, c.nowMs, CauseBackfill, nil)
	}
	if c.plan.lastPhase && c.job.skipFrom > 0 {
		n, err := c.stg.lastMessages(ctx, id, c.plan.cover, jetstreamext.GetLastMsgsUpToSeq(c.job.skipFrom))
		if err != nil {
			return err
		}
		if n != "" {
			note += "; " + n
		}
	}
	if err := c.open(ctx, position{bySeq: c.job.skipFrom + 1}); err != nil {
		return err
	}
	defer c.stopConsumer(ctx)
	return c.read(ctx, time.Now().Add(24*time.Hour), note)
}
