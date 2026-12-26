package selfupdate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Notify prints a best-effort update notice in an interactive terminal.
func Notify(ctx context.Context, current, builtBy string) {
	if builtBy != "goreleaser" || !interactive(os.Stdin, os.Stdout, os.Stderr) {
		return
	}
	current = versionTag(current)
	if !stableVersion(current) || ctx.Err() != nil {
		return
	}
	target, err := Target(builtBy)
	if err != nil || !claimCheck(target) {
		return
	}
	notifyLatest(ctx, os.Stderr, httpClient(), current)
}

func interactive(in, out, diagnostics *os.File) bool {
	if os.Getenv("PF_NO_UPDATE_CHECK") == "1" || os.Getenv("CI") != "" {
		return false
	}
	for _, f := range []*os.File{in, out, diagnostics} {
		if _, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS); err != nil {
			return false
		}
	}
	return true
}

// The installer creates an empty lock. The first check marks it, then its
// modification time throttles attempts, including failures. Release the lock
// before contacting GitHub so a slow connection never blocks an upgrade.
func claimCheck(target string) bool {
	dir, err := openInstallDir(target)
	if err != nil {
		return false
	}
	defer dir.Close()
	lock, err := lockAt(dir, target)
	if err != nil {
		return false
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil {
		return false
	}
	if info.Size() == 0 {
		_, err = lock.Write([]byte{'\n'})
		return err == nil
	}
	return time.Since(info.ModTime()) >= 24*time.Hour && unix.Futimes(int(lock.Fd()), nil) == nil
}

func notifyLatest(ctx context.Context, out io.Writer, client *http.Client, current string) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if tag, newer, err := availableRelease(ctx, client, current); err == nil && newer {
		_, _ = fmt.Fprintf(out, "Update available: %s → %s. Run 'pf update'.\n",
			strings.TrimPrefix(current, "v"), strings.TrimPrefix(tag, "v"))
	}
}
