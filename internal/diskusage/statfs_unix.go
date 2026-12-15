//go:build linux || darwin

package diskusage

import (
	"errors"
	"syscall"
)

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
