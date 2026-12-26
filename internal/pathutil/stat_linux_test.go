package pathutil

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestStatMatchesSyscallAtPathBoundary(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("target", nil, 0700); err != nil {
		t.Fatal(err)
	}
	// Short paths need room for a terminating NUL in the stack buffer.
	limit := len(unix.RawSockaddrUnix{}.Path)
	for _, size := range []int{1, limit - 1, limit, limit + 1} {
		link := strings.Repeat("a", size)
		if err := os.Symlink("target", link); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{link, link + "\x00suffix", strings.Repeat("b", size)} {
			var got, want syscall.Stat_t
			wantErr := syscall.Stat(path, &want)
			if err := Stat(path, &got); !errors.Is(err, wantErr) {
				t.Fatalf("Stat(%q) error = %v, want %v", path, err, wantErr)
			}
			if wantErr == nil && (got.Dev != want.Dev || got.Ino != want.Ino || got.Mode != want.Mode) {
				t.Fatalf("Stat(%q) returned different file identity or mode", path)
			}
		}
	}
}
