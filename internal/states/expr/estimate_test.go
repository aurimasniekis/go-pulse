package expr

import (
	"regexp"
	"runtime"
	"strconv"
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
	// Anchored patterns are charged for their one-pass copy: every instruction holds its own copy of the table.
	plain := EstimateBytes("text matches `(?i)[\\pL\\pN\\pS]{100}`")
	anchored := EstimateBytes("text matches `^(?i)[\\pL\\pN\\pS]{100}$`")
	if anchored < 2<<20 || anchored < 10*plain {
		t.Fatalf("anchored class repeat estimated at %d bytes (unanchored %d)", anchored, plain)
	}
	// A case-folded literal is one rune array, its instructions slices of it: not quadratic in its length.
	if fold := EstimateBytes("text matches '(?i)" + strings.Repeat("k", 600) + "'"); fold > 200<<10 {
		t.Fatalf("case-folded literal estimated at %d bytes", fold)
	}
	// An unparseable source is still charged (by length).
	if EstimateBytes("1 +") <= EstimateBase {
		t.Fatal("unparseable source free")
	}
}

// TestMaxEstimate checks the inputs of MaxEstimateBytes: the instruction array of a pattern at MaxRegexInsts has at
// most maxInstCap slots, and an expression at the limits stays under it.
func TestMaxEstimate(t *testing.T) {
	p, err := analyzeRegex("^[a-z]{997}", MaxRegexRunes)
	if err != nil || p.insts != MaxRegexInsts || p.instCap > maxInstCap {
		t.Fatalf("profile %+v, err %v", p, err)
	}
	src := worstExpression()
	if err := Validate(KindValue, src, Options{}); err != nil {
		t.Fatal(err)
	}
	if est := EstimateBytes(src); est > MaxEstimateBytes {
		t.Fatalf("estimate %d over MaxEstimateBytes %d", est, MaxEstimateBytes)
	}
}

// worstExpression is an accepted expression near the limits: anchored class repeats up to MaxRegexRunes, then as many
// anchored patterns of about MaxRegexInsts instructions as the source holds.
func worstExpression() string {
	parts := []string{
		"''matches'^(?i)[\\\\pL\\\\pN\\\\pS]{100}$'",
		"''matches'^(?i)[\\\\pL\\\\pN\\\\pS]{100}$'",
	}
	for n := 0; ; n++ {
		next := "''matches'^a{996}$'"
		if n%2 == 1 {
			next = "''matches'^b{996}$'"
		}
		if len(strings.Join(append(parts, next), ","))+2 > MaxSourceBytes || len(parts) >= 60 {
			break
		}
		parts = append(parts, next)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// heapPerCopy compiles n copies of what build returns and gives the heap each holds after a GC.
func heapPerCopy(n int, build func() any) int64 {
	held := make([]any, 0, n)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	for range n {
		held = append(held, build())
	}
	runtime.GC()
	runtime.ReadMemStats(&m1)
	runtime.KeepAlive(held)
	return (int64(m1.HeapAlloc) - int64(m0.HeapAlloc)) / int64(n)
}

// copiesFor keeps a measurement near 64 MiB of heap.
func copiesFor(est int64) int { return int(max(2, min(100, (64<<20)/max(est, 1)))) }

// TestEstimateCalibration compares the estimate with the heap a compiled program holds. Ordinary expressions must not
// fall below it (by more than the measurement noise) and must not be wildly above it; adversarial ones (class
// repeats, one-pass copies, case folding, the worst expression) must be at least the heap: the estimate is an upper
// bound, and may exceed the heap by any factor there.
func TestEstimateCalibration(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("heap measurement: not under -short or -race")
	}
	ordinary := []string{
		"event.type == 'a.b' && payload.x > 3",
		"text contains '" + strings.Repeat("a", 2000) + "'",
		strings.TrimSuffix(strings.Repeat("(payload.a > 1) && ", 12), " && "),
		strings.TrimSuffix(strings.Repeat("(payload.a > 1) && ", 30), " && "),
		strings.TrimSuffix(strings.Repeat("len(payload.a) > 1 && ", 25), " && "),
		"text matches '[a-z]{998}'",
		"text matches '(a|b|c)[0-9]{200}x+'",
		strings.TrimSuffix(strings.Repeat("text matches '[a-f]{40}' || ", 12), " || "),
		strings.TrimSuffix(strings.Repeat("text matches '[0-9]{99}' && ", 8), " && "),
		"subject matches '^evt[.](car|bike)[.][a-z]+$'",
		"text matches '(?i)^[a-z0-9._%+-]+@[a-z0-9.-]+[.][a-z]{2,}$'",
	}
	adversarial := []string{
		"text matches '" + strings.Repeat("\\\\pL", 100) + "'",
		"text matches '" + strings.Repeat("[\\\\pL\\\\pN\\\\pS]", 100) + "'",
		"text matches '(?i)[\\\\pL\\\\pN]{400}'",
		// one-pass: an anchored pattern copies the table into every instruction (second and third review of PR 29).
		"text matches '^(?i)[\\\\pL\\\\pN\\\\pS]{100}$'",
		strings.TrimSuffix(strings.Repeat("text matches '^(?i)[\\\\pL\\\\pN\\\\pS]{100}$' || ", 3), " || "),
		"text matches '^\\\\pL{2,100}$'",
		"text matches '^[\\\\pL\\\\pN_-]{1,64}$'",
		"text matches '^[a-z]{990}$'",
		"text matches '^(?:a?){40}$'",
		// case folding: one literal array, sliced per instruction; anchored, folded to its orbit in the one-pass copy.
		"text matches '(?i)" + strings.Repeat("k", 600) + "'",
		"text matches '^(?i)" + strings.Repeat("k", 600) + "$'",
		worstExpression(),
	}
	measure := func(src string) (est, got int64) {
		est = EstimateBytes(src)
		e := NewEvaluator()
		if _, err := e.Compile(KindValue, src, Options{}); err != nil {
			t.Fatalf("%.60q: %v", src, err)
		}
		got = heapPerCopy(copiesFor(est), func() any {
			p, _ := e.Compile(KindValue, src, Options{})
			return p
		})
		return est, got
	}
	for _, src := range ordinary {
		est, got := measure(src)
		t.Logf("ordinary %.50q: estimate %d, heap %d (%.2f×)", src, est, got, float64(est)/float64(max(got, 1)))
		if est < got*9/10 || est > got*4 {
			t.Errorf("%.40q…: estimate %d, measured %d", src, est, got)
		}
	}
	for _, src := range adversarial {
		est, got := measure(src)
		t.Logf("adversarial %.50q: estimate %d, heap %d (%.2f×)", src, est, got, float64(est)/float64(max(got, 1)))
		if est < got {
			t.Errorf("%.60q…: estimate %d below the measured %d", src, est, got)
		}
	}
}

// TestRegexCompileCost: a pattern whose one-pass analysis is quadratic is refused before it is compiled, and the ones
// that are accepted compile within the transient allocation the limit stands for. The largest run of distinct optional
// runes under the cap compiles within 32 MB, and one more is refused.
func TestRegexCompileCost(t *testing.T) {
	const edge = 77 // onePassWork of ^ + edge optional runes + \pN$ is just under MaxOnePassWork; edge+1 is over it
	atEdge := "^" + optionalRunes(edge) + "\\pN$"
	if _, _, err := regexInsts(atEdge, 0, nil); err != nil {
		t.Fatalf("%d optional runes refused: %v", edge, err)
	}
	if got := compileAlloc(atEdge); got > 32<<20 {
		t.Errorf("%d optional runes: compile allocated %d bytes", edge, got)
	}
	overEdge := "^" + optionalRunes(edge+1) + "\\pN$"
	if _, _, err := regexInsts(overEdge, 0, nil); err == nil || !strings.Contains(err.Error(), "too costly") {
		t.Fatalf("%d optional runes: expected a compile cost refusal, got %v", edge+1, err)
	}
	bad := "^" + optionalRunes(400) + "\\pN$"
	if _, _, err := regexInsts(bad, 0, nil); err == nil || !strings.Contains(err.Error(), "too costly") {
		t.Fatalf("expected a compile cost refusal, got %v", err)
	}
	if err := checkPatterns("x matches "+strconv.Quote(bad), nil); err == nil {
		t.Fatal("checkPatterns accepted it")
	}
	good := []string{
		"^[\\pL\\pN_-]{1,64}$", "^\\pL{2,100}$", "^(?:\\pL\\pN?){1,50}$", "^[a-z]{997}",
		"^(?i:hello|world)+[0-9]{1,20}$", "^[a-z0-9._%+-]+@[a-z0-9.-]+\\.[a-z]{2,}$", "^" + alternation(100) + "$",
		"^" + optionalRunes(50) + "\\pN$", "^" + strings.Repeat("a?", 100) + "$",
	}
	for _, pat := range good {
		if _, _, err := regexInsts(pat, 0, nil); err != nil {
			t.Errorf("%.40q refused: %v", pat, err)
			continue
		}
		if got := compileAlloc(pat); got > 32<<20 {
			t.Errorf("%.40q: compile allocated %d bytes", pat, got)
		}
	}
	// Unbounded, the refused pattern allocates far more: the test shows what the limit guards against.
	if got := compileAlloc(bad); got < 128<<20 {
		t.Errorf("unbounded, the pattern of 400 optional runes allocated only %d bytes: the test no longer shows the cost", got)
	}
}

// optionalRunes is n distinct optional runes in a row, which one-pass analysis keeps apart.
func optionalRunes(n int) string {
	var sb strings.Builder
	for i := range n {
		sb.WriteString("\\x{" + strconv.FormatInt(int64(0x4e00+2*i), 16) + "}?")
	}
	return sb.String()
}

func compileAlloc(pat string) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	regexp.MustCompile(pat)
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// TestRegexBound checks the per-pattern bound against the heap of regexp.Compile alone, for patterns that stress
// each part of it: class tables (and their capacity left over by merging), one-pass copies, alternations whose one-pass
// rune sets merge, case folding and plain repeats.
func TestRegexBound(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("heap measurement: not under -short or -race")
	}
	patterns := []string{
		"[a-z]{998}", "^[a-z]{990}$", "^[0-9]{99}$", "\\pL+", "^\\d{4}-\\d{2}-\\d{2}$",
		strings.Repeat("\\pL", 100), "^(?i)" + strings.Repeat("\\pL", 60) + "$",
		"^[" + strings.Repeat("\\pL", 200) + "]$", // a class merged from 200 copies keeps their capacity
		"^(?i)[\\pL\\pN\\pS]{100}$", "^(?i)[\\pL\\pN\\pS]{1,100}$",
		"^(foo|bar|baz|qux|quux)$", "^(?:" + alternation(300) + ")$", "^(?:a?){400}$",
		"(?i)" + strings.Repeat("k", 600), "^(?i)" + strings.Repeat("k", 600) + "$", "^(?i)" + strings.Repeat("\\x{3b8}", 300) + "$",
		"^(.)(.)(.)(.)[^a]*$", "(?s)^.{500}$",
		strings.Repeat("a.", 498) + "a", "(?i)k" + strings.Repeat(".k", 300), strings.Repeat("a\\b", 330),
		"^" + strings.Repeat("a.", 498) + "a$", strings.Repeat("[ab]x", 300),
	}
	for _, pat := range patterns {
		p, err := analyzeRegex(pat, 1<<40)
		if err != nil {
			t.Fatal(pat, err)
		}
		est := p.bytes(len(pat))
		got := heapPerCopy(copiesFor(est), func() any { return regexp.MustCompile(pat) })
		if est < got {
			t.Errorf("%.50q: bound %d below the measured %d (%+v)", pat, est, got, p)
		}
	}
}

// alternation returns n alternatives with distinct first characters, so the one-pass merge keeps them all.
func alternation(n int) string {
	alts := make([]string, n)
	for i := range alts {
		alts[i] = string(rune(0x4e00+i)) + "x"
	}
	return strings.Join(alts, "|")
}
