package states

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func budgetDef(name, set string) Input {
	in := def(name)
	in.Set = set
	return in
}

func TestProgramBudget(t *testing.T) {
	ctx := context.Background()
	big := "payload.a > 1 && payload.b > 2 && payload.c > 3" // a few KiB estimated
	per := programsBytes("true", "", "", nil)
	bigBytes := programsBytes(big, "", "", nil)
	if bigBytes <= 3*per {
		t.Fatalf("test sources too close: %d vs %d", bigBytes, per)
	}
	// Room for two big programs and a little more.
	s, _ := newSvc(t, Limits{MaxStates: 100, MaxWindows: 10, MaxProgramBytes: 2*bigBytes + per, Public: true})
	a, err := s.Create(ctx, budgetDef("a", big), admin)
	if err != nil {
		t.Fatalf("under budget: %v", err)
	}
	if _, err := s.Create(ctx, budgetDef("b", big), admin); err != nil {
		t.Fatalf("under budget: %v", err)
	}
	// The third does not fit: 422 (ErrInvalid) with a clear message naming the setting.
	_, err = s.Create(ctx, budgetDef("c", big), admin)
	if !errors.Is(err, ErrLimit) || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "PULSE_STATES_MAX_PROGRAM_BYTES") {
		t.Fatalf("over budget: %v", err)
	}
	// A small state still fits, a refused create left nothing behind.
	if _, err := s.Create(ctx, budgetDef("c", "true"), admin); err != nil {
		t.Fatalf("small state: %v", err)
	}
	if ns, _, _, _ := s.Usage(ctx); ns != 3 {
		t.Fatalf("states %d", ns)
	}
	// Update: growing beyond the budget is refused, shrinking and edits that do not grow are not.
	grow := budgetDef("a", big+" && payload.d > 4 && payload.e > 5 && payload.f > 6")
	grow.Version = a.Version
	if _, err := s.Update(ctx, a.ID, grow, admin); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "PULSE_STATES_MAX_PROGRAM_BYTES") {
		t.Fatalf("growing update: %v", err)
	}
	same := budgetDef("a", big)
	same.Version, same.Description = a.Version, "edited"
	a2, err := s.Update(ctx, a.ID, same, admin)
	if err != nil {
		t.Fatalf("update that does not grow: %v", err)
	}
	shrink := budgetDef("a", "true")
	shrink.Version = a2.Version
	if _, err := s.Update(ctx, a.ID, shrink, admin); err != nil {
		t.Fatalf("shrinking update: %v", err)
	}
	// Windows count: their expressions are programs too.
	w := budgetDef("w", "true")
	w.Windows = []Window{{Name: "x", DurationSeconds: 60, Where: big, Value: big, Key: "'k'"}}
	if _, err := s.Create(ctx, w, admin); !errors.Is(err, ErrLimit) {
		t.Fatalf("window programs: %v", err)
	}
}

func TestProgramBudgetLowered(t *testing.T) {
	ctx := context.Background()
	s, db := newSvc(t, defaults)
	for _, n := range []string{"a", "b"} {
		if _, err := s.Create(ctx, budgetDef(n, "payload.a > 1 && payload.b > 2"), admin); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if err := s.CheckLimits(ctx, log); err != nil || buf.Len() != 0 {
		t.Fatalf("warned within the limits: %v %q", err, buf.String())
	}
	low, err := New(db, Limits{MaxStates: 4096, MaxWindows: 1024, MaxProgramBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if err := low.CheckLimits(ctx, log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "PULSE_STATES_MAX_PROGRAM_BYTES") || !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("no warning on start: %q", buf.String())
	}
	// Nothing is deleted, an update that does not grow still works, creating does not.
	if ns, _, _, _ := low.Usage(ctx); ns != 2 {
		t.Fatalf("states %d", ns)
	}
	st, _ := low.GetByName(ctx, "a")
	in := budgetDef("a", "payload.a > 1 && payload.b > 2")
	in.Version, in.Description = st.Version, "still editable"
	if _, err := low.Update(ctx, st.ID, in, admin); err != nil {
		t.Fatalf("update below lowered budget: %v", err)
	}
	if _, err := low.Create(ctx, budgetDef("c", "true"), admin); !errors.Is(err, ErrLimit) {
		t.Fatalf("create over lowered budget: %v", err)
	}
}

func TestLimitsValidateProgramBytes(t *testing.T) {
	if (Limits{MaxStates: 1, MaxProgramBytes: -1}).Validate() == nil {
		t.Fatal("negative budget accepted")
	}
}
