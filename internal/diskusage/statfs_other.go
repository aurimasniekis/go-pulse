//go:build !linux && !darwin

package diskusage

import (
	"errors"
	"io/fs"
)

func usedBytes(info fs.FileInfo) int64 { return info.Size() }

func statfs(string) (int64, int64, error) {
	return 0, 0, errors.New("filesystem statistics are not supported on this platform")
}
