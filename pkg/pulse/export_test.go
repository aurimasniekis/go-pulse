package pulse

import "time"

// SetStateKeyIntervals shortens the state key re-fetch interval and the fetch failure backoff for a test; the returned
// function restores them.
func SetStateKeyIntervals(refresh, backoff time.Duration) (restore func()) {
	r, b := stateKeyRefresh, stateKeyBackoff
	stateKeyRefresh, stateKeyBackoff = refresh, backoff
	return func() { stateKeyRefresh, stateKeyBackoff = r, b }
}
