//go:build !linux

package states

import "testing"

// memDir reports no memory filesystem outside Linux: the caller falls back to a directory on disk.
func memDir(testing.TB) (string, bool) { return "", false }
