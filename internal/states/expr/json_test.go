package expr

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestToJSON(t *testing.T) {
	ok := map[string]any{
		"null":                   nil,
		"true":                   true,
		"-3":                     -3,
		"7":                      uint8(7),
		"2.5":                    2.5,
		"1e+21":                  1e21,
		`"<a>"`:                  "<a>",
		`[1,"x",null]`:           []any{1, "x", nil},
		`{"a":1,"b":[]}`:         map[string]any{"b": []string{}, "a": 1},
		`{"k":"v"}`:              map[string]string{"k": "v"},
		`"2023-11-14T22:13:20Z"`: time.Unix(1_700_000_000, 0).In(time.FixedZone("x", 3600)),
	}
	for want, v := range ok {
		got, err := ToJSON(v)
		if err != nil || string(got) != want {
			t.Errorf("ToJSON(%#v) = %s, %v; want %s", v, got, err, want)
		}
	}
	bad := map[string]any{
		"NaN":         math.NaN(),
		"Inf":         math.Inf(-1),
		"int keys":    map[int]any{1: 2},
		"duration":    time.Minute,
		"struct":      StateValue{},
		"pointer":     &StateValue{},
		"func":        func() {},
		"invalid utf": "\xff",
	}
	for name, v := range bad {
		if _, err := ToJSON(v); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLimitValueSize(t *testing.T) {
	// A JSON string of n bytes: the quotes plus n-2 letters.
	str := func(n int) string { return strings.Repeat("a", n-2) }
	if b, err := ToJSON(str(MaxValueBytes)); err != nil || len(b) != MaxValueBytes {
		t.Fatalf("at the limit: %d %v", len(b), err)
	}
	if _, err := ToJSON(str(MaxValueBytes + 1)); err == nil {
		t.Fatal("over the limit accepted")
	}
	// Large containers fail early, not after encoding everything.
	big := make([]any, 100_000)
	if _, err := ToJSON(big); err == nil {
		t.Fatal("large array accepted")
	}
	m := map[string]any{}
	for i := range 2000 {
		m[strings.Repeat("k", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26%26))+string(rune('a'+i/676))] = 0
	}
	if _, err := ToJSON(m); err == nil {
		t.Fatal("large map accepted")
	}
	// Through an expression.
	e := newEval()
	p := mustCompile(t, e, KindValue, "join(map(1..2100, 'ab'), '')", Options{})
	if _, err := e.Value(p, &Env{}); err == nil || !strings.Contains(err.Error(), "larger than 4096") {
		t.Fatalf("expression: %v", err)
	}
}

func TestLimitValueDepth(t *testing.T) {
	nest := func(n int) any {
		var v any = 1
		for i := range n {
			if i%2 == 0 {
				v = []any{v}
			} else {
				v = map[string]any{"a": v}
			}
		}
		return v
	}
	if _, err := ToJSON(nest(MaxValueDepth)); err != nil {
		t.Fatalf("depth %d: %v", MaxValueDepth, err)
	}
	if _, err := ToJSON(nest(MaxValueDepth + 1)); err == nil || !strings.Contains(err.Error(), "deeper than 8") {
		t.Fatalf("depth %d: %v", MaxValueDepth+1, err)
	}
	e := newEval()
	p := mustCompile(t, e, KindValue, "[[[[[[[[[1]]]]]]]]]", Options{})
	if _, err := e.Value(p, &Env{}); err == nil {
		t.Fatal("deep expression result accepted")
	}
}

func TestLimitPayload(t *testing.T) {
	doc := func(n int) []byte { // a JSON string of exactly n bytes
		return []byte(`"` + strings.Repeat("a", n-2) + `"`)
	}
	if p, text := ParsePayload(doc(MaxPayloadBytes)); p == nil || len(text) != MaxPayloadBytes {
		t.Fatalf("at the limit: %T %d", p, len(text))
	}
	if p, text := ParsePayload(doc(MaxPayloadBytes + 1)); p != nil || text != "" {
		t.Fatal("over the limit parsed")
	}
	deep := func(n int) []byte { return []byte(strings.Repeat("[", n) + strings.Repeat("]", n)) }
	if p, _ := ParsePayload(deep(MaxPayloadDepth)); p == nil {
		t.Fatal("depth 32 not parsed")
	}
	if p, text := ParsePayload(deep(MaxPayloadDepth + 1)); p != nil || text == "" {
		t.Fatalf("depth 33: payload %v, text %q", p, text)
	}
	// Brackets inside strings (and escaped quotes) do not count.
	s := []byte(`{"a":"\"[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[["}`)
	if p, _ := ParsePayload(s); p == nil {
		t.Fatal("brackets in strings counted")
	}
	// Invalid JSON and binary payloads.
	if p, text := ParsePayload([]byte("hello")); p != nil || text != "hello" {
		t.Fatalf("text payload: %v %q", p, text)
	}
	if p, text := ParsePayload([]byte{0xff, 0xfe}); p != nil || text != "" {
		t.Fatalf("binary payload: %v %q", p, text)
	}
	if p, _ := ParsePayload([]byte("12")); p != 12.0 {
		t.Fatalf("scalar payload: %v", p)
	}
	if v, err := DecodeValue([]byte(`{"a":[1]}`)); err != nil || v.(map[string]any)["a"].([]any)[0] != 1.0 {
		t.Fatalf("decode: %v %v", v, err)
	}
}
