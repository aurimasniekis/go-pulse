package oauth

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// limiter is a token bucket per caller address with idle eviction, under a ceiling every caller shares, so that many
// addresses together cannot do what one may not.
type limiter struct {
	mu    sync.Mutex
	r     rate.Limit
	burst int
	m     map[string]*bucket
	all   *rate.Limiter
	last  time.Time
}

type bucket struct {
	l    *rate.Limiter
	seen time.Time
}

func newLimiter(perSecond float64, burst int, allPerSecond float64, allBurst int) *limiter {
	return &limiter{r: rate.Limit(perSecond), burst: burst, m: map[string]*bucket{}, all: rate.NewLimiter(rate.Limit(allPerSecond), allBurst)}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.last) > time.Minute {
		for k, b := range l.m {
			if now.Sub(b.seen) > time.Hour {
				delete(l.m, k)
			}
		}
		l.last = now
	}
	b, ok := l.m[key]
	if !ok {
		b = &bucket{l: rate.NewLimiter(l.r, l.burst)}
		l.m[key] = b
	}
	b.seen = now
	return b.l.Allow() && l.all.Allow()
}
