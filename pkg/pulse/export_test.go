package pulse

import "time"

// SetStateKeyIntervals shortens the state key re-fetch interval and the fetch failure backoff for a test; the returned
// function restores them.
func SetStateKeyIntervals(refresh, backoff time.Duration) (restore func()) {
	r, b := stateKeyRefresh, stateKeyBackoff
	stateKeyRefresh, stateKeyBackoff = refresh, backoff
	return func() { stateKeyRefresh, stateKeyBackoff = r, b }
}

// ScaleStateTimes divides the key refresh interval, the fetch failure backoff and the redelivery schedule by div, so a
// test keeps the real ratios between them; the returned function restores them.
func ScaleStateTimes(div int64) (restore func()) {
	r, b, u := stateKeyRefresh, stateKeyBackoff, redeliveryUnit
	d := time.Duration(div)
	stateKeyRefresh, stateKeyBackoff, redeliveryUnit = r/d, b/d, u/d
	return func() { stateKeyRefresh, stateKeyBackoff, redeliveryUnit = r, b, u }
}
