package pulse

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// ErrStateUnverified is reported to OnError for a state change event that was not delivered because its signature is
// missing, malformed or does not verify against the keys, or because the keys needed to check it could not be
// obtained (a durable subscription redelivers the latter later). Test with errors.Is.
var ErrStateUnverified = errors.New("pulse: state change event not verified")

// ErrStateDropped is reported to OnError, once per event, when a durable subscription gives up on a state change event
// whose keys could not be obtained and terms it (see StateMaxDeliveries): the event is lost to the subscription. It
// wraps ErrStateUnverified, so errors.Is(err, ErrStateDropped) tells that loss from the reports of an event that is
// still being retried.
var ErrStateDropped = fmt.Errorf("pulse: state change event dropped, keys unavailable: %w", ErrStateUnverified)

// ErrStateKeysMissing is reported to OnError once per subscription when state change events arrive but no keys are
// configured (StateKeys, StateKeysFunc). Those events are dropped without a report each; supply keys, or opt out with
// UnverifiedStateChanges.
var ErrStateKeysMissing = errors.New("pulse: state change events dropped: no state keys configured (see StateKeys, StateKeysFunc, UnverifiedStateChanges)")

// Variables only so tests can shorten the first two (SetStateKeyIntervals).
var (
	stateKeyRefresh = time.Minute      // earliest re-fetch after a successful fetch, when a key is unknown
	stateKeyBackoff = 10 * time.Second // earliest new attempt after a failed fetch
)

// defaultStateMaxDeliveries is how many deliveries a mixed durable subscription gives a state change event whose keys
// could not be obtained before it terms it (see StateMaxDeliveries). With the redelivery backoff (1 s, 2 s, 4 s ...) the
// ten deliveries span about 8.5 minutes, which covers the key refresh (a minute) and a pulsed restart.
const defaultStateMaxDeliveries = 10

const stateKeyTimeout = 10 * time.Second // bound on one fetch

// stateAction is what a subscription does with a message after its check.
type stateAction int

const (
	stateDeliver stateAction = iota // hand it to the handler
	stateDrop                       // definite failure: never deliver (durable: term)
	stateRetry                      // transient failure: not deliverable now (durable: nak with delay)
)

// stateVerify holds the verification settings and key cache of one subscription.
type stateVerify struct {
	keys  []StateKey
	fetch func(ctx context.Context) ([]StateKey, error)
	off   bool

	maxDeliveries int  // mixed durable: deliveries before a retryable event is termed; <= 0 means defaultStateMaxDeliveries
	maxDeliver    int  // the durable's MaxDeliver (0 or less: unlimited); the server stops redelivering after it
	mixed         bool // the durable's filter reaches beyond evt.pulse.state.>: only then is the nak bounded by maxDeliveries

	now         func() time.Time // time.Now unless a test sets it
	missingOnce sync.Once

	mu      sync.Mutex // guards the fields below; never held across a fetch
	fetched []StateKey
	last    time.Time // last successful fetch
	retryAt time.Time // no fetch before this (failure backoff, or another fetch in flight)
}

// giveUp reports whether an event delivered numDelivered times must be termed rather than nak'd again. The limit is
// maxDeliveries for a mixed filter (none for one entirely under evt.pulse.state.>, which has nothing else to stall),
// lowered to the durable's MaxDeliver when that is set: the server would stop redelivering there without a word.
func (s *stateVerify) giveUp(numDelivered uint64) bool {
	limit := 0
	if s.mixed {
		limit = s.maxDeliveries
		if limit <= 0 {
			limit = defaultStateMaxDeliveries
		}
	}
	if s.maxDeliver > 0 && (limit == 0 || s.maxDeliver < limit) {
		limit = s.maxDeliver
	}
	return limit > 0 && numDelivered >= uint64(limit)
}

func (s *stateVerify) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// check classifies one message. The error, when set, is what to report; a nil error with stateDrop is a silent drop.
// subject and h are the message's own (m.Subject(), m.Headers()), not rebuilt from the decoded envelope.
func (s *stateVerify) check(ctx context.Context, subject string, h nats.Header, data []byte) (stateAction, error) {
	if s.off || !statesig.Covered(subject) {
		return stateDeliver, nil
	}
	if len(s.keys) == 0 && s.fetch == nil {
		var first error
		s.missingOnce.Do(func() { first = ErrStateKeysMissing })
		return stateDrop, first
	}
	keys, fetchErr := s.keysFor(ctx, false)
	err := statesig.Verify(subject, h, data, keys)
	if s.fetch != nil && errors.Is(err, statesig.ErrUnknownKey) {
		// Unknown key (possibly rotated): re-fetch, within the bounds of keysFor. Only this case re-fetches.
		var ferr error
		if keys, ferr = s.keysFor(ctx, true); fetchErr == nil {
			fetchErr = ferr
		}
		err = statesig.Verify(subject, h, data, keys)
	}
	switch {
	case err == nil:
		return stateDeliver, nil
	case s.fetch != nil && errors.Is(err, statesig.ErrUnknownKey):
		// The key may appear at the next fetch; a failed fetch is the same situation.
		if fetchErr != nil {
			return stateRetry, fmt.Errorf("%w: %s: %w (state keys: %w)", ErrStateUnverified, subject, err, fetchErr)
		}
		return stateRetry, fmt.Errorf("%w: %s: %w", ErrStateUnverified, subject, err)
	}
	return stateDrop, fmt.Errorf("%w: %s: %w", ErrStateUnverified, subject, err)
}

// keysFor returns the static keys plus the fetched ones. It fetches when nothing has been fetched yet, or, with
// refresh, when the last successful fetch is at least stateKeyRefresh old; after a failed fetch it waits
// stateKeyBackoff first. The error is the failure of a fetch made now, or the one still in backoff.
func (s *stateVerify) keysFor(ctx context.Context, refresh bool) ([]StateKey, error) {
	if s.fetch == nil {
		return s.keys, nil
	}
	now := s.clock()
	s.mu.Lock()
	due := now.After(s.retryAt) || now.Equal(s.retryAt)
	if due && !s.last.IsZero() {
		due = refresh && now.Sub(s.last) >= stateKeyRefresh
	}
	if due {
		s.retryAt = now.Add(stateKeyBackoff) // claim the fetch so a concurrent caller does not repeat it
	}
	s.mu.Unlock()

	var ferr error
	if due {
		fctx, cancel := context.WithTimeout(ctx, stateKeyTimeout)
		ks, err := s.fetch(fctx)
		cancel()
		s.mu.Lock()
		if err == nil {
			s.fetched, s.last, s.retryAt = ks, s.clock(), time.Time{}
		} else {
			s.retryAt = s.clock().Add(stateKeyBackoff)
			ferr = err
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ferr == nil && s.last.IsZero() && !due {
		ferr = errors.New("pulse: state keys not fetched yet (retrying)")
	}
	return append(append([]StateKey(nil), s.keys...), s.fetched...), ferr
}

// prefetch loads the keys when the subscription starts, so the first events find them. A failure is not fatal: it
// starts the backoff and the keys are fetched again when they are needed.
func (s *stateVerify) prefetch(ctx context.Context) {
	if s.off || s.fetch == nil {
		return
	}
	_, _ = s.keysFor(ctx, false)
}
