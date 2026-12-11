package oauth

import (
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// limiter is a token bucket per caller network with idle eviction, under a ceiling every caller shares, so that many
// addresses together cannot do what one may not. A caller is an IPv4 address or an IPv6 /64: one subscriber of an IPv6
// network holds a whole /64, so keying by full address would give it 2^64 buckets, each with its own burst, to drain the
// shared ceiling with. A request the caller's own bucket refuses never reaches the ceiling.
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

// limitKey is the bucket of an address: the address itself for IPv4 (including IPv4-mapped IPv6), the /64 for IPv6. A
// value that is not an address (tests, an empty address) is its own key.
func limitKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return a.String()
}

func (l *limiter) allow(key string) bool {
	key = limitKey(key)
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
