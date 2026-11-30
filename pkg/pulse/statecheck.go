package pulse

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// ErrStateUnverified is reported to OnError for a state change event that was dropped because its signature is
// missing, malformed or does not verify against the configured keys (or no keys are configured). Test with errors.Is.
var ErrStateUnverified = errors.New("pulse: state change event not verified")

const stateKeyRefresh = time.Minute

// stateVerify holds the verification settings of one subscription.
type stateVerify struct {
	keys  []StateKey
	fetch func(ctx context.Context) ([]StateKey, error)
	off   bool

	mu      sync.Mutex
	fetched []StateKey
	last    time.Time
}

// check returns nil for events that need no verification or verify, and a wrapped ErrStateUnverified otherwise.
func (s *stateVerify) check(ctx context.Context, e Event) error {
	if s.off || !statesig.Covered(e.Subject) {
		return nil
	}
	err := VerifyStateChangeEvent(e, s.snapshot(ctx, false))
	if err != nil && s.fetch != nil {
		err = VerifyStateChangeEvent(e, s.snapshot(ctx, true))
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrStateUnverified, e.Subject, err)
	}
	return nil
}

func (s *stateVerify) snapshot(ctx context.Context, refresh bool) []StateKey {
	if s.fetch == nil {
		return s.keys
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.IsZero() || (refresh && time.Since(s.last) >= stateKeyRefresh) {
		s.last = time.Now()
		if ks, err := s.fetch(ctx); err == nil {
			s.fetched = ks
		}
	}
	return append(append([]StateKey(nil), s.keys...), s.fetched...)
}
