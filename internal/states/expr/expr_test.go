package expr

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newEval returns an evaluator whose slow-evaluation warnings are discarded.
func newEval() *Evaluator {
	e := NewEvaluator()
	e.Log = slog.New(slog.DiscardHandler)
	return e
}

func mustCompile(t *testing.T, e *Evaluator, kind Kind, src string, opts Options) *Program {
	t.Helper()
	p, err := e.Compile(kind, src, opts)
	if err != nil {
		t.Fatalf("compile %s %q: %v", kind, src, err)
	}
	return p
}

func compileErr(t *testing.T, kind Kind, src string, opts Options, want string) {
	t.Helper()
	err := Validate(kind, src, opts)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("compile %s %q: err = %v, want it to contain %q", kind, src, err, want)
	}
}

func event(subject string, payload []byte) Event {
	p, text := ParsePayload(payload)
	return Event{
		Subject: subject, Tokens: strings.Split(subject, "."), Payload: p, Text: text, Size: int64(len(payload)),
		Time: time.Unix(1_700_000_000, 0).UTC(), Seq: 42, Trigger: TriggerEvent,
		Headers: map[string]string{"ce-type": "x.v1"}, Type: "x.v1",
	}
}

func TestEmptyAndUnknownKind(t *testing.T) {
	if err := Validate(KindSet, "", Options{}); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty: %v", err)
	}
	if err := Validate(Kind(99), "true", Options{}); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestLimitSourceLength(t *testing.T) {
	src := func(n int) string { return "'" + strings.Repeat("a", n-8) + "' != ''" }
	if len(src(MaxSourceBytes)) != MaxSourceBytes {
		t.Fatal("bad helper")
	}
	// The literal alone exceeds the node and memory limits in no way, so only the length decides.
	if err := Validate(KindSet, src(MaxSourceBytes), Options{}); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	compileErr(t, KindSet, src(MaxSourceBytes+1), Options{}, "at most 2048")
	compileErr(t, KindSet, "'\xff' == \"\xff\"", Options{}, "")
}

func TestLimitMaxNodes(t *testing.T) {
	sum := func(terms int) string { return strings.TrimSuffix(strings.Repeat("1 + ", terms), " + ") }
	// n terms are 2n-1 nodes.
	if err := Validate(KindValue, sum(128), Options{}); err != nil {
		t.Fatalf("255 nodes: %v", err)
	}
	compileErr(t, KindValue, sum(129), Options{}, "maximum allowed nodes")
}

func TestLimitMemoryBudget(t *testing.T) {
	e := newEval()
	e.budget, e.limit = 1<<62, time.Minute // only the memory budget may stop these runs
	env := &Env{Event: event("evt.a.b.c", nil)}
	ok := mustCompile(t, e, KindValue, "len(1..60000)", Options{})
	if got, err := e.Value(ok, env); err != nil || string(got) != "60000" {
		t.Fatalf("under the budget: %s %v", got, err)
	}
	// 70 000 is far below the library default (1 000 000), so this fails only because of MemoryBudget.
	over := mustCompile(t, e, KindValue, "len(1..70000)", Options{})
	if _, err := e.Value(over, env); err == nil || !strings.Contains(err.Error(), "memory budget exceeded") {
		t.Fatalf("over the budget: %v", err)
	}
	// Nested loops share the budget.
	nested := mustCompile(t, e, KindValue, "count(1..300, count(1..300, # > 0) > 0)", Options{})
	if _, err := e.Value(nested, env); err == nil || !strings.Contains(err.Error(), "memory budget exceeded") {
		t.Fatalf("nested: %v", err)
	}
}

func TestResultTypes(t *testing.T) {
	for _, k := range []Kind{KindSet, KindClear, KindWhere} {
		compileErr(t, k, "'yes'", Options{}, "expected bool")
		if err := Validate(k, "subject == 'x'", Options{}); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	compileErr(t, KindWindowValue, "'1'", Options{}, "must return a number")
	compileErr(t, KindKey, "1", Options{}, "must return a string")

	e := newEval()
	ev := event("evt.a.b.c", []byte(`{"n": "x", "w": 2.5, "i": 3, "k": "`+strings.Repeat("k", 65)+`"}`))
	env := &Env{Event: ev}
	// set/clear on an untyped result: the runtime check of AsBool.
	if _, err := e.Bool(mustCompile(t, e, KindSet, "payload.n", Options{}), env); err == nil {
		t.Fatal("non-bool set accepted")
	}
	num := func(src string) (float64, error) {
		return e.Number(mustCompile(t, e, KindWindowValue, src, Options{}), &ev)
	}
	if f, err := num("payload.w"); err != nil || f != 2.5 {
		t.Fatalf("float: %v %v", f, err)
	}
	if f, err := num("size"); err != nil || f != float64(ev.Size) {
		t.Fatalf("int: %v %v", f, err)
	}
	for _, bad := range []string{"payload.n", "payload.missing", "payload.w / 0", "-payload.w / 0"} {
		if _, err := num(bad); err == nil {
			t.Fatalf("window value %q accepted", bad)
		}
	}
	key := func(src string) (string, error) { return e.Key(mustCompile(t, e, KindKey, src, Options{}), &ev) }
	if k, err := key("payload.n"); err != nil || k != "x" {
		t.Fatalf("key: %q %v", k, err)
	}
	if _, err := key("payload.k"); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("65-byte key: %v", err)
	}
	if k, err := key("payload.k[:64]"); err != nil || len(k) != 64 {
		t.Fatalf("64-byte key: %d %v", len(k), err)
	}
	if _, err := key("payload.w"); err == nil {
		t.Fatal("number key accepted")
	}
	// A program runs only as its own kind.
	if _, err := e.Bool(mustCompile(t, e, KindValue, "true", Options{}), env); err == nil {
		t.Fatal("value program ran as set")
	}
	if _, err := e.Where(mustCompile(t, e, KindSet, "true", Options{}), &ev); err == nil {
		t.Fatal("set program ran as where")
	}
}

func TestDisabledBuiltins(t *testing.T) {
	compileErr(t, KindValue, "now()", Options{}, "unknown name now")
	compileErr(t, KindValue, "repeat('a', 3)", Options{}, "unknown name repeat")
	compileErr(t, KindValue, "now().Year()", Options{}, "unknown name now")
	// Other time builtins remain: they are deterministic.
	if err := Validate(KindValue, "date('2026-01-02') < time && duration('1h') > duration('1m')", Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestLiteralRegexOnly(t *testing.T) {
	e := newEval()
	ev := event("evt.car.driving.started", nil)
	p := mustCompile(t, e, KindSet, "subject matches '^evt[.]car[.][a-z]+[.]started$'", Options{})
	if ok, err := e.Bool(p, &Env{Event: ev}); err != nil || !ok {
		t.Fatalf("literal regex: %v %v", ok, err)
	}
	compileErr(t, KindSet, "subject matches text", Options{}, "string literal")
	compileErr(t, KindSet, "let p = 'a'; subject matches p", Options{}, "string literal")
	compileErr(t, KindSet, "subject matches ('a' + 'b')", Options{}, "string literal")
	compileErr(t, KindWhere, "any(tokens, # matches headers['x'])", Options{}, "string literal")
	compileErr(t, KindSet, "subject matches '('", Options{}, "missing closing")
}

func TestWindowReferences(t *testing.T) {
	opts := Options{Windows: []string{"opens"}}
	if err := Validate(KindValue, "window.opens.count + window['opens'].sum", opts); err != nil {
		t.Fatal(err)
	}
	compileErr(t, KindValue, "window.closes.count", opts, `unknown window "closes"`)
	compileErr(t, KindValue, "window.opens.nope", opts, "nope")
	// Window expressions have no window (no recursion).
	for _, k := range []Kind{KindWhere, KindWindowValue, KindKey} {
		compileErr(t, k, "window.opens.count > 0", opts, "unknown name window")
	}
	// The guard function is not callable.
	compileErr(t, KindSet, guardName+"()", Options{}, "reserved")
	compileErr(t, KindSet, costName+"(1, 1)", Options{}, "reserved")
}

func TestEnv(t *testing.T) {
	e := newEval()
	ce := time.Unix(1_699_999_999, 0).UTC()
	ev := event("evt.office.room.started", []byte(`{"space":"a","n":1}`))
	ev.Source, ev.ID, ev.ContentType, ev.CETime = "phone", "id-1", "application/json", ce
	ev.State = StateValue{Active: true, Value: map[string]any{"x": 1.0}, Since: ce}
	env := &Env{Event: ev, Window: map[string]Window{"w": {Count: 3, Sum: 6, Min: 1.0, Max: 3.0, Avg: 2.0,
		Distinct: 2, Partial: true, Duration: 10 * time.Minute}}}
	src := `{
		'subject': subject, 't3': tokens[3], 'type': type, 'source': source, 'id': id, 'h': headers['ce-type'],
		'ct': content_type, 'space': payload.space, 'text': text, 'size': size, 'time': time, 'ce': ce_time,
		'seq': seq, 'active': state.active, 'prev': state.value.x, 'since': state.since, 'trigger': trigger,
		'w': [window.w.count, window.w.sum, window.w.min, window.w.max, window.w.avg, window.w.distinct,
		      window.w.partial, window.w.duration.Seconds()]
	}`
	got, err := e.Value(mustCompile(t, e, KindValue, src, Options{Windows: []string{"w"}}), env)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"active":true,"ce":"2023-11-14T22:13:19Z","ct":"application/json","h":"x.v1","id":"id-1","prev":1,` +
		`"seq":42,"since":"2023-11-14T22:13:19Z","size":19,"source":"phone","space":"a",` +
		`"subject":"evt.office.room.started","t3":"started","text":"{\"space\":\"a\",\"n\":1}",` +
		`"time":"2023-11-14T22:13:20Z","trigger":"event","type":"x.v1","w":[3,6,1,3,2,2,true,600]}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	// A tick: zero event fields, nil ce_time and payload.
	tick := &Env{Event: Event{Time: ev.Time, Trigger: TriggerTick, State: ev.State}, Window: env.Window}
	got, err = e.Value(mustCompile(t, e, KindValue,
		"[trigger, subject, payload, ce_time, len(tokens), payload?.space ?? 'none', state.value.x]", Options{}), tick)
	if err != nil || string(got) != `["tick","",null,null,0,"none",1]` {
		t.Fatalf("tick: %s %v", got, err)
	}

	// Window expressions see the event, state and trigger.
	where := mustCompile(t, e, KindWhere, "trigger == 'event' && state.active && payload.n == 1", Options{})
	if ok, err := e.Where(where, &ev); err != nil || !ok {
		t.Fatalf("where: %v %v", ok, err)
	}
}

func TestMergeOmit(t *testing.T) {
	e := newEval()
	prev := map[string]any{"a": true}
	ev := event("evt.office.room.started", []byte(`{"space":"b"}`))
	ev.State = StateValue{Active: true, Value: prev}
	env := &Env{Event: ev}
	run := func(src string) (string, error) {
		b, err := e.Value(mustCompile(t, e, KindValue, src, Options{}), env)
		return string(b), err
	}
	if got, err := run("merge(state.value ?? {}, {(payload.space): true})"); err != nil || got != `{"a":true,"b":true}` {
		t.Fatalf("merge: %s %v", got, err)
	}
	if got, err := run("omit(state.value, 'a')"); err != nil || got != `{}` {
		t.Fatalf("omit: %s %v", got, err)
	}
	env.State.Value = nil // before the first set: merge treats nil as {}
	if got, err := run("merge(state.value, {'x': 1})"); err != nil || got != `{"x":1}` {
		t.Fatalf("merge nil: %s %v", got, err)
	}
	if len(prev) != 1 || prev["a"] != true {
		t.Fatalf("helpers modified their input: %v", prev)
	}
	// Typed signatures: merge takes exactly two maps, omit a map and a string key.
	compileErr(t, KindValue, "merge({'a': 1}, {'b': 2}, {'c': 3})", Options{}, "")
	compileErr(t, KindValue, "omit({'a': 1}, 1)", Options{}, "")
	compileErr(t, KindValue, "merge('a', {})", Options{}, "")
	if _, err := run("merge(payload.space, {})"); err == nil {
		t.Fatal("merge of a string accepted")
	}
	// Results are bounded.
	var big strings.Builder
	big.WriteString("{")
	for i := range MaxHelperKeys + 1 {
		if i > 0 {
			big.WriteString(",")
		}
		fmt.Fprintf(&big, `"k%d":1`, i)
	}
	big.WriteString("}")
	env.Payload, _ = ParsePayload([]byte(big.String()))
	for _, src := range []string{"merge(payload, {})", "merge({}, payload)", "omit(payload, 'k1')"} {
		if _, err := run(src); err == nil || !strings.Contains(err.Error(), "more than 1024 keys") {
			t.Fatalf("%s: %v", src, err)
		}
	}
	m := map[string]any{}
	for i := range MaxHelperKeys - 1 {
		m[fmt.Sprint(i)] = 1
	}
	env.Payload = m
	if _, err := e.Value(mustCompile(t, e, KindValue, "len(merge(payload, {'x': 1}))", Options{}), env); err != nil {
		t.Fatalf("1024 keys: %v", err)
	}
	// fromPairs builds a map with untyped keys, which the typed signature refuses.
	compileErr(t, KindValue, "merge({}, fromPairs([['a', 1]]))", Options{}, "cannot use")
	if _, err := helperOmit(map[string]int{"a": 1}, "a"); err != nil {
		t.Fatalf("omit of a typed map: %v", err)
	}
}

// adversarial expressions that run for seconds without the cost budget (measured on expr-lang v1.18.1).
var adversarial = []string{
	"count(1..20000, text matches '(a|b)*c') > 0",        // 35 s
	"count(1..20000, replace(text, 'a', 'b') == '') > 0", // 12 s
	"count(1..20000, upper(text) == '') > 0",             // 2 s
	"all(1..250, all(1..250, lastIndexOf(text, 'zz') < 0))",
	"count(1..20000, payload == state.value) > 0",
	"text matches '(?:ab|ba|aa|bb|abc|bca|cab){1,40}z'", // one scan of 64 KiB: about 0.4 s
}

func adversarialEnv() *Env {
	big := []byte(`{"a":"` + strings.Repeat("ab", MaxPayloadBytes/2-8) + `"}`)
	ev := event("evt.a.b.c", big)
	ev.Text = strings.Repeat("ab", MaxPayloadBytes/2)
	ev.State.Value, _ = ParsePayload(big)
	return &Env{Event: ev}
}

func TestCostBudget(t *testing.T) {
	e := newEval()
	e.limit = time.Hour // only the deterministic budget may stop these runs
	env := adversarialEnv()
	for _, src := range adversarial {
		p := mustCompile(t, e, KindSet, src, Options{})
		start := time.Now()
		_, err := e.Bool(p, env)
		took := time.Since(start)
		if !errors.Is(err, ErrCostBudget) {
			t.Fatalf("%s: err = %v", src, err)
		}
		if limit := evalBound(); took > limit {
			t.Errorf("%s: took %s, more than %s", src, took, limit)
		}
		// Deterministic: the same input is stopped at the same point after the same work.
		used := e.used
		_, err2 := e.Bool(p, env)
		if err2 == nil || err2.Error() != err.Error() || e.used != used {
			t.Fatalf("%s: second run: %v (%d units), first: %v (%d units)", src, err2, e.used, err, used)
		}
	}
	// The evaluator is reusable after an abort, and ordinary expressions use a tiny part of the budget.
	ok := mustCompile(t, e, KindValue, "{'driving': subject == 'evt.a.b.c', 'n': max(0, (state.value?.n ?? 0) + 1)}", Options{})
	if _, err := e.Value(ok, &Env{Event: event("evt.a.b.c", []byte(`{"trip":"x"}`))}); err != nil {
		t.Fatalf("after abort: %v", err)
	}
	if e.used > CostBudget/1000 {
		t.Fatalf("an ordinary expression used %d units", e.used)
	}
}

func TestDeadlineBackstop(t *testing.T) {
	e := newEval()
	e.budget = 1 << 62 // as if the cost model missed the work
	env := adversarialEnv()
	p := mustCompile(t, e, KindSet, "count(1..20000, upper(text) == '') > 0", Options{})
	start := time.Now()
	_, err := e.Bool(p, env)
	took := time.Since(start)
	if !errors.Is(err, ErrDeadline) {
		t.Fatalf("err = %v", err)
	}
	if limit := evalBound(); took > limit {
		t.Fatalf("took %s, more than %s", took, limit)
	}
}

func TestRegexComplexity(t *testing.T) {
	compileErr(t, KindSet, "subject matches '(?:a|b|c|d|e){1,500}z'", Options{}, "too complex")
	// Rune tables: an anchored class repeat copies its table into every instruction of the one-pass program.
	compileErr(t, KindSet, "subject matches '^(?i)[\\\\pL\\\\pN\\\\pS]{990}$'", Options{}, "too large")
	// The limit is per expression: each of these is accepted alone, both together are not.
	one := "subject matches '^\\\\pL{2,100}$'"
	if err := Validate(KindSet, one, Options{}); err != nil {
		t.Fatal(err)
	}
	compileErr(t, KindSet, one+" || "+one, Options{}, "too large")
	// A long case-folded literal is accepted: its instructions slice one array.
	if err := Validate(KindSet, "subject matches '^(?i)"+strings.Repeat("k", 600)+"$'", Options{}); err != nil {
		t.Fatal(err)
	}
	if err := Validate(KindSet, "subject matches '^evt[.](car|bike)[.][a-z]+$'", Options{}); err != nil {
		t.Fatal(err)
	}
	// A complex pattern over a short subject is fine; over 64 KiB of text it exhausts the budget before scanning.
	e := newEval()
	env := adversarialEnv()
	p := mustCompile(t, e, KindSet, "subject matches '(?:ab|ba|aa|bb|abc|bca|cab){1,40}z'", Options{})
	if _, err := e.Bool(p, env); err != nil {
		t.Fatal(err)
	}
	p = mustCompile(t, e, KindSet, "text matches '(?:ab|ba|aa|bb|abc|bca|cab){1,40}z'", Options{})
	start := time.Now()
	if _, err := e.Bool(p, env); !errors.Is(err, ErrCostBudget) {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > evalBound()/10 {
		t.Fatalf("charged after scanning: took %s", took)
	}
}

func TestSizeOf(t *testing.T) {
	cases := []struct {
		v    any
		want uint64
	}{
		{nil, 8}, {true, 8}, {1.5, 8}, {"abc", 11},
		{[]any{"ab", 1.0}, 8 + 10 + 8},
		{map[string]any{"k": "v"}, 8 + 9 + 9},
		{[]string{"a"}, 8 + 9},
		{map[string]string{"k": "v"}, 8 + 18},
		{[]int{1, 2, 3}, 8 + 24},
		{map[string]Window{"w": {}}, 8 + 8 + 9 + 64},
	}
	for _, c := range cases {
		if got := sizeOf(c.v, 1<<20); got != c.want {
			t.Errorf("sizeOf(%#v) = %d, want %d", c.v, got, c.want)
		}
	}
	// Measuring stops at the limit.
	shared := strings.Repeat("x", 1<<16)
	arr := make([]any, 100_000)
	for i := range arr {
		arr[i] = shared
	}
	if got := sizeOf(arr, 1<<20); got > 1<<20+1<<17 {
		t.Fatalf("sizeOf did not stop at the limit: %d", got)
	}
}

func TestSlowEvaluation(t *testing.T) {
	e := newEval()
	e.budget, e.limit = 1<<62, time.Minute // let the run finish to exercise the slow path, not the limits
	var slow []time.Duration
	e.OnSlow = func(k Kind, d time.Duration) {
		if k != KindSet {
			t.Errorf("kind %s", k)
		}
		slow = append(slow, d)
	}
	env := &Env{Event: event("evt.a.b.c", []byte(strings.Repeat("a", MaxPayloadBytes)))}
	if _, err := e.Bool(mustCompile(t, e, KindSet, "count(1..2000, upper(text) == '') == 0", Options{}), env); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Bool(mustCompile(t, e, KindSet, "size > 0", Options{}), env); err != nil {
		t.Fatal(err)
	}
	if len(slow) != 1 || slow[0] <= SlowThreshold {
		t.Fatalf("slow calls: %v", slow)
	}
}

func TestForeignProgram(t *testing.T) {
	a, b := newEval(), newEval()
	p := mustCompile(t, a, KindSet, "true", Options{})
	if _, err := b.Bool(p, &Env{}); err == nil {
		t.Fatal("program ran on another evaluator")
	}
	if _, err := a.Bool(nil, &Env{}); err == nil {
		t.Fatal("nil program ran")
	}
}

// The four shapes of value in docs/design/states.md §4.3.
func TestDesignExamples(t *testing.T) {
	e := newEval()
	t.Run("a last event", func(t *testing.T) {
		p := mustCompile(t, e, KindValue, "{'level': payload?.level, 'charging': payload?.charging ?? false}", Options{})
		got, err := e.Value(p, &Env{Event: event("evt.phone.battery", []byte(`{"level":80}`))})
		if err != nil || string(got) != `{"charging":false,"level":80}` {
			t.Fatalf("%s %v", got, err)
		}
	})
	t.Run("car driving", func(t *testing.T) {
		set := mustCompile(t, e, KindSet, "subject == 'evt.car.driving.started'", Options{})
		clr := mustCompile(t, e, KindClear, "subject == 'evt.car.driving.stopped'", Options{})
		val := mustCompile(t, e, KindValue, "{'driving': true, 'trip': payload?.trip ?? ''}", Options{})
		env := &Env{Event: event("evt.car.driving.started", []byte("not json"))}
		s, err1 := e.Bool(set, env)
		c, err2 := e.Bool(clr, env)
		v, err3 := e.Value(val, env)
		if !s || c || string(v) != `{"driving":true,"trip":""}` || err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("%v %v %s %v %v %v", s, c, v, err1, err2, err3)
		}
	})
	t.Run("b reducer", func(t *testing.T) {
		p := mustCompile(t, e, KindValue, "max(0, (state.value ?? 0) + (tokens[3] == 'started' ? 1 : -1))", Options{})
		var value any
		for _, s := range []string{"started", "started", "stopped", "stopped", "stopped", "started"} {
			ev := event("evt.office.room."+s, nil)
			ev.State.Value = value
			b, err := e.Value(p, &Env{Event: ev})
			if err != nil {
				t.Fatal(err)
			}
			if value, err = DecodeValue(b); err != nil {
				t.Fatal(err)
			}
		}
		if value != 1.0 {
			t.Fatalf("counter = %v", value)
		}
		distinct := mustCompile(t, e, KindValue, "let s = state.value ?? {}; tokens[3] == 'started' ? "+
			"merge(s, {(payload.space): true}) : omit(s, payload.space)", Options{})
		value = nil
		for _, step := range [][2]string{{"started", "a"}, {"started", "a"}, {"started", "b"}, {"stopped", "a"}} {
			ev := event("evt.office.room."+step[0], []byte(`{"space":"`+step[1]+`"}`))
			ev.State.Value = value
			b, err := e.Value(distinct, &Env{Event: ev})
			if err != nil {
				t.Fatal(err)
			}
			value, _ = DecodeValue(b)
		}
		if m, ok := value.(map[string]any); !ok || len(m) != 1 || m["b"] != true {
			t.Fatalf("distinct = %v", value)
		}
	})
	t.Run("c window", func(t *testing.T) {
		where := mustCompile(t, e, KindWhere, "payload?.state == 'open'", Options{})
		ev := event("evt.home.door.front", []byte(`{"state":"open"}`))
		if ok, err := e.Where(where, &ev); err != nil || !ok {
			t.Fatalf("where: %v %v", ok, err)
		}
		val := mustCompile(t, e, KindValue, "window.opens.count", Options{Windows: []string{"opens"}})
		got, err := e.Value(val, &Env{Event: Event{Trigger: TriggerTick}, Window: map[string]Window{"opens": {Count: 4}}})
		if err != nil || string(got) != "4" {
			t.Fatalf("%s %v", got, err)
		}
	})
	t.Run("d logic", func(t *testing.T) {
		src := `let prev   = state.value?.active ?? 0;
    let active = trigger == 'tick' ? prev
               : max(0, prev + (tokens[3] == 'started' ? 1 : tokens[3] == 'stopped' ? -1 : 0));
    {
      'active':       active,
      'starts_1h':    window.starts_1h.count,
      'seen_today':   window.seen_1d.distinct,
      'busy':         active > 0 || window.starts_1h.count >= 5
    }`
		p := mustCompile(t, e, KindValue, src, Options{Windows: []string{"starts_1h", "seen_1d"}})
		if err := Validate(KindWhere, "tokens[3] == 'started'", Options{}); err != nil {
			t.Fatal(err)
		}
		if err := Validate(KindKey, "payload?.space", Options{}); err != nil {
			t.Fatal(err)
		}
		windows := map[string]Window{"starts_1h": {Count: 5}, "seen_1d": {Distinct: 2}}
		ev := event("evt.office.room.started", nil)
		ev.State.Value = map[string]any{"active": 1.0}
		got, err := e.Value(p, &Env{Event: ev, Window: windows})
		if err != nil || string(got) != `{"active":2,"busy":true,"seen_today":2,"starts_1h":5}` {
			t.Fatalf("event: %s %v", got, err)
		}
		tick := Event{Trigger: TriggerTick, State: StateValue{Active: true, Value: map[string]any{"active": 0.0}}}
		windows["starts_1h"] = Window{Count: 1}
		got, err = e.Value(p, &Env{Event: tick, Window: windows})
		if err != nil || string(got) != `{"active":0,"busy":false,"seen_today":2,"starts_1h":1}` {
			t.Fatalf("tick: %s %v", got, err)
		}
	})
}

// TestRegexRefusedCheaply: a refused pattern is not compiled by expr-lang's checker afterwards, nor are the patterns
// after it, so refusing the third review's expression (52 anchored class repeats, about 500 MiB once compiled) costs
// little memory.
func TestRegexRefusedCheaply(t *testing.T) {
	src := strings.TrimSuffix(strings.Repeat("t matches `^(?i)[\\pL\\pN\\pS]{990}$`||", 52), "||")
	if len(src) > MaxSourceBytes {
		t.Fatalf("source %d bytes", len(src))
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	err := Validate(KindSet, src, Options{})
	runtime.ReadMemStats(&m1)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 16<<20 {
		t.Fatalf("refusing allocated %d bytes", alloc)
	}
}
