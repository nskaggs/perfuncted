package selfupdate

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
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

func TestClaimDailyCheck(t *testing.T) {
	target := filepath.Join(privateInstallDir(t), "pf")
	if !claimCheck(target) || claimCheck(target) {
		t.Fatal("expected only the first check to proceed")
	}
	yesterday := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(target+".update.lock", yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	if !claimCheck(target) || claimCheck(target) {
		t.Fatal("expected one new attempt after 24 hours")
	}
}

func TestNotifyLatest(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"upgrade", releaseMetadata(t, "v2.3.3"), "pf v2.3.3 is available. Run 'pf update' to upgrade.\n"},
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
			notifyLatest(t.Context(), &out, client, "v2.3.0")
			if out.String() != tc.want {
				t.Fatalf("notice %q, want %q", out.String(), tc.want)
			}
		})
	}
}
