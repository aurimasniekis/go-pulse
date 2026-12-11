package expr

import (
	"time"
)

// Trigger values (§4.1 of docs/design/states.md).
const (
	TriggerEvent = "event"
	TriggerTick  = "tick"
)

// StateValue is the state before the event or tick being evaluated (`state` in expressions): reducers read the previous
// value from it.
type StateValue struct {
	Active bool `expr:"active"`
	// Value is the previous value as decoded JSON (nil, bool, float64, string, []any, map[string]any).
	Value any `expr:"value"`
	// Since is the time.Time of the last set/cleared transition, or nil when the state has never changed.
	Since any `expr:"since"`
}

// Window is one sliding aggregate as expressions see it (`window.<name>`, §5.7).
type Window struct {
	Count int64 `expr:"count"`
	// Sum equals Count when the window has no `value` expression.
	Sum float64 `expr:"sum"`
	// Min, Max and Avg are float64, or nil while the window is empty or has no `value` expression.
	Min      any           `expr:"min"`
	Max      any           `expr:"max"`
	Avg      any           `expr:"avg"`
	Distinct int64         `expr:"distinct"`
	Partial  bool          `expr:"partial"`
	Duration time.Duration `expr:"duration"`
}

// Event is the environment of window expressions (`where`, `value`, `key`): the event, the state before it and the
// trigger, without `window` (no recursion). On a tick every event field is its zero value.
type Event struct {
	Subject     string            `expr:"subject"`
	Tokens      []string          `expr:"tokens"`
	Type        string            `expr:"type"`
	Source      string            `expr:"source"`
	ID          string            `expr:"id"`
	Headers     map[string]string `expr:"headers"`
	ContentType string            `expr:"content_type"`
	// Payload is the parsed JSON payload (ParsePayload), or nil.
	Payload any    `expr:"payload"`
	Text    string `expr:"text"`
	Size    int64  `expr:"size"`
	// Time is the event's stream time, or the tick time on a tick.
	Time time.Time `expr:"time"`
	// CETime is the parsed ce-time as time.Time, or nil.
	CETime  any        `expr:"ce_time"`
	Seq     int64      `expr:"seq"`
	State   StateValue `expr:"state"`
	Trigger string     `expr:"trigger"`
}

// ActionEnv is the environment of an action's condition (ADR-0054): the state after the change (state), before it
// (prev), the trigger that matched (set, clear, change, held) and the change's cause (event, tick, ttl, reset).
type ActionEnv struct {
	State   StateValue `expr:"state"`
	Prev    StateValue `expr:"prev"`
	Trigger string     `expr:"trigger"`
	Cause   string     `expr:"cause"`
}

// Env is the environment of `set`, `clear` and `value`: Event plus the state's windows at Time.
type Env struct {
	Event
	Window map[string]Window `expr:"window"`
}
