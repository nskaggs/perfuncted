package executil

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/nskaggs/perfuncted/v2/internal/pathutil"
	"golang.org/x/sys/unix"
)

// LookPath resolves an executable and lets tests override helper discovery
// for hermetic behavior.
var LookPath = lookPath

// CommandContext is a variable indirection for exec.CommandContext so tests
// can override command execution behavior if needed.
var CommandContext = exec.CommandContext

// Search absolute directories without allocating file metadata or path errors.
// Use the same effective access check as os/exec. Leave relative paths and
// ambiguous results to LookPath, including ErrDot and permission fallbacks.
func lookPath(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	var scratch [256]byte
	// Reuse the path storage across misses. Longer paths can grow normally.
	buf := scratch[:0]
	for dir := range strings.SplitSeq(os.Getenv("PATH"), ":") {
		if !filepath.IsAbs(dir) {
			return exec.LookPath(name)
		}
		dir = filepath.Clean(dir)
		if dir == "/" {
			dir = ""
		}
		buf = append(buf[:0], dir...)
		buf = append(buf, '/')
		buf = append(buf, name...)
		// Stat and Faccessat borrow the path synchronously. Only the
		// successful result needs to outlive the buffer.
		path := unsafe.String(&buf[0], len(buf))
		var st syscall.Stat_t
		err := pathutil.Stat(path, &st)
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err == nil && st.Mode&syscall.S_IFMT != syscall.S_IFDIR &&
			syscall.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil {
			return string(buf), nil
		}
		return exec.LookPath(name)
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}
