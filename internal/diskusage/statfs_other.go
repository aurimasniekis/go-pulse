//go:build !linux && !darwin

package diskusage

import "errors"

func statfs(string) (int64, int64, error) {
	return 0, 0, errors.New("filesystem statistics are not supported on this platform")
}
