package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// State actions and the state history (ADR-0054).

// StateActionBody creates or replaces a state action.
type StateActionBody struct {
	Name            string `json:"name" doc:"1–48 characters of [a-z0-9_-], unique per state"`
	Enabled         *bool  `json:"enabled,omitempty" doc:"Fire the action (default true). Enabling a disabled action re-arms it: it fires only for changes from then on"`
	Trigger         string `json:"trigger" enum:"set,clear,change,held" doc:"set: cleared to set; clear: set to cleared; change: every change of active or value; held: set with the same value for held_seconds"`
	HeldSeconds     int    `json:"held_seconds,omitempty" doc:"For held only: 10 s to 7 d"`
	Condition       string `json:"condition,omitempty" doc:"Optional expression (bool) over state, prev, trigger and cause; the action fires only when it is true"`
	Target          string `json:"target" enum:"webhook,alert" doc:"webhook: deliver to an outbound hook; alert: notify through the alert notifiers and history"`
	HookID          string `json:"hook_id,omitempty" doc:"For webhook: the outbound hook's ID"`
	Severity        string `json:"severity,omitempty" enum:"info,warning,critical" doc:"For alert (default warning)"`
	IncludeValue    *bool  `json:"include_value,omitempty" doc:"Include the state's value in the delivery or alert text (default true)"`
	CooldownSeconds int    `json:"cooldown_seconds,omitempty" minimum:"0" maximum:"86400" doc:"Firings within this long after the previous one are suppressed"`
}

func (b StateActionBody) input() states.ActionInput {
	on := func(p *bool) bool { return p == nil || *p }
	return states.ActionInput{Name: b.Name, Enabled: on(b.Enabled), Trigger: b.Trigger, HeldSeconds: b.HeldSeconds, Condition: b.Condition,
		Target: b.Target, HookID: b.HookID, Severity: b.Severity, IncludeValue: on(b.IncludeValue), CooldownSeconds: b.CooldownSeconds}
}

// StateActionsList is a state's actions.
type StateActionsList struct {
	Actions []*states.Action `json:"actions"`
}

// StateHistoryEntry is one stored change event of a state.
type StateHistoryEntry struct {
	Seq       uint64          `json:"seq" doc:"Sequence of the change event in EVENTS"`
	Time      time.Time       `json:"time" doc:"When the change event was stored"`
	Verified  bool            `json:"verified" doc:"pulsed's signature verified; do not rely on an unverified entry"`
	Active    bool            `json:"active"`
	Value     json.RawMessage `json:"value"`
	Since     time.Time       `json:"since,omitzero"`
	ChangedAt time.Time       `json:"changed_at,omitzero"`
	Cause     string          `json:"cause"`
	Revision  int64           `json:"revision"`
	SourceSeq int64           `json:"source_seq,omitempty" doc:"The event that caused the change (cause event)"`
}

// StateHistory is one page of a state's history, newest first.
type StateHistory struct {
	ChangeEvents bool                `json:"change_events" doc:"The state stores change events; when false there is no new history (older events may remain)"`
	Subject      string              `json:"subject"`
	Entries      []StateHistoryEntry `json:"entries"`
	Next         string              `json:"next,omitempty" doc:"Pass as cursor for the next (older) page; absent on the last"`
	Partial      bool                `json:"partial" doc:"The explorer's scan budget ended the page early; next continues the scan"`
}

type stateActionPath struct {
	ID       string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
	ActionID string `path:"action" pattern:"^[a-z0-9]{6,32}$"`
}

// targetPerm is the write permission a change to an action with this target needs besides states.write.
func targetPerm(target string) rbac.Permission {
	if target == states.TargetAlert {
		return rbac.AlertsWrite
	}
	return rbac.WebhooksWrite
}

// permCheck replaces rbac.Has in tests: no role holds alerts.write without webhooks.write or states.read without
// events.read, so the per-permission checks below cannot be told apart through roles.
var permCheck atomic.Pointer[func(roles []string, p rbac.Permission) bool]

func hasPerm(roles []string, p rbac.Permission) bool {
	if f := permCheck.Load(); f != nil {
		return (*f)(roles, p)
	}
	return rbac.Has(roles, p)
}

// requireTargets checks the target write permissions of an action change (webhooks.write, alerts.write).
func requireTargets(ctx context.Context, targets ...string) error {
	p := principalFrom(ctx)
	for _, t := range targets {
		if t == "" {
			continue
		}
		if p == nil || !hasPerm(p.User.Roles, targetPerm(t)) {
			return huma.Error403Forbidden("changing a " + t + " action also needs the " + string(targetPerm(t)) + " permission")
		}
	}
	return nil
}

func actionErr(d *Deps, op string, err error) error {
	if errors.Is(err, states.ErrActionNotFound) {
		return huma.Error404NotFound(err.Error())
	}
	return stateErr(d, op, err)
}

func registerStateActions(api huma.API, d *Deps) {
	tags := []string{"states"}
	huma.Register(api, huma.Operation{OperationID: "list-state-actions", Method: http.MethodGet, Path: "/states/{id}/actions",
		Summary: "List a state's actions", Tags: tags,
		Description: "The webhook and alert actions of a state with their counters (fired, suppressed, skipped, errors) and queued deliveries."},
		func(ctx context.Context, in *stateIDPath) (*struct{ Body StateActionsList }, error) {
			as, err := d.StateSvc.ListActions(ctx, in.ID)
			if err != nil {
				return nil, actionErr(d, "list-state-actions", err)
			}
			return &struct{ Body StateActionsList }{StateActionsList{Actions: as}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "create-state-action", Method: http.MethodPost, Path: "/states/{id}/actions",
		Summary: "Add an action to a state", Tags: tags, DefaultStatus: http.StatusCreated,
		Description: "Adds a webhook or alert action. Needs webhooks.write for a webhook action and alerts.write for an alert action, besides " +
			"states.write. The action fires only for changes from now on; a backfill never fires it, and changes older than 5 minutes when " +
			"processed (a backlog after downtime) are skipped. 422 for an invalid trigger, condition or target, 409 for a name in use."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Body StateActionBody
		}) (*struct{ Body states.Action }, error) {
			if err := requireTargets(ctx, in.Body.Target); err != nil {
				return nil, err
			}
			a, err := d.StateSvc.CreateAction(ctx, in.ID, in.Body.input(), d.actor(ctx))
			if err != nil {
				return nil, actionErr(d, "create-state-action", err)
			}
			return &struct{ Body states.Action }{*a}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "update-state-action", Method: http.MethodPut, Path: "/states/{id}/actions/{action}",
		Summary: "Replace a state action", Tags: tags,
		Description: "Replaces an action. Needs the write permission of both the current and the new target. Queued deliveries are kept; " +
			"disabling an alert action ends its firing alert without a notification."},
		func(ctx context.Context, in *struct {
			ID       string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			ActionID string `path:"action" pattern:"^[a-z0-9]{6,32}$"`
			Body     StateActionBody
		}) (*struct{ Body states.Action }, error) {
			cur, err := d.StateSvc.ActionTarget(ctx, in.ID, in.ActionID)
			if err != nil {
				return nil, actionErr(d, "update-state-action", err)
			}
			if err := requireTargets(ctx, cur, in.Body.Target); err != nil {
				return nil, err
			}
			a, err := d.StateSvc.UpdateAction(ctx, in.ID, in.ActionID, in.Body.input(), d.actor(ctx))
			if err != nil {
				return nil, actionErr(d, "update-state-action", err)
			}
			return &struct{ Body states.Action }{*a}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "delete-state-action", Method: http.MethodDelete, Path: "/states/{id}/actions/{action}",
		Summary: "Delete a state action", Tags: tags, DefaultStatus: http.StatusNoContent,
		Description: "Deletes an action and its queued deliveries. Needs the write permission of its target."},
		func(ctx context.Context, in *stateActionPath) (*struct{}, error) {
			cur, err := d.StateSvc.ActionTarget(ctx, in.ID, in.ActionID)
			if err != nil {
				return nil, actionErr(d, "delete-state-action", err)
			}
			if err := requireTargets(ctx, cur); err != nil {
				return nil, err
			}
			if err := d.StateSvc.DeleteAction(ctx, in.ID, in.ActionID, d.actor(ctx)); err != nil {
				return nil, actionErr(d, "delete-state-action", err)
			}
			return &struct{}{}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-state-history", Method: http.MethodGet, Path: "/states/{id}/history",
		Summary: "A state's past values", Tags: tags,
		Description: "The state's change events stored in EVENTS, newest first, within an optional stream time range, read under the explorer's " +
			"budgets (needs events.read too). Change events are coalesced to at most one per second, so intermediate values can be missing. " +
			"With change_events off nothing new is stored."},
		func(ctx context.Context, in *struct {
			ID        string    `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			StartTime time.Time `query:"start_time" doc:"Oldest stream time wanted (inclusive)"`
			EndTime   time.Time `query:"end_time" doc:"Newest stream time wanted (inclusive)"`
			Limit     int       `query:"limit" minimum:"1" maximum:"200" default:"50"`
			Cursor    string    `query:"cursor" doc:"From the previous page's next"`
		}) (*struct{ Body StateHistory }, error) {
			if p := principalFrom(ctx); p == nil || !hasPerm(p.User.Roles, rbac.EventsRead) {
				return nil, huma.Error403Forbidden("the state history also needs the events.read permission")
			}
			if !in.StartTime.IsZero() && !in.EndTime.IsZero() && in.StartTime.After(in.EndTime) {
				return nil, huma.Error422UnprocessableEntity("start_time is after end_time")
			}
			st, err := d.StateSvc.Get(ctx, in.ID)
			if err != nil {
				return nil, stateErr(d, "get-state-history", err)
			}
			if d.Query == nil {
				return nil, huma.Error503ServiceUnavailable("the event explorer is not running")
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 50
			}
			subject := states.ChangeSubjectPrefix + st.Name
			// Change documents carry the name only, so a deleted state's events would show under a new state of the same
			// name: nothing from before this state was created belongs to it.
			start := in.StartTime
			if start.Before(st.CreatedAt) {
				start = st.CreatedAt
			}
			if !in.EndTime.IsZero() && in.EndTime.Before(start) {
				return &struct{ Body StateHistory }{StateHistory{ChangeEvents: st.ChangeEvents, Subject: subject, Entries: []StateHistoryEntry{}}}, nil
			}
			res, err := d.Query.Run(ctx, query.Request{Stream: streams.Events, Subjects: []string{subject}, Dir: query.Backward,
				StartTime: start, EndTime: in.EndTime, Limit: limit, Cursor: in.Cursor})
			if err != nil {
				return nil, mapQueryErr(d, "get-state-history", err)
			}
			out := StateHistory{ChangeEvents: st.ChangeEvents, Subject: subject, Entries: []StateHistoryEntry{}, Next: res.Next, Partial: res.Partial}
			for _, m := range res.Messages {
				if m.Undecodable {
					continue
				}
				var doc states.ChangeDoc
				if json.Unmarshal(m.Data, &doc) != nil {
					continue
				}
				e := StateHistoryEntry{Seq: m.Seq, Time: m.Time, Active: doc.Active, Value: doc.Value, Since: doc.Since, ChangedAt: doc.ChangedAt,
					Cause: doc.Cause, Revision: doc.Revision, SourceSeq: doc.Seq,
					Verified: statesig.Verify(m.Subject, nats.Header(m.Headers), m.Data, d.StateKeys) == nil && doc.Name == st.Name}
				if len(e.Value) == 0 {
					e.Value = json.RawMessage("null")
				}
				out.Entries = append(out.Entries, e)
			}
			return &struct{ Body StateHistory }{out}, nil
		})
}
