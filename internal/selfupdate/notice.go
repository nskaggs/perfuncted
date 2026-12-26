package selfupdate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

// Notify prints a best-effort update notice in an interactive terminal.
// With repeat enabled, a fresh cached update is shown between daily checks.
func Notify(ctx context.Context, current, builtBy string, repeat bool) {
	if builtBy != "goreleaser" || !interactive(os.Stdin, os.Stdout, os.Stderr) {
		return
	}
	current = versionTag(current)
	if !stableVersion(current) || ctx.Err() != nil {
		return
	}
	target, err := Target(builtBy)
	if err != nil {
		return
	}
	notifyLatest(ctx, os.Stderr, httpClient(), target, current, repeat)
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

func notifyLatest(ctx context.Context, out io.Writer, client *http.Client, target, current string, repeat bool) {
	if tag := noticeTag(ctx, client, target, current, repeat); tag != "" {
		_, _ = fmt.Fprintf(out, "Update available: %s → %s. Run 'pf update'.\n",
			strings.TrimPrefix(current, "v"), strings.TrimPrefix(tag, "v"))
	}
}

// An empty lock is a fresh install. A newline marks an attempt, optionally
// preceded by a newer stable tag. Only automatic checks write this file.
func noticeTag(ctx context.Context, client *http.Client, target, current string, repeat bool) string {
	dir, err := openInstallDir(target)
	if err != nil {
		return ""
	}
	defer dir.Close()
	lock, err := lockAt(dir, target)
	if err != nil {
		return ""
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil {
		return ""
	}
	age := time.Since(info.ModTime())
	if info.Size() == 0 || age < 0 || age >= 24*time.Hour {
		return refreshNotice(ctx, client, lock, current)
	}
	if !repeat || info.Size() <= 1 || info.Size() > 128 {
		return ""
	}
	data := make([]byte, info.Size())
	if _, err = io.ReadFull(lock, data); err != nil {
		return ""
	}
	tag, complete := strings.CutSuffix(string(data), "\n")
	if !complete || !stableVersion(tag) || semver.Compare(tag, current) <= 0 {
		return ""
	}
	return tag
}

// Discard stale results before fetching. Release the lock during the request
// so an automatic check never waits on the network while holding up an update.
func refreshNotice(ctx context.Context, client *http.Client, lock *os.File, current string) string {
	if lock.Truncate(0) != nil {
		return ""
	}
	if _, err := lock.WriteAt([]byte{'\n'}, 0); err != nil {
		return ""
	}
	claim, err := lock.Stat()
	if err != nil || unix.Flock(int(lock.Fd()), unix.LOCK_UN) != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	tag, newer, err := availableRelease(ctx, client, current)
	if err != nil || !newer || unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return ""
	}
	info, err := lock.Stat()
	if err != nil || info.Size() != 1 || !info.ModTime().Equal(claim.ModTime()) {
		return ""
	}
	_, _ = lock.WriteAt([]byte(tag+"\n"), 0)
	return tag
}
