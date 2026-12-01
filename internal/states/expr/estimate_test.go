package expr

import (
	"runtime"
	"strings"
	"testing"
)

func TestEstimateShape(t *testing.T) {
	if EstimateBytes("") != 0 {
		t.Fatal("empty source")
	}
	a := EstimateBytes("payload.a > 1")
	if a != EstimateBytes("payload.a > 1") || a <= EstimateBase {
		t.Fatalf("estimate %d not deterministic or too small", a)
	}
	// Literal-heavy sources are not over-counted: 2000 literal bytes cost a few KiB, not the 320 KiB of 160 B per byte.
	lit := EstimateBytes("text contains '" + strings.Repeat("a", 2000) + "'")
	if lit > 16<<10 {
		t.Fatalf("literal-heavy source estimated at %d bytes", lit)
	}
	// Node-heavy sources cost per node.
	many := EstimateBytes(strings.TrimSuffix(strings.Repeat("payload.a+", 60), "+") + " > 1")
	if many < 100<<10 || many > 200<<10 {
		t.Fatalf("node-heavy source estimated at %d bytes", many)
	}
	// A matches pattern is charged by its compiled size, not by its bytes: [a-z]{998} is 11 bytes of source.
	if re := EstimateBytes("text matches '[a-z]{998}'"); re < 40<<10 {
		t.Fatalf("regex-heavy source estimated at %d bytes", re)
	}
	// Character class tables are charged: \pL x300 holds 2.4 MiB of rune tables, 21 KiB of instructions.
	if cls := EstimateBytes("text matches `" + strings.Repeat("\\pL", 300) + "`"); cls < 2<<20 {
		t.Fatalf("class-heavy source estimated at %d bytes", cls)
	}
	// An unparseable source is still charged (by length).
	if EstimateBytes("1 +") <= EstimateBase {
		t.Fatal("unparseable source free")
	}
}

// TestEstimateCalibration compares the estimate with the heap a compiled program holds: it must not fall below it
// (by more than the measurement noise) and must not be wildly above it.
func TestEstimateCalibration(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("heap measurement: not under -short or -race")
	}
	cases := []string{
		"event.type == 'a.b' && payload.x > 3",
		"text contains '" + strings.Repeat("a", 2000) + "'",
		strings.TrimSuffix(strings.Repeat("(payload.a > 1) && ", 12), " && "),
		strings.TrimSuffix(strings.Repeat("(payload.a > 1) && ", 30), " && "),
		strings.TrimSuffix(strings.Repeat("len(payload.a) > 1 && ", 25), " && "),
		// matches: the compiled RE2 program dominates, not the literal's bytes.
		"text matches '[a-z]{998}'",
		"text matches '(a|b|c)[0-9]{200}x+'",
		strings.TrimSuffix(strings.Repeat("text matches '[a-f]{40}' || ", 12), " || "),
		strings.TrimSuffix(strings.Repeat("text matches '[0-9]{99}' && ", 8), " && "),
		// character class tables: one []rune per class, not per instruction.
		"text matches '" + strings.Repeat("\\\\pL", 300) + "'",
		"text matches '" + strings.Repeat("[\\\\pL\\\\pN\\\\pS]", 100) + "'",
		"text matches '(?i)[\\\\pL\\\\pN]{400}'",
	}
	for _, src := range cases {
		e := NewEvaluator()
		if _, err := e.Compile(KindWhere, src, Options{}); err != nil {
			t.Fatal(err)
		}
		const n = 100
		progs := make([]*Program, 0, n)
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		for range n {
			p, _ := e.Compile(KindWhere, src, Options{})
			progs = append(progs, p)
		}
		runtime.GC()
		runtime.ReadMemStats(&m1)
		got := (int64(m1.HeapAlloc) - int64(m0.HeapAlloc)) / n
		est := EstimateBytes(src)
		runtime.KeepAlive(progs)
		if est < got*9/10 || est > got*4 {
			t.Errorf("%.40q…: estimate %d, measured %d", src, est, got)
		}
	}
}
