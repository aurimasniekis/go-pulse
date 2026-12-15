// Package diskusage measures what the JetStream store really occupies on disk and how full its filesystem is.
//
// JetStream's own "storage" figure counts uncompressed message bytes; with S2 compression the files can be many times
// smaller, so the two numbers answer different questions (quota versus disk).
package diskusage

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"time"
)

// Stats is one measurement. Each half is valid only when it could be measured.
type Stats struct {
	StoreBytes int64 `json:"store_bytes"`    // bytes the files under the store directory occupy; valid only when HaveStore
	HaveStore  bool  `json:"-"`              // the directory walk completed without error
	FSSize     int64 `json:"fs_size_bytes"`  // size of the filesystem holding the store (0 if unknown)
	FSAvail    int64 `json:"fs_avail_bytes"` // bytes available to unprivileged users on that filesystem
}

// StoreBytes sums the space the regular files under dir occupy (allocated blocks where the platform reports them,
// like du, otherwise file sizes). Symlinks in the path of dir are resolved first. Files that vanish while walking
// (JetStream rotates blocks) are skipped; any other error, such as a permission failure, makes the measurement
// incomplete and is returned.
func StoreBytes(dir string) (int64, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path != root {
				return nil // vanished mid-walk
			}
			return err
		}
		if e.Type().IsRegular() {
			info, err := e.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			total += usedBytes(info)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// FS returns the size and the available bytes of the filesystem holding dir.
func FS(dir string) (size, avail int64, err error) { return statfs(dir) }

// Measure takes a fresh measurement of dir. A failing half is left unset (HaveStore false, FS fields zero); the
// error is the first failure.
func Measure(dir string) (Stats, error) {
	var s Stats
	var first error
	b, err := StoreBytes(dir)
	if err != nil {
		first = err
	} else {
		s.StoreBytes, s.HaveStore = b, true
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
// directory is not visible to this process); check HaveStore before using StoreBytes.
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
	ok = s.FSSize > 0 || s.HaveStore
	cache[dir] = cached{at: time.Now(), s: s, ok: ok}
	return s, ok
}
