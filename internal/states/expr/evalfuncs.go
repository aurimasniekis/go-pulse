package expr

import (
	"encoding/json"
	"fmt"
	"strings"
)

// parseJSON decodes JSON under the caps of ParsePayload: at most MaxPayloadBytes and nested at most MaxPayloadDepth.
func parseJSON(data []byte) (any, error) {
	if len(data) > MaxPayloadBytes {
		return nil, fmt.Errorf("JSON is %d bytes, at most %d are allowed", len(data), MaxPayloadBytes)
	}
	if !jsonDepthOK(data, MaxPayloadDepth) {
		return nil, fmt.Errorf("JSON is nested deeper than %d", MaxPayloadDepth)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// fromJSON is fromJSON(string): the same size and depth caps as the payload; larger or deeper input is an error.
func (e *Evaluator) fromJSON(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("fromJSON: want 1 argument, got %d", len(params))
	}
	s, ok := params[0].(string)
	if !ok {
		return nil, fmt.Errorf("fromJSON: %T is not a string", params[0])
	}
	v, err := parseJSON([]byte(s))
	if err != nil {
		return nil, fmt.Errorf("fromJSON: %w", err)
	}
	return v, nil
}

// toJSON is toJSON(value): compact JSON of at most MaxPayloadBytes. The operand is charged by size before the call
// (weights); the output is charged by size after it.
func (e *Evaluator) toJSON(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("toJSON: want 1 argument, got %d", len(params))
	}
	b, err := json.Marshal(params[0])
	if err != nil {
		return nil, fmt.Errorf("toJSON: %w", err)
	}
	if len(b) > MaxPayloadBytes {
		return nil, fmt.Errorf("toJSON: result is %d bytes, at most %d are allowed", len(b), MaxPayloadBytes)
	}
	if err := e.charge(ulen(len(b)) * ulen(weightOf("toJSON"))); err != nil {
		return nil, err
	}
	return string(b), nil
}

// replace is replace(string, old, new): strings.ReplaceAll with a bound on the result, which an empty old string
// would otherwise amplify (every rune of s gets a copy of new).
func (e *Evaluator) replace(params ...any) (any, error) {
	if len(params) != 3 {
		return nil, fmt.Errorf("replace: want 3 arguments, got %d", len(params))
	}
	var a [3]string
	for i, p := range params {
		s, ok := p.(string)
		if !ok {
			return nil, fmt.Errorf("replace: argument %d is %T, not a string", i+1, p)
		}
		a[i] = s
	}
	n := replaceResultLen(a[0], a[1], a[2])
	if n > MaxReplaceBytes {
		return nil, fmt.Errorf("replace: result is larger than %d bytes", MaxReplaceBytes)
	}
	if err := e.charge(ulen(n) * ulen(weightOf("replace"))); err != nil {
		return nil, err
	}
	return strings.ReplaceAll(a[0], a[1], a[2]), nil
}
