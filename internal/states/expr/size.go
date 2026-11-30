package expr

import (
	"reflect"
	"time"
)

// sizeOf is the cost-model size of a value: 8 per scalar, 8 plus the length per string, and for arrays and maps 8 plus
// the sizes of their elements (and keys). It stops counting once the size exceeds limit, so measuring a large value
// never costs more than the budget it could still use.
func sizeOf(v any, limit uint64) uint64 {
	var n uint64
	stack := []any{v}
	for len(stack) > 0 && n <= limit {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch x := x.(type) {
		case nil, bool, int, int64, float64, time.Time, time.Duration:
			n += 8
		case string:
			n += 8 + uint64(len(x))
		case []any:
			n += 8
			stack = append(stack, x...)
		case map[string]any:
			n += 8
			for k, e := range x {
				n += 8 + uint64(len(k))
				stack = append(stack, e)
				if n > limit {
					break
				}
			}
		case []string:
			n += 8
			for _, s := range x {
				n += 8 + uint64(len(s))
			}
		case map[string]string:
			n += 8
			for k, s := range x {
				n += 16 + uint64(len(k)+len(s))
			}
		default:
			n += reflectSize(reflect.ValueOf(x), &stack)
		}
	}
	return n
}

// reflectSize sizes the less common types (typed slices from ranges, the env's structs and window map).
func reflectSize(v reflect.Value, stack *[]any) uint64 {
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		n := uint64(8)
		if isNumberKind(v.Type().Elem().Kind()) || v.Type().Elem().Kind() == reflect.Bool {
			return n + 8*ulen(v.Len())
		}
		for i := range v.Len() {
			*stack = append(*stack, v.Index(i).Interface())
		}
		return n
	case reflect.Map:
		n := uint64(8)
		for it := v.MapRange(); it.Next(); {
			n += 8
			*stack = append(*stack, it.Key().Interface(), it.Value().Interface())
		}
		return n
	case reflect.String:
		return 8 + ulen(v.Len())
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			*stack = append(*stack, v.Elem().Interface())
		}
		return 8
	}
	// Scalars and the env's small structs (StateValue, Window); their fields are not walked.
	return 8 * uint64(max(1, numFields(v)))
}

func numFields(v reflect.Value) int {
	if v.Kind() == reflect.Struct {
		return v.NumField()
	}
	return 1
}

// ulen converts a length (never negative) for the size arithmetic.
func ulen(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}
