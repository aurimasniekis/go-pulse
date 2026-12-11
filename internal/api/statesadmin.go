package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// The admin States API (docs/design/states.md §7): definitions, reset, backfill and the dry run. The values themselves
// are the engine's; every write goes through states.Service, which commits through the engine and audits it.

// StateBody is a state definition to create or replace.
type StateBody struct {
	Name            string          `json:"name" doc:"1–4 dot-separated tokens of [a-z0-9_-]; the first token is never pulse"`
	Description     string          `json:"description,omitempty"`
	Filters         []string        `json:"filters" doc:"1 to 8 subject filters under evt. (never inside evt.pulse.state.)"`
	Set             string          `json:"set,omitempty" doc:"Expression (bool): the event sets the state. Empty means true"`
	Clear           string          `json:"clear,omitempty" doc:"Expression (bool): the event clears the state; clear wins over set. Empty: events never clear it"`
	Value           string          `json:"value,omitempty" doc:"Expression: the value while set. Empty means null"`
	Initial         json.RawMessage `json:"initial,omitempty" doc:"The value reported while the state is cleared (any JSON value; default null)"`
	TTLSeconds      int             `json:"ttl_seconds,omitempty" doc:"Clear the state this long after the event that set it; 0 for never"`
	Visibility      string          `json:"visibility,omitempty" enum:"protected,public" doc:"public needs PULSE_STATES_PUBLIC and recent authentication"`
	PublicTimes     bool            `json:"public_times,omitempty" doc:"Public responses include since, changed_at and expires_at"`
	Windows         []states.Window `json:"windows,omitempty" doc:"Up to 4 sliding aggregates the expressions can read"`
	Backfill        string          `json:"backfill,omitempty" enum:"last,replay,none" doc:"How history seeds the value on create and change (default last)"`
	BackfillSeconds int             `json:"backfill_seconds,omitempty" doc:"Replay range for backfill replay, 60 s to 7 d"`
	ChangeEvents    *bool           `json:"change_events,omitempty" doc:"Publish every change as evt.pulse.state.changed.<name> (default true)"`
	Enabled         *bool           `json:"enabled,omitempty" doc:"Evaluate the state (default true); a disabled state keeps its value"`
}

// StateUpdateBody replaces a definition if Version is the stored version.
type StateUpdateBody struct {
	StateBody
	Version int `json:"version" minimum:"1" doc:"The version you read; a different stored version answers 412"`
}

func (b StateBody) input() states.Input {
	on := func(p *bool) bool { return p == nil || *p }
	return states.Input{Name: b.Name, Description: b.Description, Filters: b.Filters, Set: b.Set, Clear: b.Clear, Value: b.Value,
		Initial: b.Initial, TTLSeconds: b.TTLSeconds, Visibility: b.Visibility, PublicTimes: b.PublicTimes, Windows: b.Windows,
		Backfill: b.Backfill, BackfillSeconds: b.BackfillSeconds, ChangeEvents: on(b.ChangeEvents), Enabled: on(b.Enabled)}
}

// AdminState is a state as the admin API returns it.
type AdminState struct {
	states.State
	// WindowStatus has the aggregates of the state's windows now (get-state only).
	WindowStatus []states.WindowInfo `json:"window_status,omitempty"`
}

// StateLimits are the configured limits and what is in use.
type StateLimits struct {
	States     int  `json:"states" doc:"States defined"`
	MaxStates  int  `json:"max_states" doc:"PULSE_STATES_MAX"`
	Windows    int  `json:"windows" doc:"Windows defined, in all states"`
	MaxWindows int  `json:"max_windows" doc:"PULSE_STATES_MAX_WINDOWS"`
	Public     bool `json:"public" doc:"PULSE_STATES_PUBLIC: public states may be created and are served without a token"`
}

// StatesPage is one page of states ordered by name.
type StatesPage struct {
	States []AdminState `json:"states"`
	Next   string       `json:"next,omitempty" doc:"Pass as cursor for the next page; absent on the last"`
	Limits StateLimits  `json:"limits"`
}

// StateTestEvent is a sample event for the dry run.
type StateTestEvent struct {
	Subject     string            `json:"subject" doc:"A concrete subject under evt."`
	Type        string            `json:"type,omitempty"`
	Source      string            `json:"source,omitempty"`
	ID          string            `json:"id,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	Headers     map[string]string `json:"headers,omitempty" doc:"Other headers (at most 32)"`
	Data        string            `json:"data,omitempty" doc:"The body as published: JSON text or plain text (at most 256 KiB)"`
	Time        time.Time         `json:"time,omitempty" doc:"Stream time of the event (default now)"`
}

// StateTestInput is a dry run of an unsaved definition.
type StateTestInput struct {
	Definition StateBody       `json:"definition"`
	Event      *StateTestEvent `json:"event,omitempty" doc:"Evaluate this sample. Without it the newest events matching the filters are read from EVENTS (needs events.read)"`
	Limit      int             `json:"limit,omitempty" minimum:"1" maximum:"20" doc:"Latest events to evaluate (default and maximum 20)"`
}

// StateTestResult is the outcome of a dry run: nothing was stored or published.
type StateTestResult struct {
	Source string `json:"source" enum:"sample,latest"`
	states.DryResult
	// ReadPartial is set when the explorer's budget ended the read of the latest events early.
	ReadPartial bool `json:"read_partial"`
}

const (
	maxTestData    = 256 << 10
	maxTestHeaders = 32
	statesDeadline = 3 * time.Second // the explorer's time budget
)

// StatesEngineHealth is what the States engine and its Prometheus metrics already measure. Counters count since
// pulsed started.
type StatesEngineHealth struct {
	Running           bool              `json:"running" doc:"The engine's loop is running"`
	CaughtUp          bool              `json:"caught_up" doc:"The engine has processed everything up to the stream's end"`
	Lag               uint64            `json:"lag_messages" doc:"Messages matching the engine's filters that it has not processed yet (pulse_state_lag_messages)"`
	Checkpoint        uint64            `json:"checkpoint_seq" doc:"Last committed stream sequence"`
	Processed         uint64            `json:"processed_seq" doc:"Last processed stream sequence (committed or pending)"`
	EngineTime        time.Time         `json:"engine_time,omitzero" doc:"The engine's clock: stream time of the newest processed event while it lags"`
	Backfills         int               `json:"backfills" doc:"Backfills pending or running"`
	WideCover         bool              `json:"wide_cover" doc:"The engine reads every event (its filters degenerated to evt.>)"`
	Cover             []string          `json:"cover" doc:"Subject filters of the engine's consumer"`
	States            map[string]int    `json:"states" doc:"States by visibility (protected, public)"`
	Evaluated         uint64            `json:"evaluated_total" doc:"Events evaluated (pulse_state_events_total)"`
	EvalErrors        uint64            `json:"eval_errors_total" doc:"Evaluations that failed (pulse_state_eval_errors_total)"`
	EvalSlow          uint64            `json:"eval_slow_total" doc:"Evaluations slower than 25 ms (pulse_state_eval_slow_total)"`
	EvalAborted       map[string]uint64 `json:"eval_aborted_total" doc:"Evaluations stopped by a limit, by reason (cost, deadline)"`
	MemoryBytes       int64             `json:"memory_bytes" doc:"Estimated bytes of definitions, programs and values"`
	WindowMemoryBytes int64             `json:"window_memory_bytes" doc:"Estimated bytes of window buckets and distinct keys"`
}

// engineStatus is what the health endpoint needs from the engine (*states.Engine).
type engineStatus interface {
	Status() states.Status
	Gauges() metrics.StatesGauges
}

var errNoStates = huma.Error503ServiceUnavailable("the states service is not running")

// dryGate bounds the dry runs in progress (their compile cost is the largest an unprivileged role can ask for). It is
// global, with no per-actor fairness: one caller sending dry runs back to back can hold both slots and others get the
// 429 until a slot frees (each run is bounded by statesDeadline, so the wait is short). Accepted for a single-operator
// system; TODO: give each actor at most one slot if dry runs ever contend in practice.
var dryGate = make(chan struct{}, 2)

// compileState compiles a definition inside the request deadline.
func compileState(ctx context.Context, def states.Input) (*states.Compiled, error) {
	ctx, cancel := context.WithTimeout(ctx, statesDeadline)
	defer cancel()
	return def.Compile(ctx)
}

func stateErr(d *Deps, op string, err error) error {
	switch {
	case errors.Is(err, states.ErrNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, states.ErrConflict), errors.Is(err, states.ErrBackfilling):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, states.ErrVersion):
		return preconditionErr(err.Error())
	case errors.Is(err, states.ErrInvalid):
		return huma.Error422UnprocessableEntity(err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return huma.Error503ServiceUnavailable("the request took too long; simplify the definition")
	case errors.Is(err, states.ErrNoEngine):
		return huma.Error503ServiceUnavailable(err.Error())
	default:
		return d.internalErr(op, err)
	}
}

// stateReauth requires recent authentication when the change makes a state's data public.
func (d *Deps) stateReauth(ctx context.Context, op string, needed bool) error {
	if !needed {
		return nil
	}
	if d.Users == nil {
		return huma.Error403Forbidden("re-authentication is not available")
	}
	if err := d.Users.RequireRecentAuth(principalFrom(ctx), false); err != nil {
		return d.authErr(op, err)
	}
	return nil
}

func (d *Deps) stateLimits(ctx context.Context) StateLimits {
	n, w, l, err := d.StateSvc.Usage(ctx)
	if err != nil {
		return StateLimits{}
	}
	return StateLimits{States: n, MaxStates: l.MaxStates, Windows: w, MaxWindows: l.MaxWindows, Public: l.Public}
}

type stateIDPath struct {
	ID string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
}

func registerStateAdmin(api huma.API, d *Deps) {
	tags := []string{"states"}
	api.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		if d.StateSvc == nil && len(ctx.Operation().Tags) > 0 && ctx.Operation().Tags[0] == "states" && ctx.Operation().OperationID != "list-state-keys" {
			_ = huma.WriteErr(api, ctx, errNoStates.GetStatus(), errNoStates.Error())
			return
		}
		next(ctx)
	})
	huma.Register(api, huma.Operation{OperationID: "list-states", Method: http.MethodGet, Path: "/states", Summary: "List states", Tags: tags,
		Description: "States ordered by name, one page at a time (default 100, at most 500), with their committed values and the configured limits."},
		func(ctx context.Context, in *struct {
			Cursor string `query:"cursor" doc:"From the previous page's next"`
			Limit  int    `query:"limit" minimum:"1" maximum:"500" default:"100"`
		}) (*struct{ Body StatesPage }, error) {
			after := ""
			if in.Cursor != "" {
				b, err := base64.RawURLEncoding.DecodeString(in.Cursor)
				if err != nil {
					return nil, huma.Error400BadRequest("invalid cursor")
				}
				after = string(b)
			}
			limit := in.Limit
			if limit <= 0 {
				limit = 100
			}
			rows, err := d.StateSvc.List(ctx, states.ListOptions{After: after, Limit: limit + 1})
			if err != nil {
				return nil, stateErr(d, "list-states", err)
			}
			page := StatesPage{States: []AdminState{}, Limits: d.stateLimits(ctx)}
			if len(rows) > limit {
				rows = rows[:limit]
				page.Next = base64.RawURLEncoding.EncodeToString([]byte(rows[limit-1].Name))
			}
			for _, st := range rows {
				page.States = append(page.States, AdminState{State: *st})
			}
			return &struct{ Body StatesPage }{page}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-states-engine", Method: http.MethodGet, Path: "/states/engine",
		Summary: "States engine health", Tags: tags,
		Description: "Lag, progress, evaluation counters (since pulsed started) and memory estimates of the States engine: what the " +
			"pulse_state_* metrics already report."},
		func(context.Context, *struct{}) (*struct{ Body StatesEngineHealth }, error) {
			e, ok := d.States.(engineStatus)
			if !ok || e == nil {
				return nil, errNoStates
			}
			st, g := e.Status(), e.Gauges()
			cover := st.Cover
			if cover == nil {
				cover = []string{}
			}
			return &struct{ Body StatesEngineHealth }{StatesEngineHealth{
				Running: st.Running, CaughtUp: st.CaughtUp, Lag: st.Lag, Checkpoint: st.Checkpoint, Processed: st.Processed,
				EngineTime: st.EngineTime, Backfills: st.Backfills, WideCover: st.Wide, Cover: cover, States: g.ByVisibility,
				Evaluated: uint64(metrics.Value(metrics.StateEvents)), EvalErrors: uint64(metrics.Value(metrics.StateEvalErrors)),
				EvalSlow: uint64(metrics.Value(metrics.StateEvalSlow)),
				EvalAborted: map[string]uint64{"cost": uint64(metrics.Value(metrics.StateEvalAborted.WithLabelValues("cost"))),
					"deadline": uint64(metrics.Value(metrics.StateEvalAborted.WithLabelValues("deadline")))},
				MemoryBytes: g.Memory, WindowMemoryBytes: g.WindowMemory}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "create-state", Method: http.MethodPost, Path: "/states", Summary: "Create a state", Tags: tags,
		DefaultStatus: http.StatusCreated,
		Description: "Creates a state, cleared at its initial value, and backfills it from history (unless backfill is none). " +
			"Creating a public state needs recent authentication. 422 carries the compiler's message for an invalid expression or limit; 409 means the name is taken."},
		func(ctx context.Context, in *struct{ Body StateBody }) (*struct{ Body AdminState }, error) {
			c, err := compileState(ctx, in.Body.input())
			if err != nil {
				return nil, stateErr(d, "create-state", err)
			}
			if err := d.stateReauth(ctx, "create-state", c.Input().Visibility == states.Public); err != nil {
				return nil, err
			}
			st, err := d.StateSvc.CreateCompiled(ctx, c, d.actor(ctx))
			if err != nil {
				return nil, stateErr(d, "create-state", err)
			}
			return &struct{ Body AdminState }{AdminState{State: *st}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-state", Method: http.MethodGet, Path: "/states/{id}", Summary: "Get a state", Tags: tags,
		Description: "The definition, the committed value with its source event and error counters, whether a backfill is pending or running " +
			"(backfilling, current.backfill_note) and the aggregates of each window with partial, complete_from and overflow."},
		func(ctx context.Context, in *stateIDPath) (*struct{ Body AdminState }, error) {
			st, err := d.StateSvc.Get(ctx, in.ID)
			if err != nil {
				return nil, stateErr(d, "get-state", err)
			}
			return &struct{ Body AdminState }{AdminState{State: *st, WindowStatus: d.StateSvc.WindowInfos(ctx, st)}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "update-state", Method: http.MethodPut, Path: "/states/{id}", Summary: "Replace a state's definition", Tags: tags,
		Description: "Replaces the definition if version is the stored one (412 otherwise). A change to what the value derives from re-derives it from history " +
			"per the backfill mode. Recent authentication is needed when the state is public after the edit (made public, or edited while it stays public) " +
			"and when its visibility changes."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Body StateUpdateBody
		}) (*struct{ Body AdminState }, error) {
			def := in.Body.input()
			def.Version = in.Body.Version
			c, err := compileState(ctx, def)
			if err != nil {
				return nil, stateErr(d, "update-state", err)
			}
			cur, err := d.StateSvc.Get(ctx, in.ID)
			if err != nil {
				return nil, stateErr(d, "update-state", err)
			}
			vis := def.Visibility
			if vis == "" {
				vis = states.Protected
			}
			if err := d.stateReauth(ctx, "update-state", vis == states.Public || vis != cur.Visibility); err != nil {
				return nil, err
			}
			st, err := d.StateSvc.UpdateCompiled(ctx, in.ID, c, d.actor(ctx))
			if err != nil {
				return nil, stateErr(d, "update-state", err)
			}
			return &struct{ Body AdminState }{AdminState{State: *st}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "delete-state", Method: http.MethodDelete, Path: "/states/{id}", Summary: "Delete a state", Tags: tags,
		DefaultStatus: http.StatusNoContent, Description: "Deletes the state with its value and windows. confirm must repeat its name."},
		func(ctx context.Context, in *struct {
			ID      string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Confirm string `query:"confirm" doc:"Must repeat the state's name"`
		}) (*struct{}, error) {
			cur, err := d.StateSvc.Get(ctx, in.ID)
			if err != nil {
				return nil, stateErr(d, "delete-state", err)
			}
			if in.Confirm != cur.Name {
				return nil, huma.Error400BadRequest("deleting a state is final: repeat its name in ?confirm=")
			}
			if err := d.StateSvc.Delete(ctx, in.ID, d.actor(ctx)); err != nil {
				return nil, stateErr(d, "delete-state", err)
			}
			return &struct{}{}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "reset-state", Method: http.MethodPost, Path: "/states/{id}/reset", Summary: "Reset a state to its initial value", Tags: tags,
		Description: "Clears the state now, through the engine's commit path (after it has caught up). 409 while the state is being backfilled."},
		func(ctx context.Context, in *stateIDPath) (*struct{ Body AdminState }, error) {
			st, err := d.StateSvc.Reset(ctx, in.ID, d.actor(ctx))
			if err != nil {
				return nil, stateErr(d, "reset-state", err)
			}
			return &struct{ Body AdminState }{AdminState{State: *st}}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "backfill-state", Method: http.MethodPost, Path: "/states/{id}/backfill", Summary: "Re-derive a state from history", Tags: tags,
		DefaultStatus: http.StatusAccepted,
		Description: "Records a backfill request; the engine runs it in the background (the state reads backfilling: true until it has finished) and keeps serving " +
			"the value it had. A disabled state is refused (422)."},
		func(ctx context.Context, in *stateIDPath) (*struct{ Body AdminState }, error) {
			st, err := d.StateSvc.Backfill(ctx, in.ID, d.actor(ctx))
			if err != nil {
				return nil, stateErr(d, "backfill-state", err)
			}
			return &struct{ Body AdminState }{AdminState{State: *st}}, nil
		})

	registerStateActions(api, d)

	huma.Register(api, huma.Operation{OperationID: "test-state", Method: http.MethodPost, Path: "/states/test", Summary: "Dry-run an unsaved definition", Tags: tags,
		Description: "Evaluates the definition in memory against a sample event, or against the newest events matching its filters (up to 20, read from EVENTS under " +
			"the explorer's budgets and shown only to callers who may read events), from a cleared state. Returns what clear, set and value evaluated to per event, " +
			"the windows after each event and a simulated tick when the newest event leaves each window. Nothing is stored, published or audited. 429 (with Retry-After) while two dry runs are already in progress."},
		func(ctx context.Context, in *struct{ Body StateTestInput }) (*struct{ Body StateTestResult }, error) {
			// The compile of an unsaved definition is the costly part and any role may ask for it: only a couple run at
			// once, and the deadline covers the compile, the read of the events and the run.
			select {
			case dryGate <- struct{}{}:
				defer func() { <-dryGate }()
			default:
				return nil, huma.ErrorWithHeaders(huma.Error429TooManyRequests("too many dry runs in progress; try again shortly"),
					http.Header{"Retry-After": []string{"1"}})
			}
			rctx, cancel := context.WithTimeout(ctx, statesDeadline)
			defer cancel()
			c, err := in.Body.Definition.input().Compile(rctx)
			if err != nil {
				return nil, stateErr(d, "test-state", err)
			}
			evs, source, partial, err := d.dryEvents(rctx, in.Body, c.Input())
			if err != nil {
				return nil, err
			}
			res, err := c.DryRun(rctx, evs)
			if err != nil {
				return nil, stateErr(d, "test-state", err)
			}
			return &struct{ Body StateTestResult }{StateTestResult{Source: source, DryResult: *res, ReadPartial: partial}}, nil
		})
}

// dryEvents returns the events of a dry run, oldest first: the sample, or the newest events matching the filters.
// Stored events are read with their stored subject, sequence and time (query.StoredMeta, inside the query engine) and
// only for callers who may read event payloads.
func (d *Deps) dryEvents(ctx context.Context, in StateTestInput, def states.Input) ([]states.DryEvent, string, bool, error) {
	if s := in.Event; s != nil {
		if err := envelope.ValidateSubject(s.Subject); err != nil {
			return nil, "", false, huma.Error422UnprocessableEntity("event subject: " + err.Error())
		}
		if len(s.Data) > maxTestData || len(s.Headers) > maxTestHeaders {
			return nil, "", false, huma.Error422UnprocessableEntity("the sample event is too large")
		}
		h := nats.Header{}
		for k, v := range s.Headers {
			h[k] = []string{v}
		}
		query.StripReadHeaders(h)
		for k, v := range map[string]string{envelope.HeaderType: s.Type, envelope.HeaderSource: s.Source, envelope.HeaderID: s.ID,
			envelope.HeaderContentType: s.ContentType} {
			if v != "" {
				h[k] = []string{v}
			}
		}
		at := s.Time
		if at.IsZero() {
			at = time.Now()
		}
		return []states.DryEvent{{Subject: s.Subject, Header: h, Data: []byte(s.Data), Time: at.UTC()}}, "sample", false, nil
	}
	if p := principalFrom(ctx); p == nil || !rbac.Has(p.User.Roles, rbac.EventsRead) {
		return nil, "", false, rbac.ErrForbidden
	}
	if d.Query == nil {
		return nil, "", false, huma.Error503ServiceUnavailable("the event explorer is not running")
	}
	limit := in.Limit
	if limit <= 0 || limit > states.DryRunMaxEvents {
		limit = states.DryRunMaxEvents
	}
	res, err := d.Query.Run(ctx, query.Request{Stream: streams.Events, Subjects: def.Filters, Dir: query.Backward, Limit: limit})
	if err != nil {
		return nil, "", false, mapQueryErr(d, "test-state", err)
	}
	evs := make([]states.DryEvent, 0, len(res.Messages))
	for i := len(res.Messages) - 1; i >= 0; i-- { // the query is newest first
		m := res.Messages[i]
		if m.Undecodable {
			continue // no headers or payload to evaluate
		}
		evs = append(evs, states.DryEvent{Seq: m.Seq, Subject: m.Subject, Header: nats.Header(m.Headers), Data: m.Data, Time: m.Time})
	}
	return evs, "latest", res.Partial, nil
}
