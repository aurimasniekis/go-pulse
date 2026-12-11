package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// The engine's side of state actions (ADR-0054): matching triggers at each transition, held checks in the TTL sweep,
// and the outbox rows and runtime fields written in the commit transaction.

// actionRule is a loaded action. The runtime fields are the engine's: they change only on its loop and are written
// in its commits.
type actionRule struct {
	id, stateID, name, trigger, target, hookID, severity string
	heldMs, cooldownMs, armedAt                          int64
	includeValue, enabled                                bool
	condSrc                                              string
	cond                                                 *expr.Program
	condErr                                              error

	lastFiredAt, heldRev, alertRev              int64
	fired, suppressed, skipped, errors, dropped int64
	lastError                                   string
}

// ruleRuntime is the part of a rule a failed commit must roll back.
type ruleRuntime struct {
	lastFiredAt, heldRev, alertRev              int64
	fired, suppressed, skipped, errors, dropped int64
	lastError                                   string
}

func (r *actionRule) runtime() ruleRuntime {
	return ruleRuntime{r.lastFiredAt, r.heldRev, r.alertRev, r.fired, r.suppressed, r.skipped, r.errors, r.dropped, r.lastError}
}

func (r *actionRule) setRuntime(rt ruleRuntime) {
	r.lastFiredAt, r.heldRev, r.alertRev, r.fired, r.suppressed, r.skipped, r.errors, r.dropped, r.lastError =
		rt.lastFiredAt, rt.heldRev, rt.alertRev, rt.fired, rt.suppressed, rt.skipped, rt.errors, rt.dropped, rt.lastError
}

// outboxRow is a firing waiting for the next commit.
type outboxRow struct {
	actionID, target, hookID, eventID, kind string
	payload                                 []byte
	// What a firing changed on its rule, to undo it when the outbox is full and the firing is dropped.
	// For a resolution, rev is the revision of the firing it resolves.
	at, rev, prevLastFired, prevAlertRev int64
}

// drop undoes a dropped firing's effect on its rule: it is not counted as fired and sets no cooldown or alert.
// A dropped resolution (its firing was dropped in the same batch) only gives the alert back to the firing's undo.
// Drops must be undone in reverse queue order so that lastFiredAt and alertRev chain back correctly.
func (rt *ruleRuntime) drop(q outboxRow) {
	if q.kind == "resolved" {
		if rt.alertRev == 0 {
			rt.alertRev = q.rev
		}
		return
	}
	rt.fired--
	rt.dropped++
	if rt.lastFiredAt == q.at {
		rt.lastFiredAt = q.prevLastFired
	}
	if q.target == TargetAlert && rt.alertRev == q.rev {
		rt.alertRev = q.prevAlertRev
	}
}

// actSave is what saveActions keeps for restoreActions.
type actSave struct {
	queued int
	rules  map[*actionRule]ruleRuntime
	dirty  map[string]bool
}

// reloadActionsSoon makes the engine reread the actions. It does not block.
func (e *Engine) reloadActionsSoon() {
	select {
	case e.actReload <- struct{}{}:
	default:
	}
}

// loadActions (re)reads every action. Runtime fields of actions already loaded stay the engine's (they may hold
// changes not committed yet), unless the action was re-armed or disabled in the meantime.
func (e *Engine) loadActions(ctx context.Context) error {
	rows, err := e.db.R().QueryContext(ctx, "SELECT "+actionCols+" FROM state_actions ORDER BY state_id, name")
	if err != nil {
		return err
	}
	defer rows.Close()
	old := map[string]*actionRule{}
	for _, rs := range e.actions {
		for _, r := range rs {
			old[r.id] = r
		}
	}
	next := map[string][]*actionRule{}
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return err
		}
		r := &actionRule{id: a.ID, stateID: a.StateID, name: a.Name, trigger: a.Trigger, target: a.Target, hookID: a.HookID,
			severity: a.Severity, heldMs: int64(a.HeldSeconds) * 1000, cooldownMs: int64(a.CooldownSeconds) * 1000, armedAt: a.armedAt,
			includeValue: a.IncludeValue, enabled: a.Enabled, condSrc: a.Condition,
			lastFiredAt: a.lastFiredAt, heldRev: a.heldRev, alertRev: a.alertRev, fired: a.Fired, suppressed: a.Suppressed,
			skipped: a.Skipped, errors: a.Errors, dropped: a.Dropped, lastError: a.LastError}
		if o := old[a.ID]; o != nil {
			rt := o.runtime()
			if o.armedAt != r.armedAt || !r.enabled || o.trigger != r.trigger || o.target != r.target {
				rt.alertRev = r.alertRev // the service ended the alert (re-armed, disabled or changed)
			}
			r.setRuntime(rt)
			if o.condSrc == r.condSrc {
				r.cond, r.condErr = o.cond, o.condErr
			}
		}
		if r.condSrc != "" && r.cond == nil && r.condErr == nil {
			r.cond, r.condErr = e.ev.Compile(expr.KindCondition, r.condSrc, expr.Options{})
		}
		next[a.StateID] = append(next[a.StateID], r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	e.actions = next
	return nil
}

// saveActions records the action effects queued so far for state id, for restoreActions after a failed commit.
func (e *Engine) saveActions(id string) actSave {
	s := actSave{queued: len(e.actQ), rules: map[*actionRule]ruleRuntime{}, dirty: maps.Clone(e.actDirty)}
	for _, r := range e.actions[id] {
		s.rules[r] = r.runtime()
	}
	return s
}

func (e *Engine) restoreActions(s actSave) {
	e.actQ = e.actQ[:s.queued]
	for r, rt := range s.rules {
		r.setRuntime(rt)
	}
	e.actDirty = s.dirty
}

// maxOutbox is MaxOutbox; tests lower it.
var maxOutbox = MaxOutbox

// maxAlertOutbox is MaxAlertOutbox; tests lower it.
var maxAlertOutbox = MaxAlertOutbox

// prevValue is a state before a transition.
type prevValue struct {
	active bool
	value  []byte
	since  int64
}

// onTransition matches the actions of state id against a committed-to-be change (transition) at engine time at.
func (e *Engine) onTransition(id string, v *val, prev prevValue, cause string, at int64) {
	if e.staging || e.dry || len(e.actions[id]) == 0 {
		return
	}
	d := e.defs[id]
	if d == nil {
		return
	}
	for _, r := range e.actions[id] {
		if !r.enabled {
			continue
		}
		if r.target == TargetAlert && r.alertRev > 0 && r.alertRev < v.revision {
			e.resolveAlert(d, v, r, at)
		}
		if cause == CauseBackfill {
			continue // a backfill, catch-up or re-derivation never fires (ADR-0054)
		}
		match := false
		switch r.trigger {
		case TriggerSet:
			match = !prev.active && v.active
		case TriggerClear:
			match = prev.active && !v.active
		case TriggerChange:
			match = true
		}
		if match {
			e.fire(d, v, r, r.trigger, at, &prev, cause)
		}
	}
}

// onInstall resolves the firing alerts of a state whose value a backfill replaced (it fires nothing).
func (e *Engine) onInstall(id string, v *val) {
	if e.staging || e.dry {
		return
	}
	d := e.defs[id]
	for _, r := range e.actions[id] {
		if r.enabled && r.target == TargetAlert && r.alertRev > 0 && r.alertRev < v.revision && d != nil {
			e.resolveAlert(d, v, r, e.nowMs())
		}
	}
}

// checkHeld fires the held actions whose hold has passed by engine time now (the TTL sweep, while caught up). It
// reports whether anything needs a commit.
func (e *Engine) checkHeld(now int64) bool {
	if e.staging || e.dry || len(e.actions) == 0 {
		return false
	}
	dirty := false
	for _, id := range e.sortedIDs() {
		rules := e.actions[id]
		if len(rules) == 0 {
			continue
		}
		d, v := e.defs[id], e.vals[id]
		if d == nil || v == nil || !d.st.Enabled || e.backfilling(id) || !v.active || v.cause == CauseBackfill {
			continue
		}
		start := max(v.since, v.changedAt)
		for _, r := range rules {
			if !r.enabled || r.trigger != TriggerHeld || v.revision <= r.heldRev || start < r.armedAt {
				continue
			}
			deadline := start + r.heldMs
			if deadline > now {
				continue
			}
			r.heldRev = v.revision
			e.actDirty[r.id] = true
			dirty = true
			e.fire(d, v, r, TriggerHeld, deadline, nil, v.cause)
		}
	}
	return dirty
}

// fire applies the age rule, the condition and the cooldown, and queues the delivery.
func (e *Engine) fire(d *stateDef, v *val, r *actionRule, trigger string, at int64, prev *prevValue, cause string) {
	if at < r.armedAt {
		return // a change from before the action existed or was enabled
	}
	e.actDirty[r.id] = true
	if trigger != TriggerHeld && store.Ms(e.o.Now())-at > ActionMaxAge.Milliseconds() {
		r.skipped++
		metrics.StateActions.WithLabelValues("skipped").Inc()
		return
	}
	if r.condErr != nil || r.cond != nil {
		ok, err := r.condErr == nil, r.condErr
		if err == nil {
			env := &expr.ActionEnv{State: v.stateValue(), Trigger: trigger, Cause: cause}
			if prev != nil {
				env.Prev = prevState(prev)
			} else {
				env.Prev = env.State
			}
			ok, err = e.ev.Condition(r.cond, env)
		}
		if err != nil {
			r.errors++
			r.lastError = truncate(sanitizeError(err), MaxLastErrorBytes)
			metrics.StateActions.WithLabelValues("error").Inc()
			return
		}
		if !ok {
			return
		}
	}
	if r.cooldownMs > 0 && r.lastFiredAt > 0 && at-r.lastFiredAt < r.cooldownMs {
		r.suppressed++
		metrics.StateActions.WithLabelValues("suppressed").Inc()
		return
	}
	prevFired, prevAlert := r.lastFiredAt, r.alertRev
	r.lastFiredAt = at
	r.fired++
	suffix := ""
	if trigger == TriggerHeld {
		suffix = "-held"
	}
	if r.target == TargetAlert && (trigger == TriggerSet || trigger == TriggerHeld) {
		r.alertRev = v.revision
	}
	e.actQ = append(e.actQ, outboxRow{actionID: r.id, target: r.target, hookID: r.hookID, kind: "firing",
		eventID: fmt.Sprintf("act-%s-%d%s", r.id, v.revision, suffix), payload: e.actionDoc(d, v, r, trigger, at, prev, false),
		at: at, rev: v.revision, prevLastFired: prevFired, prevAlertRev: prevAlert})
}

// resolveAlert queues the resolution of an alert action's firing alert (no condition, no cooldown).
func (e *Engine) resolveAlert(d *stateDef, v *val, r *actionRule, at int64) {
	rev := r.alertRev
	r.alertRev = 0
	e.actDirty[r.id] = true
	e.actQ = append(e.actQ, outboxRow{actionID: r.id, target: r.target, kind: "resolved",
		rev: rev, eventID: fmt.Sprintf("act-%s-%d-resolved", r.id, rev), payload: e.actionDoc(d, v, r, r.trigger, at, nil, true)})
}

func prevState(p *prevValue) expr.StateValue {
	val, _ := expr.DecodeValue(p.value)
	sv := expr.StateValue{Active: p.active, Value: val}
	if p.since != 0 {
		sv.Since = store.FromMs(p.since)
	}
	return sv
}

func (e *Engine) actionDoc(d *stateDef, v *val, r *actionRule, trigger string, at int64, prev *prevValue, resolved bool) []byte {
	doc := ActionDoc{Action: ActionRef{ID: r.id, Name: r.name, Trigger: trigger},
		State: ActionState{Name: d.st.Name, Active: v.active, Since: msTime(v.since), ChangedAt: msTime(v.changedAt),
			Revision: v.revision, Cause: v.cause},
		FiredAt: msTime(at), Resolved: resolved}
	if v.cause == CauseEvent {
		doc.State.Seq = v.sourceSeq
	}
	if r.includeValue {
		doc.State.Value = json.RawMessage(v.value)
	}
	if prev != nil {
		doc.Previous = &ActionPrev{Active: prev.active}
		if r.includeValue {
			doc.Previous.Value = json.RawMessage(prev.value)
		}
	}
	if trigger == TriggerHeld {
		doc.HeldSeconds = int(r.heldMs / 1000)
	}
	if r.target == TargetAlert {
		doc.Severity = r.severity
	}
	b, _ := json.Marshal(doc)
	return b
}

// writeActions writes the queued firings and the dirty runtime fields inside the commit transaction. A row for an
// action deleted meanwhile is left out (its reload is on its way). A firing that finds the outbox full (MaxOutbox) is
// dropped: it is not counted as fired but in the rule's dropped counter (and its alert is not marked firing). A
// resolution is never dropped (there is at most one per firing alert, so they are bounded by the number of actions),
// which keeps a firing alert from staying firing forever. It returns the number of firings dropped; the rules take the
// drops over in actionsCommitted, so a failed commit that is retried computes them again.
func (e *Engine) writeActions(ctx context.Context, tx *sql.Tx) (int, error) {
	e.actDropped = e.actDropped[:0]
	if len(e.actQ) > 0 {
		// Webhook and alert firings have separate budgets: a paused hook that fills its own cannot stop alerts.
		var nHook, nAlert int
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(target <> ?), 0), COALESCE(SUM(target = ?), 0) FROM state_action_outbox",
			TargetAlert, TargetAlert).Scan(&nHook, &nAlert); err != nil {
			return 0, err
		}
		type firingKey struct {
			action string
			rev    int64
		}
		lostFiring := map[firingKey]bool{}
		now := store.Ms(e.o.Now())
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO state_action_outbox(action_id, target, hook_id, event_id, kind, payload, created_at, next_at)
			SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM state_actions WHERE id = ?)`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for _, q := range e.actQ {
			n, limit := &nHook, maxOutbox
			if q.target == TargetAlert {
				n, limit = &nAlert, maxAlertOutbox
			}
			if q.kind == "resolved" {
				// A resolution is exempt from the cap only when its firing was queued (now or earlier).
				if lostFiring[firingKey{q.actionID, q.rev}] {
					e.actDropped = append(e.actDropped, q)
					continue
				}
			} else if *n >= limit {
				lostFiring[firingKey{q.actionID, q.rev}] = true
				e.actDropped = append(e.actDropped, q)
				continue
			}
			res, err := stmt.ExecContext(ctx, q.actionID, q.target, q.hookID, q.eventID, q.kind, string(q.payload), now, now, q.actionID)
			if err != nil {
				return 0, err
			}
			if k, _ := res.RowsAffected(); k > 0 {
				*n++
			}
		}
	}
	if len(e.actDirty) > 0 {
		byID := map[string]*actionRule{}
		for _, rs := range e.actions {
			for _, r := range rs {
				byID[r.id] = r
			}
		}
		ids := slices.Sorted(maps.Keys(e.actDirty))
		for _, id := range ids {
			r := byID[id]
			if r == nil {
				continue
			}
			rt := r.runtime()
			for _, q := range slices.Backward(e.actDropped) {
				if q.actionID == id {
					rt.drop(q)
				}
			}
			// alert_rev is written only while the action is as this engine loaded it: the service ends an alert
			// (re-arm, disable, a changed trigger or target) in its own transaction, and a commit of the engine that
			// started before it reloaded must not bring the alert back.
			if _, err := tx.ExecContext(ctx, `UPDATE state_actions SET last_fired_at = ?, held_rev = ?, fired = ?, suppressed = ?,
				skipped = ?, errors = ?, dropped = ?, last_error = ?,
				alert_rev = CASE WHEN enabled = 1 AND armed_at = ? AND trigger = ? AND target = ? THEN ? ELSE alert_rev END WHERE id = ?`,
				rt.lastFiredAt, rt.heldRev, rt.fired, rt.suppressed, rt.skipped, rt.errors, rt.dropped, rt.lastError,
				r.armedAt, r.trigger, r.target, rt.alertRev, id); err != nil {
				return 0, err
			}
		}
	}
	return len(e.actDropped), nil
}

// actionsCommitted runs after a successful commit: the queue is written, the dispatcher is woken.
func (e *Engine) actionsCommitted(dropped int) {
	queued := len(e.actQ) - dropped
	dq := slices.Clone(e.actDropped)
	if dropped > 0 {
		byID := map[string]*actionRule{}
		for _, rs := range e.actions {
			for _, r := range rs {
				byID[r.id] = r
			}
		}
		for _, q := range slices.Backward(e.actDropped) {
			if r := byID[q.actionID]; r != nil {
				rt := r.runtime()
				rt.drop(q)
				r.setRuntime(rt)
			}
		}
		e.actDropped = e.actDropped[:0]
		firings := 0
		for _, q := range dq {
			if q.kind != "resolved" {
				firings++
			}
		}
		metrics.StateActions.WithLabelValues("dropped").Add(float64(firings))
		e.log.Warn("states: action outbox is full; firings dropped", "dropped", dropped, "max", maxOutbox)
	}
	e.actQ, e.actDirty = e.actQ[:0], map[string]bool{}
	if queued > 0 {
		metrics.StateActions.WithLabelValues("queued").Add(float64(queued))
		e.svc.wakeActions()
	}
}

func truncate(s string, n int) string { return cutUTF8(s, n) }
