// Package diskusage measures what the JetStream store really occupies on disk and how full its filesystem is.
//
// JetStream's own "storage" figure counts uncompressed message bytes; with S2 compression the files can be many times
// smaller, so the two numbers answer different questions (quota versus disk).
package diskusage

import (
	"io/fs"
	"path/filepath"
	"sync"
	"time"
)

// Stats is one measurement. Fields are zero when they could not be measured.
type Stats struct {
	StoreBytes int64 `json:"store_bytes"`    // bytes of the files under the store directory
	FSSize     int64 `json:"fs_size_bytes"`  // size of the filesystem holding the store
	FSAvail    int64 `json:"fs_avail_bytes"` // bytes available to unprivileged users on that filesystem
}

// StoreBytes sums the sizes of the regular files under dir. Files that vanish while walking (JetStream rotates
// blocks) are skipped.
func StoreBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			if path == dir {
				return err
			}
			return nil // vanished or unreadable entry: skip it
		}
		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}

// FS returns the size and the available bytes of the filesystem holding dir.
func FS(dir string) (size, avail int64, err error) { return statfs(dir) }

// Measure takes a fresh measurement of dir. A failing half is left zero; the error is the first failure.
func Measure(dir string) (Stats, error) {
	var s Stats
	var first error
	b, err := StoreBytes(dir)
	if err != nil {
		first = err
	} else {
		s.StoreBytes = b
	}
	size, avail, err := FS(dir)
	if err != nil {
		if first == nil {
			first = err
		}
	} else {
		s.FSSize, s.FSAvail = size, avail
	}
	return s, first
}

// CacheTTL is how long Get reuses a measurement; walking a large store on every dashboard refresh or scrape
// would be wasteful.
const CacheTTL = 30 * time.Second

var (
	mu    sync.Mutex
	cache = map[string]cached{}
)

type cached struct {
	at time.Time
	s  Stats
	ok bool
}

// Get returns Measure(dir) cached for CacheTTL. ok is false when nothing could be measured (for example the store
// directory is not visible to this process).
func Get(dir string) (s Stats, ok bool) {
	if dir == "" {
		return Stats{}, false
	}
	mu.Lock()
	defer mu.Unlock()
	if c, hit := cache[dir]; hit && time.Since(c.at) < CacheTTL {
		return c.s, c.ok
	}
	s, _ = Measure(dir)
	ok = s.FSSize > 0 || s.StoreBytes > 0
	cache[dir] = cached{at: time.Now(), s: s, ok: ok}
	return s, ok
}
