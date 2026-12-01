package expr

import (
	"bytes"
	"flag"
	"math"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// evalBound is the time one evaluation may take: 50 ms (docs/design/states.md §5.3). The race detector slows
// every operation by roughly an order of magnitude, and a loaded CI runner adds more, so under -race the bound is only a
// generous backstop (2 s): the deterministic budget is what the tests assert, and the real 50 ms bound is checked by
// the non-race make test-cost gate. CI's fuzz run is without -race.
func evalBound() time.Duration {
	if raceEnabled {
		return 2 * time.Second
	}
	return 50 * time.Millisecond
}

// refNsPerUnit is the cost of the reference workload (a plain loop, see slowdown) on the reference node.
const refNsPerUnit = 0.7

// maxSlowdown caps the scaling of the bound for an instrumented fuzz run.
const maxSlowdown = 3.0

var (
	slowdownOnce  sync.Once
	slowdownValue float64
)

// fuzzing reports whether this process is fuzzing (go test -fuzz), as opposed to running the seed corpus or the
// plain tests: only a fuzzing process is instrumented for coverage.
func fuzzing() bool {
	fl := flag.Lookup("test.fuzz")
	return fl != nil && fl.Value.String() != ""
}

// slowdown is how many times slower than the reference node this process runs, from 1 to maxSlowdown. Only a fuzzing
// process is scaled (the race detector has its own wide bound); the plain tests and the seed corpus, which run
// make test-cost, always get 1, so a gap in the cost model cannot hide behind a slow machine. The fuzzer's coverage
// instrumentation and parallel workers slow every operation alike, so it measures the speed of a reference workload
// (count(1..60000, # > 0), a plain loop whose cost is one unit per step) in the same process and scales the 50 ms
// bound by it. A gap in the cost model (an operation that takes much longer per charged
// unit than the loop) still fails, because the operation is then slow relative to the reference.
func slowdown() float64 {
	slowdownOnce.Do(func() {
		slowdownValue = 1
		if raceEnabled || !fuzzing() {
			return // the race bound is already wide; a plain run is never scaled
		}
		e := newEval()
		e.budget, e.limit = math.MaxUint64/2, time.Hour
		p, err := e.Compile(KindValue, "count(1..60000, # > 0)", Options{})
		if err != nil {
			return
		}
		best := math.MaxFloat64
		for range 10 {
			start := time.Now()
			if _, err := e.Value(p, &Env{}); err != nil {
				return
			}
			best = min(best, float64(time.Since(start).Nanoseconds())/float64(e.used))
		}
		slowdownValue = min(maxSlowdown, max(1, best/refNsPerUnit))
	})
	return slowdownValue
}

// How FuzzEval builds the payload from its unit and repeat count.
const (
	wrapRaw    = 0
	wrapArray  = 1
	wrapNested = 2
)

var fuzzSeeds = []string{
	"true",
	"subject == 'evt.car.driving.started'",
	"count(1..20000, text matches '(a|b)*c')",
	"text matches '(?:ab|ba|aa|bb|abc|bca|cab){1,40}z'",
	"count(1..20000, payload == state.value)",
	"count(1..20000, replace(text, 'a', 'b') == '')",
	"count(1..60000, upper(text) == lower(text))",
	"all(1..250, all(1..250, lastIndexOf(text, 'zz') < 0))",
	"sortBy(split(text, ''), #)",
	"len(toJSON(payload)) + len(fromJSON(text) ?? '')",
	"reduce(1..60000, #acc + len(trim(text)), 0)",
	"map(1..250, map(1..250, toJSON(payload)))",
	"groupBy(1..30000, # % 97)",
	"payload == fromJSON(toJSON(payload))",
	"len(join(map(1..60000, text), ''))",
	"count(split(text, ''), # in split(text, ''))",
	"merge(payload ?? {}, payload ?? {})",
	"let s = state.value ?? {}; merge(s, {(subject): true})",
	"filter(values(payload ?? {}), type(#) == 'string' && # contains 'x')",
	"uniq(sort(split(text, 'a')))",
	"window.w.count + (window.w.avg ?? 0)",
	"flatten(map(1..200, map(1..200, [#, #])))",
	"text[0:100] + text[100:]",
	"findLast(1..60000, toBase64(text) == '')",
	"len(uniq(1..60000)) + len(uniq(state.value ?? []))",
	"count(1..60000, len(fromJSON(text) ?? '') > 0)",
	"len(toJSON(payload)) + len(toJSON([payload, payload]))",
	"count(1..250, len(keys(payload ?? {})) + len(values(payload ?? {})) + len(toPairs(payload ?? {})))",
	"count(1..60000, len(trim(text, 'k0123456789éèêë:,')) >= 0)",
	"count(1..60000, len(replace(text, '', text)) > 0)",
	"count(1..40, indexOf(headers.s, headers.p) >= 0)",
	"count(1..40, lastIndexOf(headers.s, headers.q) >= 0)",
	"count(1..40, headers.s contains headers.p)",
	"count(1..40, len(split(headers.s, headers.p, -1)) + len(split(headers.s, headers.p, 2)) + len(splitAfter(headers.s, headers.p, -1)) + len(split(headers.s, headers.q, -1)) > 0)",
	"count(1..40, len(split(headers.s, headers.p)) + len(replace(headers.s, headers.p, 'x')) > 0)",
	"count(1..60000, indexOf(text, text[:8000] + 'b' + text[8001:]) >= 0)",
	"count(1..60000, len(split(text, text[:16000] + 'z')) > 0)",
	"count(1..60000, text contains text[:16000] + 'z')",
	"count(1..250, len(sortBy(state.value ?? [], -#)) + len(concat(state.value ?? [], state.value ?? [])))",
}

// FuzzEval compiles adversarial expressions and evaluates them over adversarial payloads (up to MaxPayloadBytes),
// asserting that no evaluation takes longer than 50 ms. The wall-clock deadline is disabled, so the deterministic
// cost budget alone must keep the bound; a gap in the cost model (or a library change that loosens a limit) fails
// here. CI runs it for 30 s (make fuzz).
func FuzzEval(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s, []byte("a"), uint16(65535), uint8(wrapRaw))
		f.Add(s, []byte(`{"a":[1,2,{"b":"x"}],"c":"aaaa"}`), uint16(1), uint8(wrapRaw))
		f.Add(s, []byte(`[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[1]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]`), uint16(1), uint8(wrapRaw))
		f.Add(s, []byte(`{"k":"a"},`), uint16(6000), uint8(wrapRaw))
		f.Add(s, []byte("1,"), uint16(32000), uint8(wrapArray)) // a 64 KiB numeric array
		f.Add(s, []byte("["), uint16(33), uint8(wrapNested))    // nested one level past the depth cap
		f.Add(s, []byte("["), uint16(30000), uint8(wrapNested)) // deeply nested
	}
	e := newEval()
	e.limit = time.Hour
	needle, rneedle, haystack := cachedNeedle(16<<10, false), cachedNeedle(16<<10, true), strings.Repeat("a", MaxPayloadBytes-1) // see collidingNeedle
	opts := Options{Windows: []string{"w"}}
	f.Fuzz(func(t *testing.T, src string, unit []byte, times uint16, wrap uint8) {
		data := bytes.Repeat(unit, int(times))
		switch wrap {
		case wrapArray: // [unit×times 0]: a valid JSON array when unit is a comma-terminated element
			data = append(append([]byte("["), data...), '0', ']')
		case wrapNested: // unit×times 1 and as many closing brackets: nested times deep
			data = append(append(data, '1'), bytes.Repeat([]byte("]"), int(times))...)
		}
		if len(data) > MaxPayloadBytes {
			data = data[:MaxPayloadBytes]
		}
		ev := event("evt.fuzz.a.b", data)
		ev.State = StateValue{Active: true, Value: ev.Payload}
		ev.Headers = map[string]string{"p": needle, "q": rneedle, "s": haystack}
		env := &Env{Event: ev, Window: map[string]Window{"w": {Count: 1, Sum: 1}}}
		for _, kind := range []Kind{KindValue, KindSet, KindWhere, KindWindowValue, KindKey} {
			p, err := e.Compile(kind, src, opts)
			if err != nil {
				continue
			}
			// A run that misses the bound is repeated after a forced GC, and the input fails only if every run misses:
			// a pause or a busy machine is transient, while a real gap in the cost model (work the budget does not
			// charge) is deterministic and misses every time.
			bound := time.Duration(float64(evalBound()) * slowdown())
			best := time.Duration(1 << 62)
			for attempt := range 4 {
				if attempt > 0 {
					runtime.GC()
				}
				start := time.Now()
				switch kind {
				case KindValue:
					_, _ = e.Value(p, env)
				case KindSet:
					_, _ = e.Bool(p, env)
				case KindWhere:
					_, _ = e.Where(p, &env.Event)
				case KindWindowValue:
					_, _ = e.Number(p, &env.Event)
				case KindKey:
					_, _ = e.Key(p, &env.Event)
				}
				best = min(best, time.Since(start))
				if best <= bound {
					break
				}
			}
			if best > bound {
				t.Fatalf("%s %q over a %d-byte payload took %s, more than %s", kind, src, len(data), best, bound)
			}
		}
	})
}
