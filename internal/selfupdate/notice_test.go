package selfupdate

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInteractiveNotice(t *testing.T) {
	tty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no private pseudo-terminal: %v", err)
	}
	defer tty.Close()
	file, err := os.CreateTemp(t.TempDir(), "redirect")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	t.Setenv("CI", "")
	t.Setenv("PF_NO_UPDATE_CHECK", "")
	if !interactive(tty, tty, tty) {
		t.Fatal("interactive terminal skipped")
	}
	if interactive(file, tty, tty) || interactive(tty, file, tty) || interactive(tty, tty, file) {
		t.Fatal("redirected version would check for updates")
	}
	t.Setenv("CI", "true")
	if interactive(tty, tty, tty) {
		t.Fatal("CI would check for updates")
	}
	t.Setenv("CI", "")
	t.Setenv("PF_NO_UPDATE_CHECK", "1")
	if interactive(tty, tty, tty) {
		t.Fatal("opt-out ignored")
	}
}

func TestDailyNoticeCache(t *testing.T) {
	target := filepath.Join(privateInstallDir(t), "pf")
	path := target + ".update.lock"
	calls := 0
	client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			return nil, errors.New("offline")
		}
		// A second invocation can acquire the lock during the network call
		// but must see only the pending attempt.
		if got := noticeTag(r.Context(), nil, target, "v2.3.0", true); got != "" {
			t.Fatalf("unexpected pending notice %q", got)
		}
		return response(releaseMetadata(t, "v2.3.3")), nil
	})}
	check := func(current string, repeat bool, want string) {
		t.Helper()
		if got := noticeTag(t.Context(), client, target, current, repeat); got != want {
			t.Fatalf("current %s, repeat %t: got %q, want %q", current, repeat, got, want)
		}
	}
	check("v2.3.0", false, "v2.3.3")
	for range 2 {
		check("v2.3.0", false, "")
		check("v2.3.0", true, "v2.3.3")
	}
	check("v2.3.3", true, "")
	check("v2.4.0", true, "")
	if calls != 1 {
		t.Fatalf("got %d requests before expiry, want 1", calls)
	}
	for _, offset := range []time.Duration{-25 * time.Hour, time.Hour} {
		stamp := time.Now().Add(offset)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		before := calls
		check("v2.3.0", true, "")
		check("v2.3.0", true, "")
		if calls != before+1 {
			t.Fatalf("timestamp offset %s: got %d requests after offline refresh, want 1", offset, calls-before)
		}
	}
}

func TestNoticeCacheValidation(t *testing.T) {
	target := filepath.Join(privateInstallDir(t), "pf")
	for _, value := range []string{"\n", "v3.0.0", "v3.0.0-rc.1\n", "v3.0.0\ntext\n", "v3.0.0\x1b\n", "v" + strings.Repeat("9", 128) + ".0.0\n"} {
		if err := os.WriteFile(target+".update.lock", []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if got := noticeTag(t.Context(), nil, target, "v2.3.0", true); got != "" {
			t.Fatalf("accepted invalid cache %q", got)
		}
	}
}

func TestNoticeRefreshReleasesLockAndRespectsChangedCache(t *testing.T) {
	target := filepath.Join(privateInstallDir(t), "pf")
	dir, err := openInstallDir(target)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	client := &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
		lock, lockErr := lockAt(dir, target)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		defer lock.Close()
		if _, writeErr := lock.WriteAt([]byte("v2.4.0\n"), 0); writeErr != nil {
			t.Fatal(writeErr)
		}
		return response(releaseMetadata(t, "v2.3.3")), nil
	})}
	if got := noticeTag(t.Context(), client, target, "v2.3.0", true); got != "" {
		t.Fatalf("late result %q", got)
	}
	if got := noticeTag(t.Context(), client, target, "v2.3.0", true); got != "v2.4.0" {
		t.Fatalf("lost newer notice: %q", got)
	}
}

func TestNotifyLatest(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"upgrade", releaseMetadata(t, "v2.3.3"), "Update available: 2.3.0 → 2.3.3. Run 'pf update'.\n"},
		{"current", releaseMetadata(t, "v2.3.0"), ""},
		{"older", releaseMetadata(t, "v2.2.0"), ""},
		{"incomplete", []byte(`{"tag_name":"v2.3.3"}`), ""},
		{"prerelease", []byte(`{"tag_name":"v2.3.3-rc.1","prerelease":true}`), ""},
		{"offline", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) > 500*time.Millisecond || r.URL.String() != releaseAPI {
					t.Fatalf("unexpected notice request %s, deadline %v", r.URL, deadline)
				}
				if tc.body == nil {
					return nil, errors.New("offline")
				}
				return response(tc.body), nil
			})}
			target := filepath.Join(privateInstallDir(t), "pf")
			notifyLatest(t.Context(), &out, client, target, "v2.3.0", true)
			if out.String() != tc.want {
				t.Fatalf("notice %q, want %q", out.String(), tc.want)
			}
		})
	}
}
