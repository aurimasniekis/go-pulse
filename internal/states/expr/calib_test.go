package expr

import (
	"math"
	"strings"
	"testing"
	"time"
)

// calibCases exercise the operations of the cost model over a 64 KiB text and a large payload. Each case completes
// (no budget), so the ratio of time to charged units shows how well the weights cover the operation.
var calibCases = []string{
	"count(1..40, text matches 'a+b')",
	"count(1..40, text matches '(a|b)*c')",
	"count(1..2, text[:8000] matches '(a?){100}a{100}')",
	"count(1..2, text[:8000] matches '[ab]{1,300}c')",
	"count(1..2, text[:8000] matches '(?:ab|ba|aa|bb|abc|bca|cab){1,40}z')",
	"count(1..20, text matches '(?i)(?:[a-z]+x)+z')",
	"count(1..20, text matches '([[:word:]]+[[:space:]]?)+z')",
	"count(1..40, replace(text, 'a', 'bc') == '')",
	"count(1..40, upper(text) == '')",
	"count(1..40, lower(text) == '')",
	"count(1..40, trim(text) == '')",
	"count(1..40, indexOf(text, 'zz') > 0)",
	"count(1..40, lastIndexOf(text, 'zzz') > 0)",
	"count(1..40, text contains 'zz')",
	"count(1..40, hasSuffix(text, 'zz'))",
	"count(1..40, len(split(text, 'a')) > 0)",
	"count(1..40, toBase64(text) == '')",
	"count(1..40, len(fromBase64(toBase64(text[:3000]))) > 0)",
	"count(1..40, fromJSON(headers.j) != nil)",
	"count(1..40, len(toJSON(payload)) > 0)",
	"count(1..40, payload == state.value)",
	"count(1..40, string(payload) != '')",
	"count(1..40, len(sort(payload.arr)) > 0)",
	"count(1..40, len(sortBy(payload.arr, -#)) > 0)",
	"count(1..40, len(uniq(payload.arr)) > 0)",
	"count(1..40, len(groupBy(payload.arr, # > 5)) > 0)",
	"count(1..40, 5.0 in payload.arr)",
	"count(1..40, text == headers.t)",
	"count(1..40, text < headers.t)",
	"count(1..40, len(merge(payload, payload)) > 0)",
	"count(1..40, len(keys(payload.m)) > 0)",
	"count(1..40, len(values(payload.m)) > 0)",
	"count(1..40, len(join(split(text[:4000], ''), '')) > 0)",
	"count(1..40, len(text + 'x') > 0)",
	"count(1..60000, # > 0)",
	"reduce(1..60000, #acc + #, 0)",
	"len(map(1..60000, # * 2))",
	"count(1..250, count(1..250, true) > 0)",
	"len(filter(1..60000, # % 3 == 0))",
}

// maxNsPerUnit is the calibration bound: CostBudget units at this rate take 50 ms. The reference node measures at most
// about 0.7 ns per unit, so the budget alone ends an evaluation after about 7 ms there, leaving room for slower
// machines and for the fuzzer's instrumentation (two to three times slower).
const maxNsPerUnit = 50e6 / CostBudget

func TestCostCalibration(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing calibration: not under -short or -race")
	}
	e := newEval()
	e.budget, e.limit = math.MaxUint64/2, time.Hour
	e.vm.MemoryBudget = 1 << 40
	var js strings.Builder
	js.WriteString(`{"arr":[`)
	for i := range 4000 {
		if i > 0 {
			js.WriteString(",")
		}
		js.WriteString("1234.5")
	}
	js.WriteString(`],"m":{`)
	for i := range 2000 {
		if i > 0 {
			js.WriteString(",")
		}
		js.WriteString(`"k` + strings.Repeat("x", i%10) + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + `":"vv"`)
	}
	js.WriteString("}}")
	p, _ := ParsePayload([]byte(js.String()))
	p2, _ := ParsePayload([]byte(js.String()))
	text := strings.Repeat("ab", MaxPayloadBytes/2)
	env := &Env{Event: Event{Text: text, Payload: p, State: StateValue{Value: p2},
		Headers: map[string]string{"t": strings.Clone(text), "j": js.String()}}}
	worst := 0.0
	for _, src := range calibCases {
		prog := mustCompile(t, e, KindValue, src, Options{})
		best := time.Duration(math.MaxInt64)
		for range 3 {
			start := time.Now()
			if _, err := e.Value(prog, env); err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			best = min(best, time.Since(start))
		}
		r := float64(best.Nanoseconds()) / float64(e.used)
		worst = max(worst, r)
		t.Logf("%-70s %12s %11d units %.3f ns/unit", src, best, e.used, r)
		if r > maxNsPerUnit {
			t.Errorf("%s: %.3f ns per unit, more than %.2f: raise its weight", src, r, maxNsPerUnit)
		}
	}
	t.Logf("worst %.3f ns/unit", worst)
}
