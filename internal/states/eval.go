package states

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// MaxLastErrorBytes caps state_values.last_error.
const MaxLastErrorBytes = 256

// stateDef is a loaded definition with its compiled programs.
type stateDef struct {
	st         *State
	set        *expr.Program
	clear      *expr.Program // nil: never cleared by events
	value      *expr.Program // nil: the value is null
	compileErr error         // the definition does not compile: every matching event counts an error
	initial    []byte        // canonical JSON
	winDefs    []*winDef     // in definition order
	winLoaded  bool          // the windows' content was loaded from the database
	size       int64         // estimated bytes of the definition and its programs
}

// val is a state's current value: the committed row plus the effects of the pending window.
type val struct {
	active                       bool
	value                        []byte
	since, changedAt, expiresAt  int64 // ms; 0 = NULL
	sourceSeq                    int64
	sourceSubject, sourceEventID string
	matched, errors              int64
	lastError                    string
	lastErrorAt                  int64
	revision, publishedRev       int64
	cause                        string
	decoded                      any
	decodedOK                    bool
}

// canonical re-encodes a JSON value the way expression results are encoded (sorted keys, compact), so an initial
// value and an equal computed value compare equal. Values ToJSON refuses are kept as stored.
func canonical(b []byte) []byte {
	v, err := expr.DecodeValue(b)
	if err != nil {
		return b
	}
	out, err := expr.ToJSON(v)
	if err != nil {
		return b
	}
	return out
}

// compileCtx compiles a definition's expressions with one regular expression budget for all of them (so the cost of a
// definition is bounded as a whole), and stops between expressions when ctx ends: compileErr is then ctx's error.
func (e *Engine) compileCtx(ctx context.Context, st *State) *stateDef {
	budget := &expr.Budget{}
	d := &stateDef{st: st, initial: canonical(st.Initial)}
	d.size = definitionBytes(st)
	names := make([]string, 0, len(st.Windows))
	for _, w := range st.Windows {
		names = append(names, w.Name)
		wd := &winDef{name: w.Name, durMs: int64(w.DurationSeconds) * 1000, widthMs: w.WidthMS()}
		d.winDefs = append(d.winDefs, wd)
		for _, p := range []struct {
			kind expr.Kind
			src  string
			dst  **expr.Program
		}{{expr.KindWhere, w.Where, &wd.where}, {expr.KindWindowValue, w.Value, &wd.value}, {expr.KindKey, w.Key, &wd.key}} {
			if p.src == "" {
				continue
			}
			if d.compileErr = ctx.Err(); d.compileErr != nil {
				return d
			}
			prog, err := e.ev.Compile(p.kind, p.src, expr.Options{Budget: budget})
			if err != nil {
				d.compileErr = fmt.Errorf("window %s: %w", w.Name, err)
				return d
			}
			*p.dst = prog
		}
	}
	opts := expr.Options{Windows: names, Budget: budget}
	var err error
	if d.compileErr = ctx.Err(); d.compileErr != nil {
		return d
	}
	if d.set, err = e.ev.Compile(expr.KindSet, st.Set, opts); err != nil {
		d.compileErr = err
		return d
	}
	if st.Clear != "" {
		if d.compileErr = ctx.Err(); d.compileErr != nil {
			return d
		}
		if d.clear, err = e.ev.Compile(expr.KindClear, st.Clear, opts); err != nil {
			d.compileErr = err
			return d
		}
	}
	if st.Value != "" {
		if d.compileErr = ctx.Err(); d.compileErr != nil {
			return d
		}
		if d.value, err = e.ev.Compile(expr.KindValue, st.Value, opts); err != nil {
			d.compileErr = err
		}
	}
	return d
}

// isCtxErr reports whether err is a context's cancellation or deadline. compileCtx stops with it when the engine stops;
// it says nothing about the definition, so it is never kept as a compileErr.
func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func scanVal(st *State) *val {
	c := st.Current
	return &val{active: c.Active, value: []byte(c.Value), since: store.Ms(c.Since), changedAt: store.Ms(c.ChangedAt),
		expiresAt: store.Ms(c.ExpiresAt), sourceSeq: c.SourceSeq, sourceSubject: c.SourceSubject, sourceEventID: c.SourceEventID,
		matched: c.Matched, errors: c.Errors, lastError: c.LastError, lastErrorAt: store.Ms(c.LastErrorAt),
		revision: c.Revision, publishedRev: c.PublishedRev, cause: c.cause}
}

// loadDefinitions reads every state (definitions and, for states new to the engine, their values), compiles the
// changed ones and rebuilds the matching trie and the cover. Values of known states stay in memory: the engine is
// their only writer.
func (e *Engine) loadDefinitions(ctx context.Context) error {
	all, err := e.svc.all(ctx)
	if err != nil {
		return err
	}
	defs := make(map[string]*stateDef, len(all))
	for _, st := range all {
		if old := e.defs[st.ID]; old != nil && old.st.Version == st.Version {
			defs[st.ID] = old
		} else {
			d := e.compileCtx(ctx, st)
			if isCtxErr(d.compileErr) {
				return d.compileErr // stopping: a property of the context, not of the definition, so never cached
			}
			defs[st.ID] = d
		}
		if e.vals[st.ID] == nil {
			e.vals[st.ID] = scanVal(st)
		}
	}
	for id := range e.vals {
		if defs[id] == nil {
			delete(e.vals, id)
			delete(e.dirty, id)
			delete(e.changed, id)
		}
	}
	for id := range e.wins {
		if defs[id] == nil {
			e.dropWindows(id)
		}
	}
	e.defs = defs
	// Windows of new and changed definitions are (re)loaded from the database: the caller committed the pending
	// window first, so the windows that were kept read back what memory held (§5.7.4).
	for _, id := range slices.Sorted(maps.Keys(defs)) {
		if d := defs[id]; !d.winLoaded {
			if err := e.loadWindows(ctx, d); err != nil {
				return err
			}
			d.winLoaded = true
		}
	}
	trie := &subjectTrie{}
	var filters []string
	for id, d := range defs {
		if !d.st.Enabled {
			continue
		}
		for _, f := range d.st.Filters {
			trie.add(f, id)
			filters = append(filters, f)
		}
	}
	e.trie = trie
	cover, wide := coverFilters(filters)
	if len(filters) == 0 {
		cover, wide = nil, false
	}
	if !slices.Equal(cover, e.cover) {
		if wide {
			e.log.Warn("states: the filters' cover degenerated to evt.>; the engine reads every event in full")
		}
		e.cover, e.wide = cover, wide
		e.stopConsumer() // restarted by the loop from the checkpoint with the new cover
		if len(cover) == 0 {
			// Nothing to read: move the checkpoint to the stream's end, so a state created later does not start
			// with a replay of everything published meanwhile (as on first start, §5.5).
			if s, err := e.js.Stream(ctx, streams.Events); err == nil {
				if last := s.CachedInfo().State.LastSeq; last > e.lastSeq {
					e.lastSeq = last
					e.pendingN++
					if e.firstAt.IsZero() {
						e.firstAt = e.o.Now()
					}
				}
			}
		}
	}
	return nil
}

// applyReload rereads the definitions after a change (§5.1 reconfiguration): it commits the pending window first, so
// a new cover restarts the consumer exactly at the checkpoint. A cleared state whose initial value changed reports
// the new initial value (cause backfill: the S5 backfill re-derives values on definition changes).
func (e *Engine) applyReload(ctx context.Context) error {
	e.reloadDue = false
	if err := e.commit(ctx, "commit:events", nil); err != nil {
		e.reloadDue = true
		return err
	}
	if err := e.loadDefinitions(ctx); err != nil {
		e.reloadDue = true
		return err
	}
	if err := e.loadJobs(ctx); err != nil {
		e.reloadDue = true
		return err
	}
	if err := e.reconcileInitial(ctx); err != nil {
		e.snapStale = true // the next successful commit rebuilds it
		return err
	}
	e.rebuildSnapshot() // names, visibility and enabled may have changed
	return nil
}

// reconcileInitial makes every cleared state report its definition's initial value, through the commit path (at start
// and after a reload, so a changed initial survives a stop before the engine reloaded).
func (e *Engine) reconcileInitial(ctx context.Context) error {
	now := e.nowMs()
	for _, id := range e.sortedIDs() {
		d, v := e.defs[id], e.vals[id]
		if e.backfilling(id) {
			continue // the backfill re-derives it from the new definition
		}
		if !v.active && !bytes.Equal(v.value, d.initial) {
			e.transition(id, false, d.initial, now, CauseBackfill, nil)
		}
	}
	return e.commit(ctx, "commit:reload", nil)
}

// source identifies the event behind a change.
type source struct {
	seq     int64
	subject string
	id      string
}

// transition sets a state's active flag and value at time at (ms). It reports whether active or value changed: only
// those bump the revision and are announced (§5.6). Clearing always drops the expiry.
func (e *Engine) transition(id string, active bool, value []byte, at int64, cause string, src *source) bool {
	v := e.vals[id]
	if v == nil {
		return false
	}
	e.markDirty(id)
	if !active {
		v.expiresAt = 0
	}
	activeChanged, valueChanged := v.active != active, !bytes.Equal(v.value, value)
	if !activeChanged && !valueChanged {
		return false
	}
	prev := prevValue{active: v.active, value: v.value, since: v.since}
	if activeChanged {
		v.since = at
	}
	if valueChanged {
		v.changedAt, v.value, v.decodedOK, v.decoded = at, value, false, nil
	}
	v.active = active
	v.revision++
	v.cause = cause
	if src != nil {
		v.sourceSeq, v.sourceSubject, v.sourceEventID = src.seq, src.subject, src.id
	}
	e.changed[id] = true
	e.onTransition(id, v, prev, cause, at)
	return true
}

func (e *Engine) markDirty(id string) {
	e.dirty[id] = true
	if e.firstAt.IsZero() {
		e.firstAt = e.o.Now()
	}
}

// handle processes one message: every matching enabled state, in name order (§5.2).
func (e *Engine) handle(msg jetstream.Msg) {
	md, err := msg.Metadata()
	if err != nil {
		e.log.Warn("states: message without metadata", "err", err)
		return
	}
	seq := md.Sequence.Stream
	e.numPending, e.pendingNP = md.NumPending, true
	e.caughtUp = md.NumPending == 0
	if seq <= e.lastSeq {
		return
	}
	e.process(seq, md.Timestamp.UnixMilli(), msg.Subject(), func() *expr.Env { return buildEnv(msg, md) })
}

// process evaluates one message (sequence seq, stream time ts) for every matching state; mkEnv builds its environment
// once a state matches.
func (e *Engine) process(seq uint64, ts int64, subject string, mkEnv func() *expr.Env) {
	e.newestMs = max(e.newestMs, ts)
	// The engine's own change events never drive a state, whatever the cover is (§5.6).
	if !strings.HasPrefix(subject, ChangeEventPrefix) {
		// A state whose backfill is pending or running is skipped: the backfill applies this event (§5.7.4).
		if ids := slices.DeleteFunc(e.trie.match(subject), e.backfilling); len(ids) > 0 {
			slices.SortFunc(ids, func(a, b string) int { return strings.Compare(e.defs[a].st.Name, e.defs[b].st.Name) })
			env := mkEnv()
			metrics.StateEvents.Inc()
			for _, id := range ids {
				e.applyEvent(id, env)
			}
		}
	}
	e.lastSeq = seq
	e.pendingN++
	if e.firstAt.IsZero() {
		e.firstAt = e.o.Now()
	}
}

func buildEnv(msg jetstream.Msg, md *jetstream.MsgMetadata) *expr.Env {
	return newEnv(msg.Subject(), msg.Headers(), msg.Data(), md.Timestamp, md.Sequence.Stream)
}

// newEnv is the environment of the event stored as seq under subject at stream time t. The subject, sequence and
// time must be trusted: the consumer's delivery metadata, or query.StoredMeta for a direct get.
func newEnv(subject string, h nats.Header, data []byte, t time.Time, seq uint64) *expr.Env {
	payload, text := expr.ParsePayload(data)
	headers := make(map[string]string, len(h))
	for k, vs := range h {
		if len(vs) > 0 {
			headers[k] = vs[0]
		}
	}
	env := &expr.Env{Event: expr.Event{
		Subject: subject, Tokens: strings.Split(subject, "."), Type: h.Get(envelope.HeaderType),
		Source: h.Get(envelope.HeaderSource), ID: h.Get(envelope.HeaderID), Headers: headers,
		ContentType: h.Get(envelope.HeaderContentType), Payload: payload, Text: text, Size: int64(len(data)),
		Time: t.UTC(), Seq: int64(seq), Trigger: expr.TriggerEvent, //nolint:gosec // sequences fit int64
	}}
	if t, err := time.Parse(envelope.TimeFormat, h.Get(envelope.HeaderTime)); err == nil {
		env.CETime = t.UTC()
	}
	return env
}

func (v *val) stateValue() expr.StateValue {
	if !v.decodedOK {
		v.decoded, _ = expr.DecodeValue(v.value)
		v.decodedOK = true
	}
	sv := expr.StateValue{Active: v.active, Value: v.decoded}
	if v.since != 0 {
		sv.Since = store.FromMs(v.since)
	}
	return sv
}

// applyEvent applies §4.1 to one state: clear wins; set evaluates value and moves the expiry; an evaluation error
// leaves the state unchanged and is counted.
func (e *Engine) applyEvent(id string, env *expr.Env) { e.applyEventWith(id, env, nil, true) }

// applyEventWith is applyEvent for a backfill (§5.7.4): feed selects the windows the event is added to (nil: all),
// and rules false adds the event to those windows only, without counting it or running clear, set and value (an
// event whose effect on the value the stored value already holds, while a rebuilt window still needs it).
func (e *Engine) applyEventWith(id string, env *expr.Env, feed func(*window) bool, rules bool) {
	d, v := e.defs[id], e.vals[id]
	if d == nil || v == nil {
		return
	}
	ts := env.Time.UnixMilli()
	e.markDirty(id)
	if rules {
		v.matched++
		// A TTL that passed before this event clears the state first, as the sweeper would have (replays stay identical).
		if v.active && v.expiresAt > 0 && v.expiresAt <= ts {
			e.expire(id, v)
		}
		if d.compileErr != nil {
			e.evalError(v, d.compileErr, ts, nil)
			return
		}
	} else if d.compileErr != nil {
		return
	}
	env.State, env.Window = v.stateValue(), nil
	if len(e.wins[id]) > 0 {
		// Step 0: the windows, so the expressions below see them with this event (§4.1).
		e.pruneState(id, ts)
		if !e.addToWindows(id, v, env, ts, feed) || !rules {
			return
		}
		env.Window = e.windowViews(id, ts)
	} else if !rules {
		return
	}
	src := &source{seq: env.Seq, subject: env.Subject, id: env.ID}
	if d.clear != nil {
		c, err := e.ev.Bool(d.clear, env)
		if err != nil {
			e.evalError(v, err, ts, env)
			return
		}
		if e.trace != nil {
			e.trace.clear = &c
		}
		if c {
			e.transition(id, false, d.initial, ts, CauseEvent, src)
			return
		}
	}
	s, err := e.ev.Bool(d.set, env)
	if err != nil {
		e.evalError(v, err, ts, env)
		return
	}
	if e.trace != nil {
		e.trace.set = &s
	}
	if !s {
		return
	}
	value := []byte("null")
	if d.value != nil {
		if value, err = e.ev.Value(d.value, env); err != nil {
			e.evalError(v, err, ts, env)
			return
		}
	}
	e.transition(id, true, value, ts, CauseEvent, src)
	if d.st.TTLSeconds > 0 {
		v.expiresAt = ts + int64(d.st.TTLSeconds)*1000
	}
}

func (e *Engine) evalError(v *val, err error, ts int64, env *expr.Env) {
	v.errors++
	v.lastError, v.lastErrorAt = scrubData(sanitizeError(err), env), ts
	if !e.dry { // a dry run's errors are the caller's samples, not the system's
		metrics.StateEvalErrors.Inc()
	}
}

// scrubData removes the event's own data from an error message: expr-lang formats runtime values into some messages
// unquoted ("invalid operation: int(<value>)"), so every string and number of the payload, the headers and the
// previous value that appears in the message is replaced by "…" (longest first; pieces shorter than 2 bytes are
// left, they cannot carry data worth hiding and would mangle every message).
func scrubData(msg string, env *expr.Env) string {
	if env == nil {
		return msg
	}
	var pieces []string
	var walk func(v any, budget *int)
	walk = func(v any, budget *int) {
		if *budget <= 0 {
			return
		}
		*budget--
		switch x := v.(type) {
		case string:
			pieces = append(pieces, x)
		case float64, bool, int, int64:
			pieces = append(pieces, fmt.Sprint(x))
		case []any:
			for _, y := range x {
				walk(y, budget)
			}
		case map[string]any:
			for k, y := range x {
				pieces = append(pieces, k)
				walk(y, budget)
			}
		}
	}
	budget := 4096
	walk(env.Payload, &budget)
	walk(env.State.Value, &budget)
	for _, h := range env.Headers {
		pieces = append(pieces, h)
	}
	if env.Payload == nil && env.Text != "" {
		pieces = append(pieces, env.Text)
	}
	slices.SortFunc(pieces, func(a, b string) int { return len(b) - len(a) })
	for _, p := range pieces {
		if len(p) >= 2 && len(p) <= len(msg) {
			msg = strings.ReplaceAll(msg, p, "…")
		}
	}
	return msg
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'`)

// sanitizeError makes an evaluation error safe to store and show (§3): runtime values are stripped (quoted strings in
// the message, such as strconv's echo of its input, become "…"), only the first line is kept (the expression
// snippet below it is the definition, not data, but the first line says what failed), at most MaxLastErrorBytes.
func sanitizeError(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = quoted.ReplaceAllString(s, `"…"`)
	if len(s) > MaxLastErrorBytes {
		s = s[:MaxLastErrorBytes]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// Writes ---------------------------------------------------------------------------------------------------------

func nullable(ms int64) any {
	if ms == 0 {
		return nil
	}
	return ms
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// commit writes the pending window in one transaction (§5.2): the dirty state_values rows, the published revisions
// the publisher confirmed, the checkpoint and also(tx). After the commit it swaps the read snapshot and announces
// the changes. point names the crash point for tests. On failure nothing in memory is lost: the engine stops
// consuming and retries.
func (e *Engine) commit(ctx context.Context, point string, also func(tx *sql.Tx) error) error {
	acks := e.pub.takeAcks()
	if len(e.dirty) == 0 && e.pendingN == 0 && len(acks) == 0 && also == nil && e.lastSeq == e.committed && len(e.actQ) == 0 && len(e.actDirty) == 0 {
		e.blocked = false // nothing is left to write (a failed reset was rolled back)
		return nil
	}
	e.maybeCrash(point)
	if len(acks) > 0 {
		e.maybeCrash("commit:acks")
	}
	ids := make([]string, 0, len(e.dirty))
	for id := range e.dirty {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	cp := e.lastSeq
	now := store.Ms(e.o.Now())
	dropped := 0
	err := e.db.Write(ctx, func(tx *sql.Tx) error {
		if len(ids) > 0 {
			stmt, err := tx.PrepareContext(ctx, `UPDATE state_values SET active = ?, value = ?, since = ?, changed_at = ?, expires_at = ?,
				source_seq = ?, source_subject = ?, source_event_id = ?, matched = ?, errors = ?, last_error = ?, last_error_at = ?,
				revision = ?, cause = ?, published_rev = MAX(published_rev, ?) WHERE state_id = ?`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, id := range ids {
				v := e.vals[id]
				if v == nil {
					continue
				}
				// States without change events have nothing to publish: their revisions count as published.
				var pub int64
				if d := e.defs[id]; d != nil && !d.st.ChangeEvents {
					pub = v.revision
				}
				if _, err := stmt.ExecContext(ctx, boolInt(v.active), string(v.value), nullable(v.since), nullable(v.changedAt),
					nullable(v.expiresAt), nullable(v.sourceSeq), nullStr(v.sourceSubject), nullStr(v.sourceEventID), v.matched,
					v.errors, nullStr(v.lastError), nullable(v.lastErrorAt), v.revision, v.cause, pub, id); err != nil {
					return err
				}
			}
		}
		for id, rev := range acks {
			if _, err := tx.ExecContext(ctx, "UPDATE state_values SET published_rev = MAX(published_rev, ?) WHERE state_id = ?", rev, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE state_engine SET last_seq = ?, updated_at = ? WHERE id = 1", int64(cp), now); err != nil { //nolint:gosec // sequences fit int64
			return err
		}
		if err := e.writeWindows(ctx, tx, ids); err != nil {
			return err
		}
		var err error
		if dropped, err = e.writeActions(ctx, tx); err != nil {
			return err
		}
		if also != nil {
			return also(tx)
		}
		return nil
	})
	if err != nil {
		e.pub.returnAcks(acks)
		e.blocked, e.firstAt = true, e.o.Now()
		return fmt.Errorf("states: commit: %w", err)
	}
	e.blocked = false
	for id, rev := range acks {
		if v := e.vals[id]; v != nil {
			v.publishedRev = max(v.publishedRev, rev)
		}
	}
	for _, id := range ids {
		if d, v := e.defs[id], e.vals[id]; d != nil && v != nil && !d.st.ChangeEvents {
			v.publishedRev = max(v.publishedRev, v.revision)
		}
	}
	e.committed = cp
	e.actionsCommitted(dropped)
	for _, id := range ids {
		for _, w := range e.wins[id] {
			w.clean()
		}
	}
	changed := e.changed
	e.dirty, e.changed = map[string]bool{}, map[string]bool{}
	e.pendingN, e.firstAt = 0, time.Time{}
	e.maybeCrash("after-commit")
	if e.snapStale {
		e.snapStale = false
		e.rebuildSnapshot() // definitions changed since the last snapshot (a failed reload commit)
	} else if len(ids) > 0 {
		e.updateSnapshot(ids)
	}
	if len(changed) > 0 {
		e.announce(changed)
	}
	return nil
}

// ChangeDoc is the data of change notifications (_sys.state.<name>) and change events (evt.pulse.state.changed.<name>),
// type pulse.state.changed.v1 (§5.6).
type ChangeDoc struct {
	Name      string          `json:"name"`
	Active    bool            `json:"active"`
	Value     json.RawMessage `json:"value"`
	Since     time.Time       `json:"since,omitzero"`
	ChangedAt time.Time       `json:"changed_at,omitzero"`
	ExpiresAt time.Time       `json:"expires_at,omitzero"`
	Cause     string          `json:"cause"`
	Seq       int64           `json:"seq,omitempty"`
	Revision  int64           `json:"revision"`
}

func (e *Engine) doc(d *stateDef, v *val) ChangeDoc {
	c := ChangeDoc{Name: d.st.Name, Active: v.active, Value: json.RawMessage(v.value), Since: store.FromMs(v.since),
		ChangedAt: store.FromMs(v.changedAt), ExpiresAt: store.FromMs(v.expiresAt), Cause: v.cause, Revision: v.revision}
	if v.cause == CauseEvent { // absent for tick, TTL, reset and definition changes (§5.6)
		c.Seq = v.sourceSeq
	}
	return c
}

// announce publishes the committed changes: a core notification for every state, a change event for states with
// change_events (through the publisher, which rate-limits and de-duplicates).
func (e *Engine) announce(changed map[string]bool) {
	ids := make([]string, 0, len(changed))
	for id := range changed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		d, v := e.defs[id], e.vals[id]
		if d == nil || v == nil {
			continue
		}
		metrics.StateChanges.WithLabelValues(v.cause).Inc()
		doc := e.doc(d, v)
		e.notify(id, doc)
		if d.st.ChangeEvents {
			e.pub.enqueue(id, doc)
		}
	}
}
