package states

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
)

// edgePattern is an anchored pattern whose one-pass work is just under expr.MaxOnePassWork: accepted alone, costly in
// numbers.
func edgePattern() string {
	var sb strings.Builder
	sb.WriteString("^")
	for i := range 77 {
		sb.WriteString("\\x{" + strconv.FormatInt(int64(0x4e00+2*i), 16) + "}?")
	}
	sb.WriteString("\\pN$")
	return sb.String()
}

// costlyDefinition spreads n patterns of the edge size over the definition's expressions (set, clear, value and the
// where, value and key of up to four windows), each expression holding one.
func costlyDefinition(n int) Input {
	m := "type matches " + strconv.Quote(edgePattern())
	in := Input{Name: "cost.probe", Filters: []string{"evt.>"}, Set: m, Initial: []byte("null"), Enabled: true}
	exprs := []*string{&in.Clear, &in.Value}
	for i := range 4 {
		in.Windows = append(in.Windows, Window{Name: "w" + strconv.Itoa(i), DurationSeconds: 60})
	}
	for i := range in.Windows {
		exprs = append(exprs, &in.Windows[i].Where, &in.Windows[i].Key)
	}
	for _, p := range exprs {
		if n--; n > 0 {
			*p = m
		}
	}
	// A value expression must be a number or a string where the kind needs one.
	in.Value = ""
	for i := range in.Windows {
		in.Windows[i].Key = strings.Replace(in.Windows[i].Key, m, "type matches "+strconv.Quote(edgePattern())+" ? 'a' : 'b'", 1)
	}
	return in
}

// A definition's regular expressions share one compile budget: spread over many expressions they are refused, before
// anything is compiled, before more than two of them are compiled (about 75 MB each under the race detector; unbounded, the 15 patterns allocate
// gigabytes and take seconds).
func TestDefinitionRegexBudget(t *testing.T) {
	one := costlyDefinition(1)
	if err := one.Validate(); err != nil {
		t.Fatalf("one edge pattern: %v", err)
	}
	over := costlyDefinition(15)
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	start := time.Now()
	err := over.Validate()
	took := time.Since(start)
	runtime.ReadMemStats(&b)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "together") {
		t.Fatalf("15 edge patterns: %v", err)
	}
	if got := b.TotalAlloc - a.TotalAlloc; got > 250<<20 {
		t.Errorf("refusing the definition allocated %d bytes", got)
	}
	if took > 2*time.Second {
		t.Errorf("refusing the definition took %v", took)
	}
	// Ordinary definitions are far below the budget.
	ord := Input{Name: "ok.def", Filters: []string{"evt.>"}, Set: "type matches '^car\\\\.[a-z]+$' && source matches '^[a-z0-9.-]+$'", Initial: []byte("null"),
		Windows: []Window{{Name: "w", DurationSeconds: 60, Where: "type matches '^[\\\\pL\\\\pN_-]{1,64}$'"}}, Enabled: true}
	if err := ord.Validate(); err != nil {
		t.Fatalf("ordinary definition: %v", err)
	}
}

// Create and Update compile too, so no caller can store a definition that exceeds the limits.
func TestServiceCompiles(t *testing.T) {
	s, _ := newSvc(t, Limits{MaxStates: 10, MaxWindows: 10, Public: true})
	ctx := context.Background()
	bad := costlyDefinition(15)
	if _, err := s.Create(ctx, bad, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create over the regex budget: %v", err)
	}
	broken := Input{Name: "broken.set", Filters: []string{"evt.>"}, Set: "nope(", Enabled: true}
	if _, err := s.Create(ctx, broken, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create with an expression that does not compile: %v", err)
	}
	st, err := s.Create(ctx, Input{Name: "fine.one", Filters: []string{"evt.>"}, Enabled: true}, admin)
	if err != nil {
		t.Fatal(err)
	}
	up := bad
	up.Name, up.Version = "fine.one", st.Version
	if _, err := s.Update(ctx, st.ID, up, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update over the regex budget: %v", err)
	}
	up = broken
	up.Name, up.Version = "fine.one", st.Version
	if _, err := s.Update(ctx, st.ID, up, admin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update with an expression that does not compile: %v", err)
	}
	if n, _, _, _ := s.Usage(ctx); n != 1 {
		t.Fatalf("%d states stored, want 1", n)
	}
}

// The compile stops between expressions when the context ends.
func TestCompileStopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	in := Input{Name: "ctx.stop", Filters: []string{"evt.>"}, Set: "true", Enabled: true}
	if _, err := in.Compile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("compile with a cancelled context: %v", err)
	}
	if _, err := in.Compile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A dry run counts no evaluation errors in the production metric; a compiled definition runs once.
func evalErrors(t *testing.T) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.StateEvalErrors.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestDryRunNoMetric(t *testing.T) {
	in := Input{Name: "m.t", Filters: []string{"evt.>"}, Set: "int(payload.n) > 0", Initial: []byte("null"), Enabled: true}
	ev := dryEv(1, "evt.a.b", "x", time.Now())
	ev.Data = []byte(`{"n":"abc"}`)
	before := evalErrors(t)
	c, err := in.Compile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.DryRun(context.Background(), []DryEvent{ev, ev, ev})
	if err != nil || res.Steps[0].Outcome != OutcomeError {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if got := evalErrors(t); got != before {
		t.Fatalf("pulse_state_eval_errors_total moved from %v to %v", before, got)
	}
	if _, err := c.DryRun(context.Background(), nil); err == nil {
		t.Fatal("a compiled definition ran twice")
	}
}
