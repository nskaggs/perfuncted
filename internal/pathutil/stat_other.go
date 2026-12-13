//go:build !linux || (!amd64 && !arm64)

package pathutil

import "syscall"

// Stat follows symlinks like syscall.Stat.
func Stat(path string, info *syscall.Stat_t) error {
	return syscall.Stat(path, info)
}
