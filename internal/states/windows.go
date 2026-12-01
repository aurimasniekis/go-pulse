package states

import (
	"cmp"
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
)

// Windowed aggregates (docs/design/states.md §5.7). Every window of a loaded state lives in memory as at most 60
// buckets of {count, sum, min, max} and at most 256 distinct keys; the engine is their only writer. Changes are
// tracked per window and written as absolute rows in the engine's commit, with the values and the checkpoint (§5.2).

// Memory estimate (§5.5): a bucket is 40 bytes (index, count, sum, min, max); a key costs its slot (string header and
// time) plus its bytes, rounded up to the allocator's size class; a window adds its fixed structures.
const (
	bucketBytes    = 40
	keySlotBytes   = 24
	windowOverhead = 512
)

func keyBytes(k string) int64 {
	n := int64(len(k))
	switch {
	case n == 0:
	case n <= 8:
		n = 8
	default:
		n = (n + 15) &^ 15
	}
	return keySlotBytes + n
}

func (w *window) findKey(k string) (int, bool) {
	return slices.BinarySearchFunc(w.keys, k, func(a keySeen, k string) int { return strings.Compare(a.key, k) })
}

// winDef is a window definition with its compiled expressions.
type winDef struct {
	name    string
	durMs   int64
	widthMs int64
	where   *expr.Program // nil: every event
	value   *expr.Program // nil: sum counts events, no min/max/avg
	key     *expr.Program // nil: no distinct
}

// keySeen is a distinct key with its last-seen stream time. A sorted slice holds 256 of them in less memory than a map.
type keySeen struct {
	key  string
	seen int64
}

type bucket struct {
	idx           int64
	count         int64
	sum, min, max float64 // min and max are meaningful only with a value expression
}

// window is one window's content and its changes since the last commit.
type window struct {
	def          *winDef
	hash         string // def_hash of the stored row this content belongs to; "" = no row (never written)
	completeFrom int64
	overflow     int64
	buckets      []bucket  // ordered by idx
	keys         []keySeen // ordered by key
	// floor is the lowest bucket index the window still keeps: buckets and keys below it have left the window.
	// An event whose bucket is below it is ignored for this window (§5.7.2).
	floor int64
	// queued is the expiry boundary this window has in the engine's heap (0: none).
	queued int64

	// Uncommitted changes.
	dirtyB   map[int64]bool
	dirtyK   map[string]bool
	goneK    map[string]bool
	pruned   bool
	dirtyOvf bool
	// rebuilt marks a window a backfill rebuilt (§5.7.4): the commit replaces its stored buckets and keys with the
	// content in memory and stores its complete_from and overflow.
	rebuilt bool
}

// clone copies the window's content and status for a backfill's staging copy; the copy has no uncommitted changes
// and is not scheduled.
func (w *window) clone(d *winDef) *window {
	return &window{def: d, hash: w.hash, completeFrom: w.completeFrom, overflow: w.overflow, floor: w.floor,
		buckets: slices.Clone(w.buckets), keys: slices.Clone(w.keys)}
}

func newWindow(d *winDef, hash string, completeFrom int64) *window {
	return &window{def: d, hash: hash, completeFrom: completeFrom, floor: math.MinInt64}
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// lowest is the index of the oldest bucket inside the window at time t: the window holds the buckets
// floor(t/w) − 59 … floor(t/w) (§5.7.1).
func (w *window) lowest(t int64) int64 { return floorDiv(t, w.def.widthMs) - (WindowBuckets - 1) }

// leaves is the boundary at which bucket idx leaves the window.
func (w *window) leaves(idx int64) int64 { return (idx + WindowBuckets) * w.def.widthMs }

// partialAt reports whether the window at lowest bucket lo reaches back before its complete history (§5.7.4).
func (w *window) partialAt(lo int64) bool {
	return w.completeFrom < 0 || w.completeFrom > lo*w.def.widthMs
}

// partialEnds is the boundary from which the window no longer reaches back before complete_from.
func (w *window) partialEnds() int64 {
	first := floorDiv(w.completeFrom+w.def.widthMs-1, w.def.widthMs) // the first bucket that starts at or after it
	return (first + WindowBuckets - 1) * w.def.widthMs
}

func (w *window) dirty() bool {
	return len(w.dirtyB) > 0 || len(w.dirtyK) > 0 || len(w.goneK) > 0 || w.pruned || w.dirtyOvf || w.rebuilt
}

func (w *window) clean() {
	w.dirtyB, w.dirtyK, w.goneK, w.pruned, w.dirtyOvf, w.rebuilt = nil, nil, nil, false, false, false
}

func (w *window) memBytes() int64 {
	n := int64(windowOverhead) + int64(cap(w.buckets))*bucketBytes + int64(cap(w.keys)-len(w.keys))*keySlotBytes
	for _, k := range w.keys {
		n += keyBytes(k.key)
	}
	return n
}

// prune drops what has left the window at time t: the buckets below lowest(t) and the keys last seen before that
// bucket. It returns the latest boundary at which something left or partial turned false (0: none), and the
// memory released.
func (w *window) prune(t int64) (left, freed int64) {
	lo := w.lowest(t)
	if lo <= w.floor {
		return 0, 0
	}
	if w.floor != math.MinInt64 && w.completeFrom > 0 && w.partialAt(w.floor) && !w.partialAt(lo) {
		left = w.partialEnds()
	}
	w.floor = lo
	n := 0
	for n < len(w.buckets) && w.buckets[n].idx < lo {
		left = max(left, w.leaves(w.buckets[n].idx))
		delete(w.dirtyB, w.buckets[n].idx)
		n++
	}
	if n > 0 {
		w.buckets = slices.Delete(w.buckets, 0, n)
		w.pruned = true // the stored rows below floor go in the commit
	}
	edge := lo * w.def.widthMs
	w.keys = slices.DeleteFunc(w.keys, func(k keySeen) bool {
		if k.seen >= edge {
			return false
		}
		left = max(left, w.leaves(floorDiv(k.seen, w.def.widthMs)))
		delete(w.dirtyK, k.key)
		w.markGone(k.key)
		freed += keyBytes(k.key) - keySlotBytes // the slot stays allocated
		return true
	})
	return left, freed
}

func (w *window) markGone(k string) {
	if w.goneK == nil {
		w.goneK = map[string]bool{}
	}
	w.goneK[k] = true
}

// nextExpiry is the next boundary at which the window changes without events: its oldest non-empty bucket or
// distinct key leaves, or partial turns false. 0: never.
func (w *window) nextExpiry() int64 {
	var next int64
	if len(w.buckets) > 0 {
		next = w.leaves(w.buckets[0].idx)
	}
	for _, k := range w.keys {
		if b := w.leaves(floorDiv(k.seen, w.def.widthMs)); next == 0 || b < next {
			next = b
		}
	}
	if w.floor != math.MinInt64 && w.completeFrom > 0 && w.partialAt(w.floor) {
		if b := w.partialEnds(); next == 0 || b < next {
			next = b
		}
	}
	return next
}

// view is the window as expressions see it at time t.
func (w *window) view(t int64) expr.Window {
	out := expr.Window{Duration: time.Duration(w.def.durMs) * time.Millisecond}
	lo := w.lowest(t)
	out.Partial = w.partialAt(lo)
	var mn, mx float64
	seen := false
	for _, b := range w.buckets {
		if b.idx < lo {
			continue
		}
		out.Count += b.count
		out.Sum += b.sum
		if !seen || b.min < mn {
			mn = b.min
		}
		if !seen || b.max > mx {
			mx = b.max
		}
		seen = true
	}
	if w.def.value != nil && out.Count > 0 {
		out.Min, out.Max, out.Avg = mn, mx, out.Sum/float64(out.Count)
	}
	if w.def.key != nil {
		edge := lo * w.def.widthMs
		for _, k := range w.keys {
			if k.seen >= edge {
				out.Distinct++
			}
		}
	}
	return out
}

// sample is what one event adds to a window.
type sample struct {
	idx    int64
	value  float64
	key    string
	hasKey bool
}

// checkAdd reports ErrNonFinite when add would refuse s, without changing anything.
func (w *window) checkAdd(s sample) error {
	sum := s.value
	if i, found := slices.BinarySearchFunc(w.buckets, s.idx, func(b bucket, idx int64) int { return cmp.Compare(b.idx, idx) }); found {
		sum += w.buckets[i].sum
	}
	if !finite(sum) {
		return ErrNonFinite
	}
	return nil
}

// add merges s into its bucket and key. It returns ErrNonFinite, changing nothing, when the bucket's sum would no
// longer be finite. grown is the memory added.
func (w *window) add(s sample, ts int64) (grown int64, err error) {
	i, found := slices.BinarySearchFunc(w.buckets, s.idx, func(b bucket, idx int64) int {
		switch {
		case b.idx < idx:
			return -1
		case b.idx > idx:
			return 1
		}
		return 0
	})
	if found {
		b := &w.buckets[i]
		sum := b.sum + s.value
		if !finite(sum) {
			return 0, ErrNonFinite
		}
		b.count++
		b.sum = sum
		b.min, b.max = min(b.min, s.value), max(b.max, s.value)
	} else {
		if !finite(s.value) {
			return 0, ErrNonFinite
		}
		c := cap(w.buckets)
		w.buckets = slices.Insert(w.buckets, i, bucket{idx: s.idx, count: 1, sum: s.value, min: s.value, max: s.value})
		grown += int64(cap(w.buckets)-c) * bucketBytes
	}
	if w.dirtyB == nil {
		w.dirtyB = map[int64]bool{}
	}
	w.dirtyB[s.idx] = true
	if s.hasKey {
		grown += w.touch(s.key, ts)
	}
	return grown, nil
}

// touch records a distinct key's last-seen time. A new key beyond MaxWindowKeys evicts the key with the oldest
// last-seen time (the smallest key among equals) and counts it in overflow (§5.7.1).
func (w *window) touch(k string, ts int64) (grown int64) {
	if w.dirtyK == nil {
		w.dirtyK = map[string]bool{}
	}
	i, found := w.findKey(k)
	if found {
		if ts > w.keys[i].seen {
			w.keys[i].seen = ts
			w.dirtyK[k] = true
		}
		return 0
	}
	if len(w.keys) >= MaxWindowKeys {
		v := 0
		for j, kk := range w.keys[1:] {
			if kk.seen < w.keys[v].seen { // ties: the smallest key, the first in order
				v = j + 1
			}
		}
		victim := w.keys[v].key
		w.keys = slices.Delete(w.keys, v, v+1)
		delete(w.dirtyK, victim)
		w.markGone(victim)
		w.overflow++
		w.dirtyOvf = true
		grown -= keyBytes(victim) - keySlotBytes
		i, _ = w.findKey(k)
	}
	c := cap(w.keys)
	w.keys = slices.Insert(w.keys, i, keySeen{key: k, seen: ts})
	w.dirtyK[k] = true
	delete(w.goneK, k)
	return grown + int64(cap(w.keys)-c)*keySlotBytes + keyBytes(k) - keySlotBytes
}

// Engine side -----------------------------------------------------------------------------------------------------

// expiry is a heap entry: the boundary at which a window changes without events (§5.7.3). Entries are invalidated
// lazily: one whose at differs from its window's queued boundary is stale and skipped.
type expiry struct {
	at     int64
	id     string
	window string
}

type expiryHeap []expiry

func (h expiryHeap) Len() int { return len(h) }
func (h expiryHeap) Less(i, j int) bool {
	if h[i].at != h[j].at {
		return h[i].at < h[j].at
	}
	if h[i].id != h[j].id {
		return h[i].id < h[j].id
	}
	return h[i].window < h[j].window
}
func (h expiryHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *expiryHeap) Push(x any)   { *h = append(*h, x.(expiry)) } //nolint:forcetypeassert // only expiry is pushed
func (h *expiryHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// schedule puts the window's next expiry boundary into the heap when it changed.
func (e *Engine) schedule(id string, w *window) {
	next := w.nextExpiry()
	if next == w.queued {
		return
	}
	w.queued = next
	if next != 0 {
		heap.Push(&e.expiries, expiry{at: next, id: id, window: w.def.name})
	}
	// Drop stale entries once they dominate, so the heap stays proportional to the number of windows.
	if len(e.expiries) > 64 && len(e.expiries) > 4*e.windowCount {
		live := e.expiries[:0]
		for _, x := range e.expiries {
			if ww := e.findWindow(x.id, x.window); ww != nil && ww.queued == x.at {
				live = append(live, x)
			}
		}
		e.expiries = live
		heap.Init(&e.expiries)
	}
}

func (e *Engine) findWindow(id, name string) *window {
	for _, w := range e.wins[id] {
		if w.def.name == name {
			return w
		}
	}
	return nil
}

// nextBoundary is the earliest scheduled boundary (0: none). Stale entries on top are dropped.
func (e *Engine) nextBoundary() int64 {
	for len(e.expiries) > 0 {
		x := e.expiries[0]
		if w := e.findWindow(x.id, x.window); w != nil && w.queued == x.at {
			return x.at
		}
		heap.Pop(&e.expiries)
	}
	return 0
}

// pruneState drops what left the state's windows at time t and reschedules them. It returns the latest boundary at
// which something left (0: nothing).
func (e *Engine) pruneState(id string, t int64) int64 {
	var left int64
	for _, w := range e.wins[id] {
		l, freed := w.prune(t)
		left = max(left, l)
		e.winMem -= freed
		e.schedule(id, w)
	}
	return left
}

// windowViews returns the state's windows at time t, by name.
func (e *Engine) windowViews(id string, t int64) map[string]expr.Window {
	ws := e.wins[id]
	out := make(map[string]expr.Window, len(ws))
	for _, w := range ws {
		out[w.def.name] = w.view(t)
	}
	return out
}

// addToWindows is step 0 of §4.1. It first evaluates every window's where, value and key expression and checks that
// no bucket sum would stop being finite; an error in any of them is one evaluation error of the state (counted once,
// the message scrubbed) and the event is skipped for the state: it is added to no window and no rule runs. Otherwise
// every window whose where holds adds the event to the bucket of its stream time, with its value and key. It reports
// whether the event may go on to the rules.
func (e *Engine) addToWindows(id string, v *val, env *expr.Env, ts int64, feed func(*window) bool) bool {
	type pending struct {
		w *window
		s sample
	}
	var adds []pending
	for _, w := range e.wins[id] {
		if feed != nil && !feed(w) {
			continue // a backfill adds the event to this window elsewhere (§5.7.4)
		}
		idx := floorDiv(ts, w.def.widthMs)
		if idx < w.floor {
			continue // older than the window (§5.7.2)
		}
		s := sample{idx: idx, value: 1}
		if w.def.where != nil {
			ok, err := e.ev.Where(w.def.where, &env.Event)
			if err != nil {
				e.evalError(v, fmt.Errorf("window %s: %w", w.def.name, err), ts, env)
				return false
			}
			if !ok {
				continue
			}
		}
		if w.def.value != nil {
			f, err := e.ev.Number(w.def.value, &env.Event)
			if err != nil {
				e.evalError(v, fmt.Errorf("window %s: %w", w.def.name, err), ts, env)
				return false
			}
			s.value = f
		}
		if w.def.key != nil {
			k, err := e.ev.Key(w.def.key, &env.Event)
			if err != nil {
				e.evalError(v, fmt.Errorf("window %s: %w", w.def.name, err), ts, env)
				return false
			}
			s.key, s.hasKey = k, true
		}
		if err := w.checkAdd(s); err != nil {
			e.evalError(v, fmt.Errorf("window %s: %w", w.def.name, err), ts, env)
			return false
		}
		adds = append(adds, pending{w, s})
	}
	for _, p := range adds {
		grown, err := p.w.add(p.s, ts)
		if err != nil { // cannot happen after checkAdd; kept so a bucket is never made non-finite
			e.evalError(v, fmt.Errorf("window %s: %w", p.w.def.name, err), ts, env)
			continue
		}
		e.winMem += grown
		e.schedule(id, p.w)
	}
	return true
}

// tickClock is the time the decay ticks are scheduled against. With a consumer it is the wall clock, the base of the
// consumer check's horizon (§5.9): a newest stream time ahead of the wall clock must not make a boundary look due
// that the horizon would not release, or the loop would ask the consumer again and again.
func (e *Engine) tickClock() int64 {
	if e.cons != nil {
		return e.o.Now().UnixMilli()
	}
	return e.nowMs()
}

// tickDue reports whether a boundary may be due at tick time now (before asking the consumer).
func (e *Engine) tickDue(now int64) bool {
	next := e.nextBoundary()
	if next == 0 {
		return false
	}
	if e.cons != nil {
		now -= sweepSkew.Milliseconds()
	}
	return next <= now
}

// ticks runs the decay ticks that are due (§5.7.3). Like the TTL sweep (§5.5) it runs only while caught up and only
// for boundaries the consumer confirmed no undelivered event can precede, and its commit includes the pending event
// window, so a tick never lands on top of uncommitted event effects. Every due window drops what left it; each set
// state whose windows lost something evaluates value with trigger 'tick' at the latest boundary passed; all of it
// commits together.
func (e *Engine) ticks(ctx context.Context) {
	if !e.caughtUp || e.blocked {
		return
	}
	if !e.tickDue(e.tickClock()) {
		return
	}
	now := e.nowMs()
	if e.cons != nil {
		horizon, ok := e.sweepHorizon(ctx)
		if !ok {
			return
		}
		now = min(now, horizon)
	}
	due := map[string]bool{}
	for len(e.expiries) > 0 && e.expiries[0].at <= now {
		x := heap.Pop(&e.expiries).(expiry) //nolint:forcetypeassert // only expiry is pushed
		w := e.findWindow(x.id, x.window)
		if w == nil || w.queued != x.at {
			continue
		}
		w.queued = 0
		if d := e.defs[x.id]; d == nil || !d.st.Enabled || e.backfilling(x.id) {
			continue // disabled states are frozen (enabling reloads and reschedules them); a backfill installs new windows
		}
		due[x.id] = true
	}
	if len(due) == 0 {
		return
	}
	ids := make([]string, 0, len(due))
	for id := range due {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(e.defs[a].st.Name, e.defs[b].st.Name) })
	for _, id := range ids {
		e.markDirty(id) // the pruned windows commit with the state
		if at := e.pruneState(id, now); at > 0 {
			e.tick(id, at)
		}
	}
	e.tickCount.Add(1)
	metrics.StateTicks.Inc()
	if err := e.commit(ctx, "commit:tick", nil); err != nil {
		e.log.Warn("states: commit tick", "err", err)
	}
}

// tick evaluates a set state's value at time t with trigger 'tick' (§4.1): set, clear and the window expressions do
// not run; an error keeps the value and is counted; a cleared state stays at initial.
func (e *Engine) tick(id string, t int64) {
	d, v := e.defs[id], e.vals[id]
	if d == nil || v == nil {
		return
	}
	if v.active && v.expiresAt > 0 && v.expiresAt <= t {
		e.expire(id, v) // as the sweeper would have, first
	}
	if !v.active || d.compileErr != nil || d.value == nil {
		return
	}
	env := &expr.Env{Event: expr.Event{Time: time.UnixMilli(t).UTC(), Trigger: expr.TriggerTick, State: v.stateValue()},
		Window: e.windowViews(id, t)}
	value, err := e.ev.Value(d.value, env)
	if err != nil {
		e.evalError(v, err, t, env)
		return
	}
	e.transition(id, true, value, t, CauseTick, nil)
}

// loadWindows (re)loads a state's windows from the database: status rows, buckets and keys. The engine calls it at
// start and for states whose definition changed, after committing its pending window (so memory and the database
// agree for the windows that were kept).
func (e *Engine) loadWindows(ctx context.Context, d *stateDef) error {
	id := d.st.ID
	e.dropWindows(id)
	if len(d.winDefs) == 0 {
		return nil
	}
	rows, err := e.svc.Windows(ctx, id)
	if err != nil {
		return err
	}
	byName := map[string]WindowStatus{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	ws := make([]*window, 0, len(d.winDefs))
	for _, wd := range d.winDefs {
		r, ok := byName[wd.name]
		if !ok {
			e.log.Warn("states: window has no status row; its buckets are not stored", "state", d.st.Name, "window", wd.name)
			ws = append(ws, newWindow(wd, "", CompleteFromPending))
			continue
		}
		w := newWindow(wd, r.DefHash, r.CompleteFrom)
		w.overflow = r.Overflow
		bs, err := e.svc.Buckets(ctx, id, wd.name)
		if err != nil {
			return err
		}
		for _, b := range bs {
			nb := bucket{idx: b.Bucket, count: b.Count, sum: b.Sum}
			if b.Min != nil {
				nb.min = *b.Min
			}
			if b.Max != nil {
				nb.max = *b.Max
			}
			w.buckets = append(w.buckets, nb)
		}
		keys, err := e.svc.windowKeys(ctx, id, wd.name)
		if err != nil {
			return err
		}
		for k, seen := range keys {
			w.keys = append(w.keys, keySeen{key: k, seen: seen})
		}
		slices.SortFunc(w.keys, func(a, b keySeen) int { return strings.Compare(a.key, b.key) })
		ws = append(ws, w)
	}
	e.wins[id] = ws
	for _, w := range ws {
		e.winMem += w.memBytes()
		e.windowCount++
		e.schedule(id, w)
	}
	return nil
}

func (e *Engine) dropWindows(id string) {
	for _, w := range e.wins[id] {
		e.winMem -= w.memBytes()
		e.windowCount--
		w.queued = 0
	}
	delete(e.wins, id)
}

// windowKeys returns a window's distinct keys with their last-seen times.
func (s *Service) windowKeys(ctx context.Context, stateID, window string) (map[string]int64, error) {
	rows, err := s.db.R().QueryContext(ctx, "SELECT key, last_seen FROM state_window_keys WHERE state_id = ? AND window = ?", stateID, window)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var seen int64
		if err := rows.Scan(&k, &seen); err != nil {
			return nil, err
		}
		out[k] = seen
	}
	return out, rows.Err()
}

// winStmts are the commit's prepared window statements, prepared on first use.
type winStmts struct {
	ctx context.Context
	tx  *sql.Tx
	m   map[string]*sql.Stmt
}

func (s *winStmts) get(query string) (*sql.Stmt, error) {
	if st := s.m[query]; st != nil {
		return st, nil
	}
	st, err := s.tx.PrepareContext(s.ctx, query)
	if err != nil {
		return nil, err
	}
	s.m[query] = st
	return st, nil
}

func (s *winStmts) exec(query string, args ...any) error {
	st, err := s.get(query) //nolint:sqlclosecheck // closed with the others in close
	if err != nil {
		return err
	}
	_, err = st.ExecContext(s.ctx, args...)
	return err
}

func (s *winStmts) close() {
	for _, st := range s.m {
		_ = st.Close()
	}
}

const (
	sqlStateFilters = "SELECT filters FROM states WHERE id = ?"
	sqlWindowHashes = "SELECT window, def_hash FROM state_windows WHERE state_id = ?"
	sqlPruneBuckets = "DELETE FROM state_window_buckets WHERE state_id = ? AND window = ? AND bucket < ?"
	sqlPutBucket    = `INSERT INTO state_window_buckets(state_id, window, bucket, count, sum, min, max) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(state_id, window, bucket) DO UPDATE SET count = excluded.count, sum = excluded.sum, min = excluded.min, max = excluded.max`
	sqlDropKey = "DELETE FROM state_window_keys WHERE state_id = ? AND window = ? AND key = ?"
	sqlPutKey  = `INSERT INTO state_window_keys(state_id, window, key, last_seen) VALUES (?, ?, ?, ?)
		ON CONFLICT(state_id, window, key) DO UPDATE SET last_seen = excluded.last_seen`
	sqlPutOverflow = "UPDATE state_windows SET overflow = ? WHERE state_id = ? AND window = ?"
	sqlDropBuckets = "DELETE FROM state_window_buckets WHERE state_id = ? AND window = ?"
	sqlDropKeys    = "DELETE FROM state_window_keys WHERE state_id = ? AND window = ?"
	sqlPutRebuilt  = "UPDATE state_windows SET complete_from = ?, overflow = ? WHERE state_id = ? AND window = ?"
)

// writeWindows writes the changed windows of the states ids inside the commit transaction. A window is written only
// while its stored row is still the one its content belongs to: a definition change the API committed since the
// engine loaded the window (a new def_hash, or new filters, which rebuild every window of the state, §5.7.4)
// replaced the row, and the old definition's content must not land in the new one. The engine reloads those windows
// when it rereads the definitions.
func (e *Engine) writeWindows(ctx context.Context, tx *sql.Tx, ids []string) error {
	s := &winStmts{ctx: ctx, tx: tx, m: map[string]*sql.Stmt{}}
	defer s.close()
	for _, id := range ids {
		ws := e.wins[id]
		d := e.defs[id]
		if d == nil || !slices.ContainsFunc(ws, (*window).dirty) {
			continue
		}
		ok, hashes, err := s.current(id, d.st.Filters)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		for _, w := range ws {
			if w.dirty() && w.hash != "" && hashes[w.def.name] == w.hash {
				if err := w.write(s, id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// current reports whether the state still has the filters the engine loaded, with its windows' stored def_hash.
func (s *winStmts) current(id string, filters []string) (bool, map[string]string, error) {
	st, err := s.get(sqlStateFilters) //nolint:sqlclosecheck // closed in close
	if err != nil {
		return false, nil, err
	}
	var stored string
	switch err := st.QueryRowContext(s.ctx, id).Scan(&stored); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil, nil // deleted
	case err != nil:
		return false, nil, err
	}
	var fs []string
	if err := json.Unmarshal([]byte(stored), &fs); err != nil || !slices.Equal(fs, filters) {
		return false, nil, nil //nolint:nilerr // unreadable or other filters: the windows were rebuilt
	}
	q, err := s.get(sqlWindowHashes) //nolint:sqlclosecheck // closed in close
	if err != nil {
		return false, nil, err
	}
	rows, err := q.QueryContext(s.ctx, id)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, h string
		if err := rows.Scan(&n, &h); err != nil {
			return false, nil, err
		}
		out[n] = h
	}
	return true, out, rows.Err()
}

func (w *window) write(s *winStmts, id string) error {
	name := w.def.name
	if w.rebuilt {
		// Replace whatever is stored with the rebuilt content: every bucket and key is written below.
		if err := s.exec(sqlDropBuckets, id, name); err != nil {
			return err
		}
		if err := s.exec(sqlDropKeys, id, name); err != nil {
			return err
		}
		if err := s.exec(sqlPutRebuilt, w.completeFrom, w.overflow, id, name); err != nil {
			return err
		}
		w.dirtyB, w.dirtyK = make(map[int64]bool, len(w.buckets)), make(map[string]bool, len(w.keys))
		for _, b := range w.buckets {
			w.dirtyB[b.idx] = true
		}
		for _, k := range w.keys {
			w.dirtyK[k.key] = true
		}
		w.pruned, w.goneK, w.dirtyOvf = false, nil, false
	}
	if w.pruned {
		if err := s.exec(sqlPruneBuckets, id, name, w.floor); err != nil {
			return err
		}
	}
	for _, b := range w.buckets {
		if !w.dirtyB[b.idx] {
			continue
		}
		var mn, mx any
		if w.def.value != nil {
			mn, mx = b.min, b.max
		}
		if err := s.exec(sqlPutBucket, id, name, b.idx, b.count, b.sum, mn, mx); err != nil {
			return err
		}
	}
	gone := make([]string, 0, len(w.goneK))
	for k := range w.goneK {
		gone = append(gone, k)
	}
	sort.Strings(gone)
	for _, k := range gone {
		if err := s.exec(sqlDropKey, id, name, k); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(w.dirtyK))
	for k := range w.dirtyK {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		i, _ := w.findKey(k)
		if err := s.exec(sqlPutKey, id, name, k, w.keys[i].seen); err != nil {
			return err
		}
	}
	if w.dirtyOvf {
		if err := s.exec(sqlPutOverflow, w.overflow, id, name); err != nil {
			return err
		}
	}
	return nil
}
