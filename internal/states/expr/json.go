package expr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

var errValueTooLarge = fmt.Errorf("value is larger than %d bytes as JSON", MaxValueBytes)

// ToJSON converts an expression result to a state value: JSON of at most MaxValueBytes, with string map keys,
// arrays and objects nested at most MaxValueDepth deep, finite numbers, and times as RFC 3339 strings (UTC).
// Object keys are sorted, so equal values encode identically. Anything else (durations, structs, functions, maps
// with other keys, invalid UTF-8) is an error.
func ToJSON(v any) ([]byte, error) {
	enc := &valueEncoder{}
	if err := enc.encode(reflect.ValueOf(v), 0); err != nil {
		return nil, err
	}
	return enc.buf.Bytes(), nil
}

type valueEncoder struct {
	buf bytes.Buffer
}

func (w *valueEncoder) write(b []byte) error {
	if w.buf.Len()+len(b) > MaxValueBytes {
		return errValueTooLarge
	}
	w.buf.Write(b)
	return nil
}

var (
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
)

func (w *valueEncoder) encode(v reflect.Value, depth int) error {
	if !v.IsValid() {
		return w.write([]byte("null"))
	}
	switch v.Type() {
	case timeType:
		t, _ := v.Interface().(time.Time)
		return w.str(t.UTC().Format(time.RFC3339Nano))
	case durationType:
		return errors.New("a duration is not a JSON value (use its Seconds())")
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return w.write([]byte("null"))
		}
		if v.Kind() == reflect.Pointer {
			return fmt.Errorf("a %s is not a JSON value", v.Type())
		}
		return w.encode(v.Elem(), depth)
	case reflect.Bool:
		return w.write(strconv.AppendBool(nil, v.Bool()))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return w.write(strconv.AppendInt(nil, v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return w.write(strconv.AppendUint(nil, v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("a number is not finite")
		}
		b, err := json.Marshal(f)
		if err != nil {
			return err
		}
		return w.write(b)
	case reflect.String:
		return w.str(v.String())
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return w.write([]byte("null"))
		}
		if depth >= MaxValueDepth {
			return fmt.Errorf("value is nested deeper than %d", MaxValueDepth)
		}
		if err := w.write([]byte("[")); err != nil {
			return err
		}
		for i := range v.Len() {
			if i > 0 {
				if err := w.write([]byte(",")); err != nil {
					return err
				}
			}
			if err := w.encode(v.Index(i), depth+1); err != nil {
				return err
			}
		}
		return w.write([]byte("]"))
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("map keys must be strings, not %s", v.Type().Key())
		}
		if v.IsNil() {
			return w.write([]byte("null"))
		}
		if depth >= MaxValueDepth {
			return fmt.Errorf("value is nested deeper than %d", MaxValueDepth)
		}
		// Every entry needs at least 4 bytes ("":0), so a larger map cannot fit; refuse before sorting it.
		if v.Len() > MaxValueBytes/4 {
			return errValueTooLarge
		}
		keys := make([]string, 0, v.Len())
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		if err := w.write([]byte("{")); err != nil {
			return err
		}
		for i, k := range keys {
			if i > 0 {
				if err := w.write([]byte(",")); err != nil {
					return err
				}
			}
			if err := w.str(k); err != nil {
				return err
			}
			if err := w.write([]byte(":")); err != nil {
				return err
			}
			if err := w.encode(v.MapIndex(reflect.ValueOf(k).Convert(v.Type().Key())), depth+1); err != nil {
				return err
			}
		}
		return w.write([]byte("}"))
	}
	return fmt.Errorf("a %s is not a JSON value", v.Type())
}

func (w *valueEncoder) str(s string) error {
	if len(s) > MaxValueBytes {
		return errValueTooLarge
	}
	if !utf8.ValidString(s) {
		return errors.New("a string is not valid UTF-8")
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	return w.write(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

// ParsePayload returns the expression view of an event payload: the parsed JSON (any content type) when the payload is
// at most MaxPayloadBytes, valid JSON and nested at most MaxPayloadDepth deep, otherwise nil; and the payload as text
// when it is at most MaxPayloadBytes and valid UTF-8, otherwise "". Numbers are float64, as encoding/json decodes them.
func ParsePayload(data []byte) (payload any, text string) {
	if len(data) > MaxPayloadBytes {
		return nil, ""
	}
	if utf8.Valid(data) {
		text = string(data)
	}
	if jsonDepthOK(data, MaxPayloadDepth) && json.Valid(data) {
		if err := json.Unmarshal(data, &payload); err != nil {
			payload = nil
		}
	}
	return payload, text
}

// jsonDepthOK reports whether the arrays and objects in data nest at most max deep. It does not validate the JSON.
func jsonDepthOK(data []byte, limit int) bool {
	depth, inString, escaped := 0, false, false
	for _, c := range data {
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '[' || c == '{':
			depth++
			if depth > limit {
				return false
			}
		case c == ']' || c == '}':
			depth--
		}
	}
	return true
}

// DecodeValue decodes a stored state value (JSON) into the form expressions see as state.value.
func DecodeValue(b []byte) (any, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}
