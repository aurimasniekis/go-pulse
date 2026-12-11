package expr

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
)

// Bool evaluates a `set` or `clear` program.
func (e *Evaluator) Bool(p *Program, env *Env) (bool, error) {
	if p != nil && p.kind != KindSet && p.kind != KindClear {
		return false, fmt.Errorf("%s program used as set/clear", p.kind)
	}
	out, err := e.run(p, env)
	if err != nil {
		return false, err
	}
	b, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("%s: result is %T, not bool", p.kind, out)
	}
	return b, nil
}

// Condition evaluates an action's condition program (ADR-0054).
func (e *Evaluator) Condition(p *Program, env *ActionEnv) (bool, error) {
	if p != nil && p.kind != KindCondition {
		return false, fmt.Errorf("%s program used as condition", p.kind)
	}
	out, err := e.run(p, env)
	if err != nil {
		return false, err
	}
	b, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("%s: result is %T, not bool", p.kind, out)
	}
	return b, nil
}

// Value evaluates a `value` program and returns the result as JSON (ToJSON).
func (e *Evaluator) Value(p *Program, env *Env) ([]byte, error) {
	if p != nil && p.kind != KindValue {
		return nil, fmt.Errorf("%s program used as value", p.kind)
	}
	out, err := e.run(p, env)
	if err != nil {
		return nil, err
	}
	b, err := ToJSON(out)
	if err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	return b, nil
}

// Where evaluates a window `where` program.
func (e *Evaluator) Where(p *Program, ev *Event) (bool, error) {
	if p != nil && p.kind != KindWhere {
		return false, fmt.Errorf("%s program used as window where", p.kind)
	}
	out, err := e.run(p, ev)
	if err != nil {
		return false, err
	}
	b, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("%s: result is %T, not bool", p.kind, out)
	}
	return b, nil
}

// Number evaluates a window `value` program: the result must be an int or float and finite.
func (e *Evaluator) Number(p *Program, ev *Event) (float64, error) {
	if p != nil && p.kind != KindWindowValue {
		return 0, fmt.Errorf("%s program used as window value", p.kind)
	}
	out, err := e.run(p, ev)
	if err != nil {
		return 0, err
	}
	var f float64
	v := reflect.ValueOf(out)
	switch {
	case !v.IsValid():
		return 0, errors.New("window value: result is nil, not a number")
	case v.CanInt():
		f = float64(v.Int())
	case v.CanUint():
		f = float64(v.Uint())
	case v.CanFloat():
		f = v.Float()
	default:
		return 0, fmt.Errorf("window value: result is %T, not a number", out)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errors.New("window value: result is not finite")
	}
	return f, nil
}

// Key evaluates a window `key` program: the result must be a string of at most MaxKeyBytes.
func (e *Evaluator) Key(p *Program, ev *Event) (string, error) {
	if p != nil && p.kind != KindKey {
		return "", fmt.Errorf("%s program used as window key", p.kind)
	}
	out, err := e.run(p, ev)
	if err != nil {
		return "", err
	}
	s, ok := out.(string)
	if !ok {
		return "", fmt.Errorf("window key: result is %T, not a string", out)
	}
	if len(s) > MaxKeyBytes {
		return "", fmt.Errorf("window key: %d bytes, at most %d are allowed", len(s), MaxKeyBytes)
	}
	return s, nil
}

func (e *Evaluator) run(p *Program, env any) (any, error) {
	if p == nil {
		return nil, errors.New("no program")
	}
	if p.ev != e {
		return nil, errors.New("program was compiled by another evaluator")
	}
	e.expired, e.exhausted, e.used = false, false, 0
	e.start = time.Now()
	out, err := e.vm.Run(p.prog, env)
	took := time.Since(e.start)
	if took > SlowThreshold {
		e.slow(p.kind, took)
	}
	switch {
	case e.exhausted:
		metrics.StateEvalAborted.WithLabelValues("cost").Inc()
		return nil, fmt.Errorf("%s: %w (%d units)", p.kind, ErrCostBudget, e.budget)
	case e.expired:
		metrics.StateEvalAborted.WithLabelValues("deadline").Inc()
		e.logger().Warn("states: expression evaluation stopped by the deadline", "kind", p.kind.String(),
			"took", took, "cost", e.used)
		return nil, fmt.Errorf("%s: %w (over %s)", p.kind, ErrDeadline, e.limit)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.kind, err)
	}
	return out, nil
}

func (e *Evaluator) logger() *slog.Logger {
	if e.Log == nil {
		return slog.Default()
	}
	return e.Log
}

func (e *Evaluator) slow(kind Kind, took time.Duration) {
	e.logger().Warn("states: slow expression evaluation", "kind", kind.String(), "took", took)
	metrics.StateEvalSlow.Inc()
	if e.OnSlow != nil {
		e.OnSlow(kind, took)
	}
}
