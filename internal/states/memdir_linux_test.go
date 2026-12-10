//go:build linux

package states

import (
	"os"
	"syscall"
	"testing"
)

const tmpfsMagic = 0x01021994

// memDir returns a fresh directory on a memory filesystem (/dev/shm, tmpfs), removed after the test, or false when
// there is none.
func memDir(t testing.TB) (string, bool) {
	t.Helper()
	var st syscall.Statfs_t
	if err := syscall.Statfs("/dev/shm", &st); err != nil || int64(st.Type) != tmpfsMagic { //nolint:unconvert // Type width differs per arch
		return "", false
	}
	dir, err := os.MkdirTemp("/dev/shm", "pulse-states-")
	if err != nil {
		return "", false
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir, true
}
