package states

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/states/expr"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// State actions (ADR-0054): a webhook delivery or an alert when a state is set, cleared, changes or has held its value
// for a while. Actions are stored apart from the definition (state_actions); the engine fires them in its commit
// transaction into state_action_outbox, and the dispatcher (RunActions) delivers the outbox.

// Action triggers.
const (
	TriggerSet    = "set"
	TriggerClear  = "clear"
	TriggerChange = "change"
	TriggerHeld   = "held"
)

// Action targets.
const (
	TargetWebhook = "webhook"
	TargetAlert   = "alert"
)

// Action bounds and constants (ADR-0054).
const (
	MaxActionsPerState = 16
	MinHeldSeconds     = 10
	MaxHeldSeconds     = 7 * 24 * 3600
	MaxCooldownSeconds = 24 * 3600
	// ActionMaxAge is how old (engine time against the wall clock at the commit) a set, clear or change may be and
	// still fire: older ones come from a backlog (downtime, a restart) and are recorded as skipped.
	ActionMaxAge = 5 * time.Minute
	// MaxOutbox bounds the queued deliveries; firings beyond are dropped and counted.
	MaxOutbox = 10000
	// MaxAlertOutbox bounds the queued alert deliveries separately, so a paused hook that fills MaxOutbox cannot
	// stop alerts.
	MaxAlertOutbox = 1000
	// ActionType is the ce-type of action documents.
	ActionType = "pulse.state.action.v1"
	// ActionSubjectPrefix names action deliveries in webhook headers and the delivery log. Nothing is published there.
	ActionSubjectPrefix = "evt.pulse.state.action."
	// AlertRulePrefix prefixes the rule ID of an alert action's history entries and alert events.
	AlertRulePrefix = "state_action:"
)

// ErrActionNotFound is returned for an unknown action (or one of another state).
var ErrActionNotFound = errors.New("state action not found")

var actionNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// ActionInput creates or replaces an action.
type ActionInput struct {
	Name            string
	Enabled         bool
	Trigger         string
	HeldSeconds     int
	Condition       string
	Target          string
	HookID          string
	Severity        string
	IncludeValue    bool
	CooldownSeconds int
}

// Action is a stored action with its counters.
type Action struct {
	ID              string    `json:"id"`
	StateID         string    `json:"state_id"`
	Name            string    `json:"name"`
	Enabled         bool      `json:"enabled"`
	Trigger         string    `json:"trigger" enum:"set,clear,change,held"`
	HeldSeconds     int       `json:"held_seconds"`
	Condition       string    `json:"condition"`
	Target          string    `json:"target" enum:"webhook,alert"`
	HookID          string    `json:"hook_id"`
	Severity        string    `json:"severity"`
	IncludeValue    bool      `json:"include_value"`
	CooldownSeconds int       `json:"cooldown_seconds"`
	ArmedAt         time.Time `json:"armed_at" doc:"Created or last enabled: earlier changes never fire"`
	LastFiredAt     time.Time `json:"last_fired_at,omitzero" doc:"Engine time of the last firing"`
	Fired           int64     `json:"fired" doc:"Firings queued for delivery"`
	Suppressed      int64     `json:"suppressed" doc:"Firings within the cooldown, not sent"`
	Skipped         int64     `json:"skipped" doc:"Changes older than 5 minutes when processed (a backlog), not sent"`
	Dropped         int64     `json:"dropped" doc:"Firings lost because the delivery queue was full, not sent and not counted as fired"`
	Errors          int64     `json:"errors" doc:"Condition evaluations that failed"`
	LastError       string    `json:"last_error,omitempty"`
	HookMissing     bool      `json:"hook_missing" doc:"A webhook action whose outbound hook was deleted: its deliveries are dropped"`
	AlertFiring     bool      `json:"alert_firing" doc:"An alert action's alert is firing until the state's next change"`
	Pending         int       `json:"pending" doc:"Deliveries queued or being retried"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func (in *ActionInput) normalize(ctx context.Context, q queryer) error {
	in.Name = strings.TrimSpace(in.Name)
	if !actionNameRe.MatchString(in.Name) {
		return invalid("action name must match %s", actionNameRe)
	}
	switch in.Trigger {
	case TriggerSet, TriggerClear, TriggerChange:
		if in.HeldSeconds != 0 {
			return invalid("held_seconds is only for the held trigger")
		}
	case TriggerHeld:
		if in.HeldSeconds < MinHeldSeconds || in.HeldSeconds > MaxHeldSeconds {
			return invalid("held_seconds must be between %d and %d", MinHeldSeconds, MaxHeldSeconds)
		}
	default:
		return invalid("trigger must be set, clear, change or held")
	}
	if in.CooldownSeconds < 0 || in.CooldownSeconds > MaxCooldownSeconds {
		return invalid("cooldown_seconds must be between 0 and %d", MaxCooldownSeconds)
	}
	in.Condition = strings.TrimSpace(in.Condition)
	if in.Condition != "" {
		if err := expr.Validate(expr.KindCondition, in.Condition, expr.Options{}); err != nil {
			return invalid("%v", err)
		}
	}
	switch in.Target {
	case TargetWebhook:
		in.Severity = ""
		if in.HookID == "" {
			return invalid("a webhook action needs hook_id (an outbound hook)")
		}
		var one int
		err := q.QueryRowContext(ctx, "SELECT 1 FROM hooks_out WHERE id = ?", in.HookID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("no outbound hook with ID %q", in.HookID)
		} else if err != nil {
			return err
		}
	case TargetAlert:
		in.HookID = ""
		if in.Severity == "" {
			in.Severity = "warning"
		}
		if in.Severity != "info" && in.Severity != "warning" && in.Severity != "critical" {
			return invalid("severity must be info, warning or critical")
		}
	default:
		return invalid("target must be webhook or alert")
	}
	return nil
}

func (in *ActionInput) auditDetails(state string) map[string]any {
	return map[string]any{"state": state, "name": in.Name, "enabled": in.Enabled, "trigger": in.Trigger, "held_seconds": in.HeldSeconds,
		"condition": in.Condition, "target": in.Target, "hook_id": in.HookID, "severity": in.Severity, "include_value": in.IncludeValue,
		"cooldown_seconds": in.CooldownSeconds}
}

const actionCols = `id, state_id, name, enabled, trigger, held_seconds, condition, target, hook_id, severity, include_value, cooldown_seconds,
	armed_at, last_fired_at, held_rev, alert_rev, fired, suppressed, skipped, errors, dropped, last_error, created_at, updated_at`

// actionRow is a stored action with the engine's runtime fields.
type actionRow struct {
	Action
	armedAt, lastFiredAt, heldRev, alertRev int64
}

func scanAction(row interface{ Scan(...any) error }) (*actionRow, error) {
	var a actionRow
	var enabled, incl int
	var created, updated int64
	if err := row.Scan(&a.ID, &a.StateID, &a.Name, &enabled, &a.Trigger, &a.HeldSeconds, &a.Condition, &a.Target, &a.HookID, &a.Severity,
		&incl, &a.CooldownSeconds, &a.armedAt, &a.lastFiredAt, &a.heldRev, &a.alertRev, &a.Fired, &a.Suppressed, &a.Skipped, &a.Errors, &a.Dropped,
		&a.LastError, &created, &updated); err != nil {
		return nil, err
	}
	a.Enabled, a.IncludeValue = enabled == 1, incl == 1
	a.ArmedAt, a.CreatedAt, a.UpdatedAt = store.FromMs(a.armedAt).UTC(), store.FromMs(created).UTC(), store.FromMs(updated).UTC()
	if a.lastFiredAt > 0 {
		a.LastFiredAt = store.FromMs(a.lastFiredAt).UTC()
	}
	a.AlertFiring = a.alertRev > 0
	return &a, nil
}

func (s *Service) stateName(ctx context.Context, q queryer, stateID string) (string, error) {
	var name string
	err := q.QueryRowContext(ctx, "SELECT name FROM states WHERE id = ?", stateID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// ListActions returns a state's actions in name order, with their pending deliveries.
func (s *Service) ListActions(ctx context.Context, stateID string) ([]*Action, error) {
	if _, err := s.stateName(ctx, s.db.R(), stateID); err != nil {
		return nil, err
	}
	rows, err := s.db.R().QueryContext(ctx, "SELECT "+actionCols+" FROM state_actions WHERE state_id = ? ORDER BY name", stateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Action{}
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, &a.Action)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pending, err := s.pendingByAction(ctx, stateID)
	if err != nil {
		return nil, err
	}
	missing, err := s.missingHooks(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range out {
		a.Pending = pending[a.ID]
		a.HookMissing = a.Target == TargetWebhook && missing[a.HookID]
	}
	return out, nil
}

// missingHooks returns the hook IDs that webhook actions name and no outbound hook has (a deleted hook): their
// deliveries are dropped ("gone"), and the API shows the actions as broken.
func (s *Service) missingHooks(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.R().QueryContext(ctx, `SELECT DISTINCT a.hook_id FROM state_actions a
		WHERE a.target = 'webhook' AND NOT EXISTS (SELECT 1 FROM hooks_out h WHERE h.id = a.hook_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Service) pendingByAction(ctx context.Context, stateID string) (map[string]int, error) {
	rows, err := s.db.R().QueryContext(ctx, `SELECT o.action_id, COUNT(*) FROM state_action_outbox o JOIN state_actions a ON a.id = o.action_id
		WHERE a.state_id = ? GROUP BY o.action_id`, stateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// GetAction returns one action of a state.
func (s *Service) GetAction(ctx context.Context, stateID, id string) (*Action, error) {
	a, err := scanAction(s.db.R().QueryRowContext(ctx, "SELECT "+actionCols+" FROM state_actions WHERE id = ? AND state_id = ?", id, stateID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrActionNotFound
	}
	if err != nil {
		return nil, err
	}
	pending, err := s.pendingByAction(ctx, stateID)
	if err != nil {
		return nil, err
	}
	a.Pending = pending[a.ID]
	if a.Target == TargetWebhook {
		missing, err := s.missingHooks(ctx)
		if err != nil {
			return nil, err
		}
		a.HookMissing = missing[a.HookID]
	}
	return &a.Action, nil
}

// CreateAction adds an action to a state. It fires only for changes from now on.
func (s *Service) CreateAction(ctx context.Context, stateID string, in ActionInput, actor audit.Actor) (*Action, error) {
	id := strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String())
	now := store.Ms(s.now())
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		name, err := s.stateName(ctx, tx, stateID)
		if err != nil {
			return err
		}
		if err := in.normalize(ctx, tx); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM state_actions WHERE state_id = ?", stateID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxActionsPerState {
			return limitErr("at most %d actions per state", MaxActionsPerState)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_actions(id, state_id, name, enabled, trigger, held_seconds, condition, target, hook_id, severity,
			include_value, cooldown_seconds, armed_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, stateID, in.Name, boolInt(in.Enabled), in.Trigger, in.HeldSeconds, in.Condition, in.Target, in.HookID, in.Severity,
			boolInt(in.IncludeValue), in.CooldownSeconds, now, now, now); err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: an action named %q exists on this state", ErrConflict, in.Name)
			}
			return err
		}
		return audit.Insert(ctx, tx, actor, "state.action.create", id, audit.OK, in.auditDetails(name))
	})
	if err != nil {
		return nil, err
	}
	s.actionsChanged()
	return s.GetAction(ctx, stateID, id)
}

// UpdateAction replaces an action. Enabling a disabled action re-arms it (it fires only for changes from now on);
// disabling one ends its firing alert without a notification. Queued deliveries are kept.
func (s *Service) UpdateAction(ctx context.Context, stateID, id string, in ActionInput, actor audit.Actor) (*Action, error) {
	now := store.Ms(s.now())
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		name, err := s.stateName(ctx, tx, stateID)
		if err != nil {
			return err
		}
		cur, err := scanAction(tx.QueryRowContext(ctx, "SELECT "+actionCols+" FROM state_actions WHERE id = ? AND state_id = ?", id, stateID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrActionNotFound
		} else if err != nil {
			return err
		}
		if err := in.normalize(ctx, tx); err != nil {
			return err
		}
		armed := cur.armedAt
		if in.Enabled && !cur.Enabled {
			armed = now
		}
		alertRev := cur.alertRev
		if !in.Enabled || in.Target != TargetAlert || in.Trigger != cur.Trigger {
			alertRev = 0
		}
		if _, err := tx.ExecContext(ctx, `UPDATE state_actions SET name = ?, enabled = ?, trigger = ?, held_seconds = ?, condition = ?, target = ?,
			hook_id = ?, severity = ?, include_value = ?, cooldown_seconds = ?, armed_at = ?, alert_rev = ?, updated_at = ? WHERE id = ?`,
			in.Name, boolInt(in.Enabled), in.Trigger, in.HeldSeconds, in.Condition, in.Target, in.HookID, in.Severity, boolInt(in.IncludeValue),
			in.CooldownSeconds, armed, alertRev, now, id); err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: an action named %q exists on this state", ErrConflict, in.Name)
			}
			return err
		}
		return audit.Insert(ctx, tx, actor, "state.action.update", id, audit.OK, in.auditDetails(name))
	})
	if err != nil {
		return nil, err
	}
	s.actionsChanged()
	return s.GetAction(ctx, stateID, id)
}

// DeleteAction removes an action and its queued deliveries.
func (s *Service) DeleteAction(ctx context.Context, stateID, id string, actor audit.Actor) error {
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		name, err := s.stateName(ctx, tx, stateID)
		if err != nil {
			return err
		}
		var aname, target string
		err = tx.QueryRowContext(ctx, "SELECT name, target FROM state_actions WHERE id = ? AND state_id = ?", id, stateID).Scan(&aname, &target)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrActionNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM state_actions WHERE id = ?", id); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "state.action.delete", id, audit.OK, map[string]any{"state": name, "name": aname, "target": target})
	})
	if err == nil {
		s.actionsChanged()
	}
	return err
}

// ActionTarget returns an action's target (the API checks the target's write permission before a change).
func (s *Service) ActionTarget(ctx context.Context, stateID, id string) (string, error) {
	var target string
	err := s.db.R().QueryRowContext(ctx, "SELECT target FROM state_actions WHERE id = ? AND state_id = ?", id, stateID).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrActionNotFound
	}
	return target, err
}

// actionsChanged tells the engine to reread the actions and wakes the dispatcher.
func (s *Service) actionsChanged() {
	if s.engine != nil {
		s.engine.reloadActionsSoon()
	}
	s.wakeActions()
}

// ActionDoc is the document of an action delivery (type pulse.state.action.v1, ADR-0054). Value fields are left out
// when the action's include_value is off.
type ActionDoc struct {
	Action      ActionRef   `json:"action"`
	State       ActionState `json:"state"`
	Previous    *ActionPrev `json:"previous,omitempty"`
	HeldSeconds int         `json:"held_seconds,omitempty"`
	FiredAt     time.Time   `json:"fired_at"`
	Resolved    bool        `json:"resolved,omitempty"`
	Severity    string      `json:"severity,omitempty"`
}

// ActionRef names the action that fired.
type ActionRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Trigger string `json:"trigger"`
}

// ActionState is the state after the change.
type ActionState struct {
	Name      string          `json:"name"`
	Active    bool            `json:"active"`
	Value     json.RawMessage `json:"value,omitempty"`
	Since     time.Time       `json:"since,omitzero"`
	ChangedAt time.Time       `json:"changed_at,omitzero"`
	Revision  int64           `json:"revision"`
	Cause     string          `json:"cause"`
	Seq       int64           `json:"seq,omitempty"`
}

// ActionPrev is the state before the change (set, clear and change).
type ActionPrev struct {
	Active bool            `json:"active"`
	Value  json.RawMessage `json:"value,omitempty"`
}
