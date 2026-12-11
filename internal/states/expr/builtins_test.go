package expr

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/expr-lang/expr/builtin"
)

// TestBuiltinClassification fails when the library has a builtin that is neither allowed nor disabled by name in this
// test, or when an allowed builtin is missing from the table of the package documentation or from the adversarial
// tests: a library upgrade must be reviewed builtin by builtin.
func TestBuiltinClassification(t *testing.T) {
	doc, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	var table strings.Builder // the rows of the builtin table only, not the prose around it
	for _, line := range strings.Split(string(doc), "\n") {
		if strings.HasPrefix(line, "//\t|") {
			table.WriteString(line)
		}
	}
	knownDisabled := map[string]bool{"now": true, "repeat": true, "date": true, "timezone": true, "type": true}
	for _, f := range builtin.Builtins {
		switch {
		case allowedBuiltins[f.Name]:
			if !strings.Contains(table.String(), "`"+f.Name+"`") {
				t.Errorf("allowed builtin %s is not in the table of doc.go", f.Name)
			}
			if _, ok := builtinAttacks[f.Name]; !ok {
				t.Errorf("allowed builtin %s has no adversarial expression", f.Name)
			}
		case knownDisabled[f.Name]:
			if f.Name == "type" {
				continue // shadowed by the environment's type field: "string is not callable"
			}
			compileErr(t, KindValue, f.Name+"()", Options{}, "unknown name "+f.Name)
		default:
			t.Errorf("builtin %s is not classified: allow it (doc table, adversarial test) or list it as disabled", f.Name)
		}
	}
	for name := range allowedBuiltins {
		if _, ok := builtin.Index[name]; !ok {
			t.Errorf("allowlist names %s, which the library does not have", name)
		}
	}
	got := strings.Join(disabledBuiltins(), " ")
	for name := range knownDisabled {
		if !strings.Contains(got, name) {
			t.Errorf("%s is not disabled", name)
		}
	}
}

// attackEnv is the production worst case: a 64 KiB map payload (and its text), a 64 KiB numeric array as state.value.
func attackEnv() *Env {
	var mp strings.Builder
	mp.WriteString("{")
	for i := 0; mp.Len() < MaxPayloadBytes-20; i++ {
		if i > 0 {
			mp.WriteString(",")
		}
		fmt.Fprintf(&mp, "\"k%d\":%d", i, i)
	}
	mp.WriteString("}")
	ev := event("evt.a.b.c", []byte(mp.String()))
	ev.State.Value, _ = ParsePayload([]byte("[" + strings.Repeat("1,", 32000) + "1]"))
	ev.Headers = map[string]string{"p": cachedNeedle(16<<10, false), "q": cachedNeedle(16<<10, true), "s": strings.Repeat("a", MaxPayloadBytes-1)}
	return &Env{Event: ev}
}

// collidingNeedle is n bytes of "a" with six bytes changed so that its Rabin-Karp hash equals that of n bytes of "a"
// (strings.Index and friends fall back to it for long needles: h = h×16777619 + b, mod 2^32; LastIndex hashes from the
// end, so rev builds the needle for the reverse hash). Searching it in a long run of "a" verifies a candidate at every
// position, and every one differs only near the end: len(s) × len(needle) work. The six changed bytes sit in the last
// 100 bytes; their deltas are found by a meet in the middle over two triples.
func collidingNeedle(n int, rev bool) string {
	const prime = 16777619
	offs := [6]int{0, 20, 40, 60, 80, 99}
	var w [6]uint32 // the weight of each changed position in the hash
	for i, o := range offs {
		pos := n - 100 + o
		exp := n - 1 - pos // forward: the last byte has weight 1
		if rev {
			exp = pos // reverse: the first byte has weight 1
		}
		w[i] = 1
		for range exp {
			w[i] *= prime
		}
	}
	const span = 40               // deltas in [-span, span] except 0
	delta := func(k int) uint32 { // k in [0, 2×span)
		if k >= span {
			return uint32(k - span + 1)
		}
		return uint32(-(span - k))
	}
	left := make(map[uint32]uint32, 1<<19)
	for x := range 2 * span {
		for y := range 2 * span {
			for z := range 2 * span {
				h := delta(x)*w[0] + delta(y)*w[1] + delta(z)*w[2]
				left[h] = uint32(x<<16 | y<<8 | z)
			}
		}
	}
	b := []byte(strings.Repeat("a", n))
	for x := range 2 * span {
		for y := range 2 * span {
			for z := range 2 * span {
				h := delta(x)*w[3] + delta(y)*w[4] + delta(z)*w[5]
				l, ok := left[-h]
				if !ok {
					continue
				}
				ks := [6]int{int(l >> 16), int(l >> 8 & 0xff), int(l & 0xff), x, y, z}
				for i, k := range ks {
					b[n-100+offs[i]] = byte(int('a') + int(int32(delta(k))))
				}
				return string(b)
			}
		}
	}
	panic("no colliding needle")
}

var needleCache sync.Map // "n/rev" -> string

func cachedNeedle(n int, rev bool) string {
	key := fmt.Sprint(n, rev)
	if v, ok := needleCache.Load(key); ok {
		return v.(string)
	}
	v := collidingNeedle(n, rev)
	needleCache.Store(key, v)
	return v
}

// collisionAttacks are substring searches with the colliding needle, one per charged operation.
var collisionAttacks = map[string]string{
	"indexOf":       "count(1..40, indexOf(headers.s, headers.p) >= 0)",
	"lastIndexOf":   "count(1..40, lastIndexOf(headers.s, headers.q) >= 0)",
	"contains":      "count(1..40, headers.s contains headers.p)",
	"split":         "count(1..40, len(split(headers.s, headers.p)) > 0)",
	"splitAfter":    "count(1..40, len(splitAfter(headers.s, headers.p)) > 0)",
	"split -1":      "count(1..40, len(split(headers.s, headers.p, -1)) > 0)",
	"split 2":       "count(1..40, len(split(headers.s, headers.p, 2)) > 0)",
	"splitAfter -1": "count(1..40, len(splitAfter(headers.s, headers.p, -1)) > 0)",
	"replace":       "count(1..40, len(replace(headers.s, headers.p, 'x')) > 0)",
}

const n60k = "1..60000"

// builtinAttacks has, for every allowed builtin, one expression at the production limits (a 64 KiB payload, 60 000
// iterations) that must end by the cost budget or finish within 50 ms.
var builtinAttacks = map[string]string{
	"all":           "all(" + n60k + ", # > 0)",
	"none":          "none(" + n60k + ", # < 0)",
	"any":           "any(" + n60k + ", # < 0)",
	"one":           "one(" + n60k + ", # == 1)",
	"filter":        "len(filter(" + n60k + ", # % 2 == 0))",
	"map":           "len(map(" + n60k + ", # * 2))",
	"find":          "find(" + n60k + ", # < 0)",
	"findIndex":     "findIndex(" + n60k + ", # < 0)",
	"findLast":      "findLast(" + n60k + ", # < 0)",
	"findLastIndex": "findLastIndex(" + n60k + ", # < 0)",
	"count":         "count(" + n60k + ", # > 0)",
	"sum":           "count(1..250, sum(state.value) > 0)",
	"groupBy":       "len(groupBy(" + n60k + ", # % 9973))",
	"sortBy":        "count(1..250, len(sortBy(state.value, -#)) > 0)",
	"reduce":        "reduce(" + n60k + ", #acc + #, 0)",
	"len":           "count(" + n60k + ", len(text) > 0)",
	"abs":           "count(" + n60k + ", abs(-#) > 0)",
	"log2":          "count(" + n60k + ", log2(#) > 0)",
	"ceil":          "count(" + n60k + ", ceil(# / 3.0) > 0)",
	"floor":         "count(" + n60k + ", floor(# / 3.0) > 0)",
	"round":         "count(" + n60k + ", round(# / 3.0) > 0)",
	"int":           "count(" + n60k + ", int(string(#)) > 0)",
	"float":         "count(" + n60k + ", float(string(#)) > 0)",
	"string":        "count(1..250, len(string(payload)) > 0)",
	"max":           "count(1..250, max(state.value) > 0)",
	"min":           "count(1..250, min(state.value) > 0)",
	"mean":          "count(1..250, mean(state.value) > 0)",
	"median":        "count(1..250, median(state.value) > 0)",
	"trim":          "count(" + n60k + ", len(trim(text, 'k0123456789éèêë:,\"{}')) >= 0)",
	"trimPrefix":    "count(" + n60k + ", len(trimPrefix(text, '{\"k0')) > 0)",
	"trimSuffix":    "count(" + n60k + ", len(trimSuffix(text, '}')) > 0)",
	"upper":         "count(" + n60k + ", upper(text) == '')",
	"lower":         "count(" + n60k + ", lower(text) == '')",
	"split":         "count(" + n60k + ", len(split(text, '')) > 0)",
	"splitAfter":    "count(" + n60k + ", len(splitAfter(text, 'k')) > 0)",
	"replace":       "count(" + n60k + ", len(replace(text, '', text)) > 0)",
	"join":          "count(1..250, len(join(split(text, ''), ',')) > 0)",
	"indexOf":       "count(" + n60k + ", indexOf(text, 'zz') < 0)",
	"lastIndexOf":   "count(" + n60k + ", lastIndexOf(text, 'zz') < 0)",
	"hasPrefix":     "count(" + n60k + ", hasPrefix(text, 'zz'))",
	"hasSuffix":     "count(" + n60k + ", hasSuffix(text, 'zz'))",
	"toBase64":      "count(" + n60k + ", toBase64(text) == '')",
	"fromBase64":    "count(" + n60k + ", fromBase64(toBase64(text)) == '')",
	"toJSON":        "count(" + n60k + ", len(toJSON(payload)) > 0)",
	"fromJSON":      "count(" + n60k + ", len(fromJSON(text)) > 0)",
	"duration":      "count(" + n60k + ", duration('1h30m').Seconds() > 0)",
	"first":         "count(" + n60k + ", first(state.value) > 0)",
	"last":          "count(" + n60k + ", last(state.value) > 0)",
	"get":           "count(" + n60k + ", get(state.value, 3) > 0)",
	"take":          "count(1..250, len(take(state.value, 30000)) > 0)",
	"keys":          "count(1..250, len(keys(payload)) > 0)",
	"values":        "count(1..250, len(values(payload)) > 0)",
	"toPairs":       "count(1..250, len(toPairs(payload)) > 0)",
	"fromPairs":     "count(1..250, len(fromPairs(toPairs(payload))) > 0)",
	"merge":         "count(" + n60k + ", len(merge({}, {'a': 1})) > 0)",
	"reverse":       "count(1..250, len(reverse(state.value)) > 0)",
	"uniq":          "len(uniq(" + n60k + ")) + len(uniq(state.value)) + count(1..250, len(uniq(state.value)) > 0)",
	"concat":        "count(1..250, len(concat(state.value, state.value)) > 0)",
	"flatten":       "count(1..250, len(flatten([state.value, [state.value]])) > 0)",
	"sort":          "count(1..250, len(sort(state.value)) > 0)",
	"bitand":        "count(" + n60k + ", bitand(#, 255) > 0)",
	"bitor":         "count(" + n60k + ", bitor(#, 255) > 0)",
	"bitxor":        "count(" + n60k + ", bitxor(#, 255) > 0)",
	"bitnand":       "count(" + n60k + ", bitnand(#, 255) != 0)",
	"bitshl":        "count(" + n60k + ", bitshl(#, 3) > 0)",
	"bitshr":        "count(" + n60k + ", bitshr(#, 3) >= 0)",
	"bitushr":       "count(" + n60k + ", bitushr(#, 3) >= 0)",
	"bitnot":        "count(" + n60k + ", bitnot(#) != 0)",
}

// TestBuiltinsEndByBudget runs the adversarial expression of every allowed builtin with the deadline disabled: it must
// finish within the bound, and if it does not finish normally the cost budget (not the clock) must have stopped it.
func TestBuiltinsEndByBudget(t *testing.T) {
	e := newEval()
	e.limit = time.Hour
	env := attackEnv()
	attacks := maps.Clone(builtinAttacks)
	for name, src := range collisionAttacks {
		attacks["collision "+name] = src
	}
	for name, src := range attacks {
		p, err := e.Compile(KindSet, src, Options{})
		if err != nil {
			p, err = e.Compile(KindValue, src, Options{})
		}
		if err != nil {
			t.Errorf("%s: compile %q: %v", name, src, err)
			continue
		}
		start := time.Now()
		var runErr error
		if p.Kind() == KindSet {
			_, runErr = e.Bool(p, env)
		} else {
			_, runErr = e.Value(p, env)
		}
		took := time.Since(start)
		// Ending by the cost budget, the VM memory budget or a result cap is a deterministic stop; the deadline is not.
		if runErr != nil && !errors.Is(runErr, ErrCostBudget) && !strings.Contains(runErr.Error(), "memory budget exceeded") &&
			!strings.Contains(runErr.Error(), "result is larger than") {
			t.Errorf("%s: %q failed for another reason: %v", name, src, runErr)
		}
		if took > evalBound() {
			t.Errorf("%s: %q took %s, more than %s (budget stopped: %v)", name, src, took, evalBound(), runErr != nil)
		}
	}
}

// TestUniqKeys: values of different types never collapse into one element, equal numbers do.
func TestUniqKeys(t *testing.T) {
	e := newEval()
	env := &Env{Event: Event{Payload: map[string]any{"big": int64(1<<53 + 1), "f": float64(1 << 53), "nan": math.NaN()}}}
	for src, want := range map[string]string{
		"len(uniq(['NaN', payload.nan]))":                     "2",
		"len(uniq([payload.nan, payload.nan]))":               "1",
		"len(uniq([payload.f, 9007199254740993]))":            "2", // above 2^53 an integer is not the float next to it
		"len(uniq([9007199254740993, 9007199254740993]))":     "1",
		"len(uniq([duration('1s'), 1000000000]))":             "2",
		"len(uniq([duration('1s'), duration('1000ms')]))":     "1",
		"len(uniq([1, 1.0, 2.5, 2.5]))":                       "2",
		"len(uniq([true, 1, 'true', nil, 'nil', '', false]))": "7",
	} {
		got, err := e.Value(mustCompile(t, e, KindValue, src, Options{}), env)
		if err != nil || string(got) != want {
			t.Errorf("%s = %s (%v), want %s", src, got, err, want)
		}
	}
}

func TestUniqLinear(t *testing.T) {
	e := newEval()
	e.limit = time.Hour // the deadline is wall-clock; only the bound below is under test
	env := attackEnv()
	p := mustCompile(t, e, KindValue, "len(uniq(1..60000)) + len(uniq(state.value))", Options{})
	start := time.Now()
	if _, err := e.Value(p, env); err != nil && !errors.Is(err, ErrCostBudget) {
		t.Fatal(err)
	}
	if took := time.Since(start); took > evalBound() {
		t.Fatalf("uniq took %s", took)
	}
	// Semantics: first appearance order, numbers by value.
	p = mustCompile(t, e, KindValue, "uniq([3, 1, 3.0, 'a', 'a', nil, nil, true, true, 1])", Options{})
	got, err := e.Value(p, &Env{})
	if err != nil || string(got) != `[3,1,"a",null,true]` {
		t.Fatalf("%s %v", got, err)
	}
	bad := mustCompile(t, e, KindValue, "uniq([[1], [1]])", Options{})
	if _, err := e.Value(bad, &Env{}); err == nil {
		t.Fatal("array elements accepted")
	}
	// Charged linearly: ten times the input costs about ten times the units.
	cost := func(src string) uint64 {
		q := mustCompile(t, e, KindValue, src, Options{})
		if _, err := e.Value(q, &Env{}); err != nil {
			t.Fatal(err)
		}
		return e.used
	}
	a, b := cost("len(uniq(1..1000))"), cost("len(uniq(1..10000))")
	if b < 5*a || b > 15*a {
		t.Fatalf("uniq cost is not linear: %d units for 1000, %d for 10000", a, b)
	}
}

func TestFromJSONCaps(t *testing.T) {
	e := newEval()
	e.limit = time.Hour
	p := mustCompile(t, e, KindSet, "len(fromJSON(text)) >= 0", Options{})
	run := func(text string) error {
		_, err := e.Bool(p, &Env{Event: Event{Text: text}})
		return err
	}
	nest := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	if err := run(nest(MaxPayloadDepth)); err != nil {
		t.Fatalf("depth %d: %v", MaxPayloadDepth, err)
	}
	if err := run("[" + strings.Repeat("1,", (MaxPayloadBytes-3)/2) + "1]"); err != nil {
		t.Fatalf("at the size limit: %v", err)
	}
	for name, text := range map[string]string{
		"too deep":   nest(MaxPayloadDepth + 1),
		"very deep":  nest(30000),
		"too large":  "[" + strings.Repeat("1,", MaxPayloadBytes/2) + "1]",
		"huge nest":  strings.Repeat("{\"a\":", MaxPayloadBytes/6),
		"not a json": "{",
	} {
		if err := run(text); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestToJSONCompactAndCapped(t *testing.T) {
	e := newEval()
	p := mustCompile(t, e, KindValue, "toJSON({'b': [1, 2], 'a': {'c': 'x y'}})", Options{})
	b, err := e.Value(p, &Env{})
	if err != nil || string(b) != `"{\"a\":{\"c\":\"x y\"},\"b\":[1,2]}"` {
		t.Fatalf("%s %v", b, err)
	}
	// A result over the payload cap is an error.
	big := mustCompile(t, e, KindSet, "len(toJSON([text, text, text])) > 0", Options{})
	env := &Env{Event: Event{Text: strings.Repeat("a", MaxPayloadBytes/2)}}
	if _, err := e.Bool(big, env); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("over the cap: %v", err)
	}
	// It is charged by output size as well as by operand size.
	small := mustCompile(t, e, KindSet, "len(toJSON(text)) > 0", Options{})
	if _, err := e.Bool(small, &Env{Event: Event{Text: strings.Repeat("a", 30000)}}); err != nil {
		t.Fatal(err)
	}
	if want := uint64(30000 * weightOf("toJSON")); e.used < 2*want {
		t.Fatalf("used %d units, want at least %d (operand and output)", e.used, 2*want)
	}
	// Deeply nested input built in the expression.
	deep := strings.Repeat("[", 40) + "1" + strings.Repeat("]", 40)
	q := mustCompile(t, e, KindSet, "len(toJSON("+deep+")) > 0", Options{})
	if ok, err := e.Bool(q, &Env{}); err != nil || !ok {
		t.Fatalf("nested: %v %v", ok, err)
	}
}

func TestKeysValuesToPairsSorted(t *testing.T) {
	e := newEval()
	var mp strings.Builder
	mp.WriteString("{")
	for i := 0; i < 200; i++ {
		if i > 0 {
			mp.WriteString(",")
		}
		fmt.Fprintf(&mp, `"k%03d":%d`, (i*37)%200, i)
	}
	mp.WriteString("}")
	env := &Env{Event: event("evt.a.b.c", []byte(mp.String()))}
	for _, src := range []string{"keys(payload)", "values(payload)", "toPairs(payload)", "map(keys(headers), # + '=')"} {
		p := mustCompile(t, e, KindValue, src, Options{})
		first, err := e.Value(p, env)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		for i := range 50 {
			// A fresh decode gives a map with a different iteration order each time.
			env.Payload, _ = ParsePayload([]byte(mp.String()))
			got, err := e.Value(p, env)
			if err != nil || string(got) != string(first) {
				t.Fatalf("%s: run %d: %s %v, first %s", src, i, got, err, first)
			}
		}
	}
	p := mustCompile(t, e, KindValue, "concat(keys({'b': 1, 'a': 2, 'c': 3}), map(toPairs({'b': 1, 'a': 2}), #[0]))", Options{})
	if got, _ := e.Value(p, env); string(got) != `["a","b","c","a","b"]` {
		t.Fatalf("keys: %s", got)
	}
	p = mustCompile(t, e, KindValue, "values({'b': 1, 'a': 2, 'c': 3})", Options{})
	if got, _ := e.Value(p, env); string(got) != "[2,1,3]" {
		t.Fatalf("values: %s", got)
	}
}

func TestTrimCutset(t *testing.T) {
	compileErr(t, KindValue, "trim(text, subject)", Options{}, "cutset of trim must be a string literal")
	e := newEval()
	p := mustCompile(t, e, KindValue, "trim('  x  ') + trim('--x--', '-')", Options{})
	if got, err := e.Value(p, &Env{}); err != nil || string(got) != `"xx"` {
		t.Fatalf("%s %v", got, err)
	}
	// The cost grows with the length of the cutset: the same operand costs more units with a longer cutset.
	cost := func(cut string) uint64 {
		q := mustCompile(t, e, KindSet, "len(trim(text, '"+cut+"')) >= 0", Options{})
		if _, err := e.Bool(q, &Env{Event: Event{Text: strings.Repeat("a", 10000)}}); err != nil {
			t.Fatal(err)
		}
		return e.used
	}
	short, long := cost("a"), cost(strings.Repeat("é", 64)+"a")
	if long < 10*short {
		t.Fatalf("trim with a 129-byte cutset used %d units, with 1 byte %d", long, short)
	}
}

func TestReplaceBounded(t *testing.T) {
	e := newEval()
	p := mustCompile(t, e, KindSet, "len(replace(text, '', text)) > 0", Options{})
	start := time.Now()
	_, err := e.Bool(p, &Env{Event: Event{Text: strings.Repeat("a", MaxPayloadBytes)}})
	if err == nil || time.Since(start) > evalBound() {
		t.Fatalf("amplification: %v after %s", err, time.Since(start))
	}
	ok := mustCompile(t, e, KindValue, "replace('a-b-c', '-', '+')", Options{})
	if got, err := e.Value(ok, &Env{}); err != nil || string(got) != `"a+b+c"` {
		t.Fatalf("%s %v", got, err)
	}
}

// TestSiteBuiltinsTable checks the operator guide's builtin table (site/operators/states.md) against the code: every
// allowed builtin and Pulse function appears once with the right status, the replaced ones are marked changed, and
// every disabled builtin is listed as disabled.
func TestSiteBuiltinsTable(t *testing.T) {
	raw, err := os.ReadFile("../../../site/operators/states.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start, end := strings.Index(s, "<!-- builtins:start"), strings.Index(s, "<!-- builtins:end -->")
	if start < 0 || end < start {
		t.Fatal("no builtins table markers in site/operators/states.md")
	}
	status := map[string]string{}
	for _, line := range strings.Split(s[start:end], "\n") {
		cells := strings.Split(line, "|")
		if len(cells) < 4 || !strings.Contains(cells[1], "`") {
			continue
		}
		st := strings.TrimSpace(cells[2])
		for _, f := range strings.Fields(cells[1]) {
			name := strings.Trim(f, "`")
			if prev, dup := status[name]; dup {
				t.Errorf("%s listed twice (%s, %s)", name, prev, st)
			}
			status[name] = st
		}
	}
	replaced := map[string]bool{"uniq": true, "keys": true, "values": true, "toPairs": true, "toJSON": true, "fromJSON": true,
		"replace": true, "trim": true}
	pulse := map[string]bool{"merge": true, "omit": true}
	want := map[string]string{}
	for name := range allowedBuiltins {
		switch {
		case pulse[name]:
			want[name] = "Pulse"
		case replaced[name]:
			want[name] = "changed"
		default:
			want[name] = "allowed"
		}
	}
	want["omit"] = "Pulse"
	for _, name := range disabledBuiltins() {
		want[name] = "disabled"
	}
	for name, w := range want {
		if status[name] != w {
			t.Errorf("%s: %q in the site table, want %q", name, status[name], w)
		}
	}
	for name := range status {
		if _, ok := want[name]; !ok {
			t.Errorf("the site table lists %s, which is no builtin or Pulse function", name)
		}
	}
}
