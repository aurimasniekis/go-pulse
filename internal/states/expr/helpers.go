package expr

import (
	"fmt"
	"reflect"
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
