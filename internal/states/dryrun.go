package states

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/states/expr"
)

// The dry run (design §7, POST /states/test) evaluates an unsaved definition against events in memory, with the engine's
// own evaluation code on a staging copy (the one a backfill uses): nothing is stored, published or audited.

// DryRunMaxEvents bounds the events of one dry run.
const DryRunMaxEvents = 20

const dryID = "dry-run"

// DryEvent is one event to evaluate. Subject, Seq and Time must be trusted: from the stored message
// (query.StoredMeta), or the caller's own sample.
type DryEvent struct {
	Seq     uint64
	Subject string
	Header  nats.Header
	Data    []byte
	Time    time.Time
}

// evalTrace records what the rules of the last event evaluated to.
type evalTrace struct{ clear, set *bool }

// WindowView is one window's aggregates at a point in time.
type WindowView struct {
	Name            string   `json:"name"`
	DurationSeconds int      `json:"duration_seconds"`
	Count           int64    `json:"count"`
	Sum             float64  `json:"sum"`
	Min             *float64 `json:"min"`
	Max             *float64 `json:"max"`
	Avg             *float64 `json:"avg"`
	Distinct        int64    `json:"distinct"`
	Partial         bool     `json:"partial"`
}

// Outcomes of one event in a dry run.
const (
	OutcomeNoMatch = "no_match" // the subject matches none of the filters: the event is not evaluated
	OutcomeError   = "error"
	OutcomeCleared = "cleared"
	OutcomeSet     = "set"
	OutcomeIgnored = "ignored" // neither clear nor set held
)

// DryStep is the result of one event.
type DryStep struct {
	Seq     uint64          `json:"seq,omitempty"`
	Subject string          `json:"subject"`
	Time    time.Time       `json:"time"`
	EventID string          `json:"event_id,omitempty"`
	Outcome string          `json:"outcome"`
	Clear   *bool           `json:"clear,omitempty"`
	Set     *bool           `json:"set,omitempty"`
	Active  bool            `json:"active"`
	Value   json.RawMessage `json:"value"`
	Changed bool            `json:"changed"`
	Error   string          `json:"error,omitempty"`
	Windows []WindowView    `json:"windows"`
}

// DryTick is the simulated decay tick at the end of a window: the time the newest event leaves it.
type DryTick struct {
	Window  string          `json:"window"`
	At      time.Time       `json:"at"`
	Active  bool            `json:"active"`
	Value   json.RawMessage `json:"value"`
	Changed bool            `json:"changed"`
	Error   string          `json:"error,omitempty"`
	Windows []WindowView    `json:"windows"`
}

// DryResult is a dry run.
type DryResult struct {
	Steps []DryStep `json:"steps"`
	Ticks []DryTick `json:"ticks"`
	// Truncated is set when the deadline ended the run before every event was evaluated.
	Truncated bool `json:"truncated"`
}

// Compiled is a validated definition: normalized, with every expression compiled once (sandbox, node, regex and
// program limits included). Create, Update (CreateCompiled, UpdateCompiled) and DryRun accept it, so a request compiles
// its definition a single time. It holds the engine of one dry run: DryRun runs once.
type Compiled struct {
	in   Input
	e    *Engine
	used bool
}

// Input returns the normalized definition.
func (c *Compiled) Input() Input { return c.in }

// Compile checks a definition like a create does and compiles its expressions, without storing anything: the admin API
// answers 422 with the compiler's message. A stored state with an expression that does not compile counts an
// evaluation error per event, so it is refused up front. The regular expressions of all the expressions share one
// budget (expr.MaxDefinitionWork), and compiling stops between expressions when ctx ends (ctx's error is returned).
func (in Input) Compile(ctx context.Context) (*Compiled, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	e := dryEngine(ctx, in)
	if err := e.defs[dryID].compileErr; err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, invalid("%v", err)
	}
	return &Compiled{in: in, e: e}, nil
}

// Validate is Compile without the result.
func (in Input) Validate() error {
	_, err := in.Compile(context.Background())
	return err
}

// dryEngine returns a staging engine holding the definition as one state, cleared at its initial value.
func dryEngine(ctx context.Context, in Input) *Engine {
	st := &State{ID: dryID, Name: in.Name, Filters: in.Filters, Set: in.Set, Clear: in.Clear, Value: in.Value, Initial: in.Initial,
		TTLSeconds: in.TTLSeconds, Windows: in.Windows, Enabled: true}
	e := &Engine{o: EngineOptions{Now: time.Now}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ev: expr.NewEvaluator(), staging: true, dry: true,
		caughtUp: true, defs: map[string]*stateDef{}, vals: map[string]*val{}, wins: map[string][]*window{}, dirty: map[string]bool{},
		changed: map[string]bool{}, trie: &subjectTrie{}}
	d := e.compileCtx(ctx, st)
	e.defs[st.ID] = d
	e.vals[st.ID] = &val{value: slices.Clone(d.initial)}
	for _, f := range in.Filters {
		e.trie.add(f, st.ID)
	}
	return e
}

func windowViews(e *Engine, id string, t int64) []WindowView {
	out := make([]WindowView, 0, len(e.wins[id]))
	for _, w := range e.wins[id] {
		out = append(out, viewOf(w, t))
	}
	return out
}

func viewOf(w *window, t int64) WindowView {
	v := w.view(t)
	out := WindowView{Name: w.def.name, DurationSeconds: int(w.def.durMs / 1000), Count: v.Count, Sum: v.Sum, Distinct: v.Distinct, Partial: v.Partial}
	for dst, src := range map[**float64]any{&out.Min: v.Min, &out.Max: v.Max, &out.Avg: v.Avg} {
		if f, ok := src.(float64); ok {
			*dst = &f
		}
	}
	return out
}

// DryRun compiles the definition (see Compile) and runs it against events (Compiled.DryRun).
func DryRun(ctx context.Context, in Input, events []DryEvent) (*DryResult, error) {
	if len(events) > DryRunMaxEvents {
		return nil, invalid("at most %d events can be tested", DryRunMaxEvents)
	}
	c, err := in.Compile(ctx)
	if err != nil {
		return nil, err
	}
	return c.DryRun(ctx, events)
}

// DryRun evaluates the (unsaved) definition against events, oldest first, from a cleared state at its initial value,
// and then simulates a decay tick at the end of each window. It stores nothing and counts no evaluation error metric.
// Events on the engine's own change-event subjects are never evaluated (§5.6). The run stops at ctx's deadline and
// says so. A Compiled runs once.
func (c *Compiled) DryRun(ctx context.Context, events []DryEvent) (*DryResult, error) {
	if len(events) > DryRunMaxEvents {
		return nil, invalid("at most %d events can be tested", DryRunMaxEvents)
	}
	if c.used {
		return nil, errors.New("states: a compiled definition runs once")
	}
	c.used = true
	e := c.e
	d, v := e.defs[dryID], e.vals[dryID]
	res := &DryResult{Steps: []DryStep{}, Ticks: []DryTick{}}
	var first, last int64
	for _, ev := range events {
		if ms := ev.Time.UnixMilli(); first == 0 || ms < first {
			first = ms
		}
	}
	for _, wd := range d.winDefs {
		e.wins[dryID] = append(e.wins[dryID], newWindow(wd, "", first)) // history starts at the first event
	}
	for _, ev := range events {
		if ctx.Err() != nil {
			res.Truncated = true
			break
		}
		ts := ev.Time.UnixMilli()
		step := DryStep{Seq: ev.Seq, Subject: ev.Subject, Time: ev.Time.UTC(), EventID: ev.Header.Get("Nats-Msg-Id"), Outcome: OutcomeNoMatch,
			Active: v.active, Value: json.RawMessage(v.value), Windows: windowViews(e, dryID, ts)}
		if strings.HasPrefix(ev.Subject, ChangeEventPrefix) || len(e.trie.match(ev.Subject)) == 0 {
			res.Steps = append(res.Steps, step)
			continue
		}
		last = max(last, ts)
		errs, rev := v.errors, v.revision
		e.trace = &evalTrace{}
		e.applyEventWith(dryID, newEnv(ev.Subject, ev.Header, ev.Data, ev.Time, ev.Seq), nil, true)
		step.Clear, step.Set = e.trace.clear, e.trace.set
		e.trace = nil
		switch {
		case v.errors > errs:
			step.Outcome, step.Error = OutcomeError, v.lastError
		case step.Clear != nil && *step.Clear:
			step.Outcome = OutcomeCleared
		case step.Set != nil && *step.Set:
			step.Outcome = OutcomeSet
		default:
			step.Outcome = OutcomeIgnored
		}
		step.Active, step.Value, step.Changed, step.Windows = v.active, json.RawMessage(v.value), v.revision != rev, windowViews(e, dryID, ts)
		res.Steps = append(res.Steps, step)
	}
	if len(events) == 0 || last == 0 || res.Truncated {
		return res, nil
	}
	// Ticks: time passes until the newest event leaves each window, shortest window first.
	wins := slices.Clone(d.winDefs)
	slices.SortFunc(wins, func(a, b *winDef) int { return int(a.durMs - b.durMs) })
	for _, wd := range wins {
		if ctx.Err() != nil {
			res.Truncated = true
			break
		}
		at := last + wd.durMs
		errs, rev := v.errors, v.revision
		e.pruneState(dryID, at)
		e.tick(dryID, at)
		t := DryTick{Window: wd.name, At: time.UnixMilli(at).UTC(), Active: v.active, Value: json.RawMessage(v.value), Changed: v.revision != rev,
			Windows: windowViews(e, dryID, at)}
		if v.errors > errs {
			t.Error = v.lastError
		}
		res.Ticks = append(res.Ticks, t)
	}
	return res, nil
}

// WindowInfo is a stored window's aggregates now, for the admin state document.
type WindowInfo struct {
	WindowView
	// CompleteFrom is the stream time from which the aggregates are complete; zero while a rebuild is pending.
	CompleteFrom time.Time `json:"complete_from,omitzero"`
	Overflow     int64     `json:"overflow"`
	// Live is false when the engine could not be asked: only the stored status is given, aggregates are zero.
	Live bool `json:"live"`
}

// WindowInfos returns the aggregates of a state's windows from the engine's memory (the committed value plus the
// pending event window), or just their stored status when the engine does not answer within two seconds.
func (s *Service) WindowInfos(ctx context.Context, st *State) []WindowInfo {
	if len(st.Windows) == 0 {
		return []WindowInfo{}
	}
	var out []WindowInfo
	if s.engine != nil {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		// The closure may still run after do gave up on ctx: it builds its own slice and we read it only when do
		// reports that the closure has finished.
		var live []WindowInfo
		if err := s.engine.do(cctx, false, func(context.Context) error {
			t := s.engine.nowMs()
			var l []WindowInfo
			for _, w := range s.engine.wins[st.ID] {
				l = append(l, WindowInfo{WindowView: viewOf(w, t), CompleteFrom: msTime(w.completeFrom), Overflow: w.overflow, Live: true})
			}
			live = l
			return nil
		}); err == nil && len(live) == len(st.Windows) {
			return live
		}
	}
	rows, _ := s.Windows(ctx, st.ID)
	byName := map[string]WindowStatus{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	for _, w := range st.Windows {
		r := byName[w.Name]
		out = append(out, WindowInfo{WindowView: WindowView{Name: w.Name, DurationSeconds: w.DurationSeconds, Partial: r.Pending()},
			CompleteFrom: msTime(r.CompleteFrom), Overflow: r.Overflow})
	}
	return out
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
