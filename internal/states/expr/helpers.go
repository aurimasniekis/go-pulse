package expr

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// helperMerge is merge(a, b): a copy of a with the entries of b added (b wins). It replaces expr-lang's builtin merge,
// so its result is bounded and its arguments typed.
func helperMerge(params ...any) (any, error) {
	if len(params) != 2 {
		return nil, fmt.Errorf("merge: want 2 arguments, got %d", len(params))
	}
	a, err := stringMap("merge", params[0])
	if err != nil {
		return nil, err
	}
	b, err := stringMap("merge", params[1])
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	if len(out) > MaxHelperKeys {
		return nil, fmt.Errorf("merge: result has more than %d keys", MaxHelperKeys)
	}
	return out, nil
}

// helperOmit is omit(m, key): a copy of m without key.
func helperOmit(params ...any) (any, error) {
	if len(params) != 2 {
		return nil, fmt.Errorf("omit: want 2 arguments, got %d", len(params))
	}
	m, err := stringMap("omit", params[0])
	if err != nil {
		return nil, err
	}
	key, ok := params[1].(string)
	if !ok {
		return nil, fmt.Errorf("omit: key is %T, not a string", params[1])
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != key {
			out[k] = v
		}
	}
	return out, nil
}

// stringMap returns m as map[string]any. nil (for example state.value before the first set) is an empty map; any map
// with string keys is accepted; its size is checked before copying.
func stringMap(fn string, m any) (map[string]any, error) {
	switch m := m.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		if len(m) > MaxHelperKeys {
			return nil, fmt.Errorf("%s: map has more than %d keys", fn, MaxHelperKeys)
		}
		return m, nil
	}
	v := reflect.ValueOf(m)
	if v.Kind() != reflect.Map || v.Type().Key().Kind() != reflect.String {
		return nil, fmt.Errorf("%s: %T is not a map with string keys", fn, m)
	}
	if v.Len() > MaxHelperKeys {
		return nil, fmt.Errorf("%s: map has more than %d keys", fn, MaxHelperKeys)
	}
	out := make(map[string]any, v.Len())
	for it := v.MapRange(); it.Next(); {
		out[it.Key().String()] = it.Value().Interface()
	}
	return out, nil
}

// sortedMap returns the string keys of a map value in sorted order and the map for lookups, so keys, values and toPairs
// are deterministic (Go randomizes map iteration).
func sortedMap(fn string, m any) (reflect.Value, []string, error) {
	v := reflect.ValueOf(m)
	if !v.IsValid() {
		return v, nil, nil
	}
	if v.Kind() != reflect.Map || v.Type().Key().Kind() != reflect.String {
		return v, nil, fmt.Errorf("%s: %T is not a map with string keys", fn, m)
	}
	if v.Len() > MaxPayloadBytes/4 {
		return v, nil, fmt.Errorf("%s: map has more than %d keys", fn, MaxPayloadBytes/4)
	}
	keys := make([]string, 0, v.Len())
	for it := v.MapRange(); it.Next(); {
		keys = append(keys, it.Key().String())
	}
	slices.Sort(keys)
	return v, keys, nil
}

func mapIndex(v reflect.Value, k string) any {
	return v.MapIndex(reflect.ValueOf(k).Convert(v.Type().Key())).Interface()
}

// helperKeys is keys(map): the keys in sorted order.
func helperKeys(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("keys: want 1 argument, got %d", len(params))
	}
	_, keys, err := sortedMap("keys", params[0])
	if err != nil {
		return nil, err
	}
	out := make([]string, len(keys))
	copy(out, keys)
	return out, nil
}

// helperValues is values(map): the values in the order of their sorted keys.
func helperValues(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("values: want 1 argument, got %d", len(params))
	}
	v, keys, err := sortedMap("values", params[0])
	if err != nil {
		return nil, err
	}
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = mapIndex(v, k)
	}
	return out, nil
}

// helperToPairs is toPairs(map): [key, value] pairs sorted by key.
func helperToPairs(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("toPairs: want 1 argument, got %d", len(params))
	}
	v, keys, err := sortedMap("toPairs", params[0])
	if err != nil {
		return nil, err
	}
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = []any{k, mapIndex(v, k)}
	}
	return out, nil
}

// helperUniq is uniq(array): the distinct scalar elements in order of first appearance, in linear time (a hash set;
// expr-lang's builtin compares every pair). Numbers of any type compare by value (1 and 1.0 are one element). Arrays
// and maps as elements are refused: hashing them would need a deep walk, and a state value cannot hold many of them.
func helperUniq(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("uniq: want 1 argument, got %d", len(params))
	}
	if params[0] == nil {
		return []any{}, nil
	}
	v := reflect.ValueOf(params[0])
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, fmt.Errorf("uniq: %T is not an array", params[0])
	}
	seen := make(map[any]struct{}, min(v.Len(), 1024))
	out := make([]any, 0, min(v.Len(), 1024))
	for i := range v.Len() {
		x := v.Index(i).Interface()
		key, err := uniqKey(x)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, x)
	}
	return out, nil
}

func uniqKey(x any) (any, error) {
	v := reflect.ValueOf(x)
	if !v.IsValid() {
		return nil, nil
	}
	switch {
	case v.CanInt():
		return float64(v.Int()), nil
	case v.CanUint():
		return float64(v.Uint()), nil
	case v.CanFloat():
		f := v.Float()
		if math.IsNaN(f) {
			return "NaN", nil // all NaNs are one element
		}
		return f, nil
	}
	switch v.Kind() {
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		return v.Bool(), nil
	}
	if t, ok := x.(interface{ UnixNano() int64 }); ok {
		return t.UnixNano(), nil
	}
	return nil, fmt.Errorf("uniq: an element of type %T is not a scalar", x)
}

// replaceResultLen is the length of strings.ReplaceAll(s, old, new) computed without building it.
func replaceResultLen(s, old, repl string) int {
	n := strings.Count(s, old) // for an empty old: one more than the runes of s
	if old == "" {
		n = utf8.RuneCountInString(s) + 1
	}
	return len(s) + n*(len(repl)-len(old))
}
