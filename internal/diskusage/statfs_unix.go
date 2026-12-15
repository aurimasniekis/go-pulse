//go:build linux || darwin

package diskusage

import (
	"errors"
	"io/fs"
	"syscall"
)

// usedBytes is the space the file occupies (allocated 512-byte blocks, as du reports), or its size when the platform
// does not say.
func usedBytes(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
		return int64(st.Blocks) * 512
	}
	return info.Size()
}

func statfs(dir string) (size, avail int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize) //nolint:gosec // block size is positive
	if bs == 0 {
		return 0, 0, errors.New("statfs: zero block size")
	}
	return int64(uint64(st.Blocks) * bs), int64(uint64(st.Bavail) * bs), nil //nolint:gosec // filesystem sizes fit int64
}
