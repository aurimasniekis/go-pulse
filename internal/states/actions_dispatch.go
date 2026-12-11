package states

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// Webhook delivery outcomes (ActionSinks.Webhook).
const (
	DeliveryDelivered = "delivered"
	DeliveryRetry     = "retry"
	DeliveryDead      = "dead"
	DeliveryPaused    = "paused" // the hook is paused: keep the row, try again later
	DeliveryGone      = "gone"   // the hook was deleted: drop the row
)

// ActionDelivery is one webhook delivery of an action document.
type ActionDelivery struct {
	EventID string
	Subject string
	Type    string
	Time    time.Time
	Data    []byte
	Attempt int // 1 for the first attempt
}

// StateAlert is an alert action's firing or resolution, for the alert history and notifiers.
type StateAlert struct {
	ActionID   string
	ActionName string
	State      string
	Severity   string
	Kind       string // firing | resolved
	Summary    string
	At         time.Time
}

// ActionSinks deliver the outbox: Webhook through the outbound service (its guarded client, signature, backoff and
// delivery log), Alert into the alert history inside tx, returning what to notify after the commit. A nil sink leaves
// its rows queued.
type ActionSinks struct {
	Webhook func(ctx context.Context, hookID string, d ActionDelivery) (outcome string, retryIn time.Duration)
	Alert   func(ctx context.Context, tx *sql.Tx, a StateAlert) (notify func(), err error)
	Log     *slog.Logger
	// Now is the clock (tests); default time.Now.
	Now func() time.Time
}

const (
	dispatchBatch     = 500
	dispatchPerTarget = 25 // rows per (target, hook) group looked at in a round
	pausedRetry       = 5 * time.Second
	dispatchIdle      = time.Minute
	dispatchFailure   = 5 * time.Second
)

func (s ActionSinks) withDefaults() ActionSinks {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	return s
}

type outboxItem struct {
	id                                      int64
	actionID, target, hookID, eventID, kind string
	payload                                 []byte
	createdAt                               int64
	attempts                                int
	nextAt                                  int64
}

// RunActions delivers the action outbox until ctx ends (ADR-0054): oldest first, keeping the order per target (a
// hook, or the alert notifiers), deleting a row once it was delivered or gave up. A crash between a delivery and the
// delete delivers it again (at least once): receivers de-duplicate on the event ID.
func (s *Service) RunActions(ctx context.Context, sinks ActionSinks) {
	sinks = sinks.withDefaults()
	log := sinks.Log.With("component", "state-actions")
	for ctx.Err() == nil {
		wait, err := s.dispatchOnce(ctx, sinks, log)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("state actions: dispatch", "err", err)
			wait = dispatchFailure
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-t.C:
		case <-s.actWake:
		}
		t.Stop()
	}
}

// dispatchOnce delivers the due rows of one round and returns how long to wait for the next one. A round looks at
// the oldest dispatchPerTarget rows of every (target, hook) group, so a paused or backing-off hook, however many rows
// it holds, can neither starve another hook nor the alerts. It returns 0 only when it made progress (deleted a row);
// otherwise it waits until the earliest next_at of the groups it could try.
func (s *Service) dispatchOnce(ctx context.Context, sinks ActionSinks, log *slog.Logger) (time.Duration, error) {
	sinks = sinks.withDefaults()
	items, err := s.outbox(ctx)
	if err != nil {
		return 0, err
	}
	now := store.Ms(sinks.Now())
	next := int64(0)
	progress := false
	blocked := map[string]bool{}
	later := func(at int64) {
		if next == 0 || at < next {
			next = at
		}
	}
	for _, it := range items {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		key := it.target + ":" + it.hookID
		if blocked[key] {
			continue
		}
		if it.nextAt > now {
			blocked[key] = true // later rows of this target wait for it: deliveries keep their order
			later(it.nextAt)
			continue
		}
		switch it.target {
		case TargetWebhook:
			if sinks.Webhook == nil {
				blocked[key] = true
				continue
			}
			at, err := s.deliverWebhook(ctx, sinks, it, log)
			if err != nil {
				return 0, err
			}
			if at > 0 {
				blocked[key] = true
				later(at)
			} else {
				progress = true
			}
		case TargetAlert:
			if sinks.Alert == nil {
				blocked[key] = true
				continue
			}
			if err := s.deliverAlert(ctx, sinks, it); err != nil {
				return 0, err
			}
			progress = true
		}
		now = store.Ms(sinks.Now())
	}
	if progress {
		return 0, nil // more rows of a group may be due
	}
	if next == 0 {
		return dispatchIdle, nil
	}
	return max(time.Millisecond, time.Duration(next-store.Ms(sinks.Now()))*time.Millisecond), nil
}

// outbox returns the oldest rows of every (target, hook) group, oldest first.
func (s *Service) outbox(ctx context.Context) ([]outboxItem, error) {
	rows, err := s.db.R().QueryContext(ctx, `SELECT id, action_id, target, hook_id, event_id, kind, payload, created_at, attempts, next_at FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY target, hook_id ORDER BY id) AS rn FROM state_action_outbox)
		WHERE rn <= ? ORDER BY id LIMIT ?`, dispatchPerTarget, dispatchBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []outboxItem
	for rows.Next() {
		var it outboxItem
		var payload string
		if err := rows.Scan(&it.id, &it.actionID, &it.target, &it.hookID, &it.eventID, &it.kind, &payload, &it.createdAt, &it.attempts, &it.nextAt); err != nil {
			return nil, err
		}
		it.payload = []byte(payload)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Service) deleteOutbox(ctx context.Context, id int64) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM state_action_outbox WHERE id = ?", id)
		return err
	})
}

// deliverWebhook makes one attempt; it returns when the row is due again (0: done with it).
func (s *Service) deliverWebhook(ctx context.Context, sinks ActionSinks, it outboxItem, log *slog.Logger) (int64, error) {
	var doc ActionDoc
	_ = json.Unmarshal(it.payload, &doc)
	outcome, retryIn := sinks.Webhook(ctx, it.hookID, ActionDelivery{EventID: it.eventID, Subject: ActionSubjectPrefix + doc.State.Name,
		Type: ActionType, Time: doc.FiredAt, Data: it.payload, Attempt: it.attempts + 1})
	switch outcome {
	case DeliveryDelivered, DeliveryDead, DeliveryGone:
		metrics.StateActions.WithLabelValues(map[string]string{DeliveryDelivered: "delivered", DeliveryDead: "dead", DeliveryGone: "dead"}[outcome]).Inc()
		if outcome != DeliveryDelivered {
			log.Warn("state actions: webhook delivery gave up", "action", it.actionID, "hook", it.hookID, "event_id", it.eventID, "outcome", outcome)
		}
		return 0, s.deleteOutbox(ctx, it.id)
	case DeliveryPaused:
		at := store.Ms(sinks.Now().Add(pausedRetry))
		return at, s.db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE state_action_outbox SET next_at = ? WHERE id = ?", at, it.id)
			return err
		})
	default:
		metrics.StateActions.WithLabelValues("retry").Inc()
		at := store.Ms(sinks.Now().Add(retryIn))
		return at, s.db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE state_action_outbox SET attempts = attempts + 1, next_at = ? WHERE id = ?", at, it.id)
			return err
		})
	}
}

// deliverAlert writes the alert history entry and deletes the row in one transaction (exactly once), then notifies.
func (s *Service) deliverAlert(ctx context.Context, sinks ActionSinks, it outboxItem) error {
	var doc ActionDoc
	if err := json.Unmarshal(it.payload, &doc); err != nil {
		return s.deleteOutbox(ctx, it.id)
	}
	doc.Resolved = doc.Resolved || it.kind == "resolved"
	a := StateAlert{ActionID: it.actionID, ActionName: doc.Action.Name, State: doc.State.Name, Severity: doc.Severity, Kind: it.kind,
		Summary: alertSummary(doc), At: doc.FiredAt}
	var notify func()
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM state_action_outbox WHERE id = ?", it.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // the action was deleted meanwhile
		}
		notify, err = sinks.Alert(ctx, tx, a)
		return err
	})
	if err != nil {
		return err
	}
	metrics.StateActions.WithLabelValues("delivered").Inc()
	if notify != nil {
		notify()
	}
	return nil
}

// maxSummaryValue bounds the value quoted in an alert summary.
const maxSummaryValue = 200

// alertSummary is the text of an alert action's notification.
func alertSummary(d ActionDoc) string {
	var b strings.Builder
	b.WriteString(d.State.Name)
	switch {
	case d.Resolved:
		b.WriteString(": resolved (the state changed)")
	case d.Action.Trigger == TriggerSet:
		b.WriteString(" was set")
	case d.Action.Trigger == TriggerClear:
		b.WriteString(" was cleared")
	case d.Action.Trigger == TriggerChange:
		b.WriteString(" changed")
	case d.Action.Trigger == TriggerHeld:
		fmt.Fprintf(&b, " has held its value for %s", time.Duration(d.HeldSeconds)*time.Second)
	}
	if len(d.State.Value) > 0 && !d.Resolved {
		v := string(d.State.Value)
		if len(v) > maxSummaryValue {
			v = cutUTF8(v, maxSummaryValue) + "…"
		}
		b.WriteString(": ")
		b.WriteString(v)
	}
	return b.String()
}

// cutUTF8 cuts s to at most n bytes without splitting a character.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
