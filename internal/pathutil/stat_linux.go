//go:build linux && (amd64 || arm64)

// Package pathutil provides filesystem checks for socket and executable discovery.
package pathutil

import (
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Stat follows symlinks like syscall.Stat and borrows stack storage for short paths.
func Stat(path string, info *syscall.Stat_t) error {
	var name [len(unix.RawSockaddrUnix{}.Path)]byte
	if len(path) >= len(name) {
		return syscall.Stat(path, info)
	}
	if strings.IndexByte(path, 0) >= 0 {
		return syscall.EINVAL
	}
	copy(name[:], path)
	dir := unix.AT_FDCWD
	_, _, errno := syscall.Syscall6(unix.SYS_NEWFSTATAT, uintptr(dir),
		uintptr(unsafe.Pointer(&name[0])), uintptr(unsafe.Pointer(info)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
