package expr

import (
	"bytes"
	"testing"
	"time"
)

// evalBound is the time one evaluation may take: 50 ms (docs/design/states.md §5.3). The race detector slows
// every operation by roughly an order of magnitude, so the bound is scaled under -race; CI's fuzz run is without it.
func evalBound() time.Duration {
	if raceEnabled {
		return 500 * time.Millisecond
	}
	return 50 * time.Millisecond
}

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
}

// FuzzEval compiles adversarial expressions and evaluates them over adversarial payloads (up to MaxPayloadBytes),
// asserting that no evaluation takes longer than 50 ms. The wall-clock deadline is disabled, so the deterministic
// cost budget alone must keep the bound; a gap in the cost model (or a library change that loosens a limit) fails
// here. CI runs it for 30 s (make fuzz).
func FuzzEval(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s, []byte("a"), uint16(65535))
		f.Add(s, []byte(`{"a":[1,2,{"b":"x"}],"c":"aaaa"}`), uint16(1))
		f.Add(s, []byte(`[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[1]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]`), uint16(1))
		f.Add(s, []byte(`{"k":"a"},`), uint16(6000))
	}
	e := newEval()
	e.limit = time.Hour
	opts := Options{Windows: []string{"w"}}
	f.Fuzz(func(t *testing.T, src string, unit []byte, times uint16) {
		data := bytes.Repeat(unit, int(times))
		if len(data) > MaxPayloadBytes {
			data = data[:MaxPayloadBytes]
		}
		ev := event("evt.fuzz.a.b", data)
		ev.State = StateValue{Active: true, Value: ev.Payload}
		env := &Env{Event: ev, Window: map[string]Window{"w": {Count: 1, Sum: 1}}}
		for _, kind := range []Kind{KindValue, KindSet, KindWhere, KindWindowValue, KindKey} {
			p, err := e.Compile(kind, src, opts)
			if err != nil {
				continue
			}
			// Take the best of three runs so that a GC pause or a busy machine does not fail the bound.
			best := time.Duration(1 << 62)
			for range 3 {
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
				if best <= evalBound() {
					break
				}
			}
			if best > evalBound() {
				t.Fatalf("%s %q over a %d-byte payload took %s, more than %s", kind, src, len(data), best, evalBound())
			}
		}
	})
}
