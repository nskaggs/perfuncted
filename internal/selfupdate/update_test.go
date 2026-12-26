package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStableVersion(t *testing.T) {
	for _, v := range []string{"v2.2.0", "v10.1.0"} {
		if !stableVersion(v) {
			t.Errorf("rejected %s", v)
		}
	}
	for _, v := range []string{"v2", "v2.2", "v2.2.0-rc.1", "v2.2.0+build", "v02.1.0", "../../evil", ""} {
		if stableVersion(v) {
			t.Errorf("accepted %q", v)
		}
	}
}

func TestDownloadLimitAndHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("abcd"))
	}))
	defer server.Close()
	for _, p := range []string{"/", "/error"} {
		var b strings.Builder
		if err := get(t.Context(), server.Client(), server.URL+p, &b, 3); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
}

func TestAssetName(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		if s, err := assetName("v2.3.0", arch); err != nil || s != "perfuncted_2.3.0_linux_"+arch+".tar.gz" {
			t.Fatalf("%s %v", s, err)
		}
	}
	if _, err := assetName("v2.3.0", "386"); err == nil {
		t.Fatal("unsupported architecture")
	}
	if _, err := assetName("../bad", "amd64"); err == nil {
		t.Fatal("invalid tag")
	}
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(data []byte) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}
}

func TestLatestStableMetadata(t *testing.T) {
	for _, item := range []struct {
		body string
		ok   bool
	}{
		{`{"tag_name":"v2.3.0","draft":false,"prerelease":false}`, true},
		{`{"tag_name":"v2.3.0","draft":true}`, false},
		{`{"tag_name":"v2.3.0-rc.1","prerelease":true}`, false},
		{`{"tag_name":"../bad"}`, false},
	} {
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != releaseAPI {
				t.Fatal(r.URL)
			}
			return response([]byte(item.body)), nil
		})}
		if _, err := latest(t.Context(), client); (err == nil) != item.ok {
			t.Errorf("metadata %s: %v", item.body, err)
		}
	}
}

func releaseMetadata(t *testing.T, tag string) []byte {
	t.Helper()
	asset, err := assetName(tag, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(fmt.Sprintf(`{"tag_name":%q,"assets":[{"name":%q,"state":"uploaded"},{"name":%q,"state":"uploaded"}]}`, tag, asset, attestationName))
}

func TestCheckRejectsIncompleteAssets(t *testing.T) {
	asset, err := assetName("v2.3.0", runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"tag_name":"v2.3.0"}`,
		fmt.Sprintf(`{"tag_name":"v2.3.0","assets":[{"name":%q,"state":"uploaded"}]}`, asset),
		fmt.Sprintf(`{"tag_name":"v2.3.0","assets":[{"name":%q,"state":"new"},{"name":%q,"state":"uploaded"}]}`, asset, attestationName),
	} {
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != releaseAPI {
				t.Fatalf("unexpected download: %s", r.URL)
			}
			return response([]byte(body)), nil
		})}
		var out bytes.Buffer
		if err := checkLatest(t.Context(), &out, client, "v2.2.0", true); err == nil || out.Len() != 0 {
			t.Fatalf("advertised incomplete update: %q %v", out.String(), err)
		}
	}
}

func TestCheckOnlyAndNoDowngrade(t *testing.T) {
	const current = "v2.3.0"
	for _, latestTag := range []string{"v2.2.0", current, "v3.0.0"} {
		var out bytes.Buffer
		calls := 0
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != releaseAPI {
				t.Fatalf("check downloaded an artifact: %s", r.URL)
			}
			return response(releaseMetadata(t, latestTag)), nil
		})}
		if err := checkLatest(t.Context(), &out, client, current, true); err != nil || calls != 1 || !strings.Contains(out.String(), latestTag) {
			t.Fatalf("check latest %s: %v %s", latestTag, err, out.String())
		}
		if strings.Contains(out.String(), "pf update") != (latestTag == "v3.0.0") {
			t.Fatalf("unexpected upgrade hint: %q", out.String())
		}
		if latestTag == "v3.0.0" {
			out.Reset()
			if err := checkLatest(t.Context(), &out, client, current, false); err != nil || out.String() != "pf v3.0.0 is available (installed v2.3.0)\n" {
				t.Fatalf("unsupported installation: %q %v", out.String(), err)
			}
		} else {
			out.Reset()
			if err := updateLatest(t.Context(), &out, client, current, filepath.Join(t.TempDir(), "pf"), nil); err != nil || calls != 2 {
				t.Fatalf("attempted non-upgrade %s: %v", latestTag, err)
			}
		}
	}
}

type member struct {
	name, body string
	kind       byte
}

func archiveFixture(t *testing.T, members ...member) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Mode: 0755, Typeflag: m.kind, Size: int64(len(m.body))}
		if m.kind == tar.TypeSymlink {
			h.Linkname = "/other/pf"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestArchiveExtraction(t *testing.T) {
	pf := member{"pf", "binary", tar.TypeReg}
	for _, tc := range []struct {
		name    string
		members []member
		ok      bool
	}{
		{"valid", []member{{"README.md", "docs", tar.TypeReg}, pf}, true},
		{"missing", []member{{"other", "data", tar.TypeReg}}, false},
		{"duplicate", []member{pf, pf}, false},
		{"symlink", []member{{"pf", "", tar.TypeSymlink}}, false},
		{"nested", []member{{"nested/pf", "binary", tar.TypeReg}}, false},
		{"empty", []member{{"pf", "", tar.TypeReg}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := extractBinary(t.Context(), bytes.NewReader(archiveFixture(t, tc.members...)), &out)
			if (err == nil) != tc.ok || (tc.ok && out.String() != "binary") {
				t.Fatalf("extract: %v %q", err, out.String())
			}
		})
	}
}

func TestVerifiedUpdateReplacement(t *testing.T) {
	const tag = "v2.3.0"
	asset, err := assetName(tag, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, version           string
		reject, changed, cancel bool
	}{
		{"success", "2.3.0", false, false, false},
		{"replaced archive path", "2.3.0", false, false, false},
		{"untrusted", "2.3.0", true, false, false},
		{"wrong version", "2.2.0", false, false, false},
		{"changed target", "2.3.0", false, true, false},
		{"canceled", "2.3.0", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateInstallDir(t)
			target := filepath.Join(dir, "pf")
			if err := os.WriteFile(target, []byte("original"), 0700); err != nil {
				t.Fatal(err)
			}
			executable := "#!/bin/sh\nprintf 'pf " + tc.version + "\\n'\n"
			data := archiveFixture(t, member{"pf", executable, tar.TypeReg})
			want := sha256.Sum256(data)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			verified := false
			client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
				base := repoURL + "/releases/download/" + tag + "/"
				switch r.URL.String() {
				case base + asset:
					return response(data), nil
				case base + attestationName:
					return response([]byte("fixture attestation")), nil
				default:
					t.Fatalf("unexpected URL %s", r.URL)
					return nil, nil
				}
			})}
			verify := func(_ context.Context, proof, actualTag, source, name string, digest []byte) error {
				verified = true
				body, readErr := os.ReadFile(proof)
				if readErr != nil || string(body) != "fixture attestation" || actualTag != tag || source != strings.Repeat("a", 40) || name != asset || !bytes.Equal(digest, want[:]) {
					t.Fatalf("wrong verification input: %s %s %v", actualTag, name, readErr)
				}
				// No candidate has executable permissions before verification.
				work := filepath.Dir(proof)
				workInfo, statErr := os.Stat(work)
				if statErr != nil || workInfo.Mode().Perm() != 0700 {
					t.Fatal("staging is not private")
				}
				entries, listErr := os.ReadDir(work)
				if listErr != nil {
					t.Fatal(listErr)
				}
				for _, e := range entries {
					info, infoErr := e.Info()
					if infoErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 != 0 {
						t.Fatal("unverified executable was staged")
					}
					path := filepath.Join(work, e.Name())
					if tc.name == "replaced archive path" && path != proof {
						if renameErr := os.Rename(path, path+".old"); renameErr != nil {
							t.Fatal(renameErr)
						}
						bad := archiveFixture(t, member{"pf", "#!/bin/sh\nprintf 'pf 2.3.0\\n'\n# unverified replacement\n", tar.TypeReg})
						if writeErr := os.WriteFile(path, bad, 0600); writeErr != nil {
							t.Fatal(writeErr)
						}
					}
				}
				if tc.reject {
					return errors.New("untrusted")
				}
				return nil
			}
			validate := func(held *os.File, path string) error {
				if path != target || !verified {
					t.Fatal("replacement validation was premature")
				}
				if tc.changed {
					return errors.New("target changed")
				}
				if tc.cancel {
					cancel()
				}
				return safeTargetAt(held, path)
			}
			held, openErr := openInstallDir(target)
			if openErr != nil {
				t.Fatal(openErr)
			}
			defer held.Close()
			err := install(ctx, client, held, target, tag, strings.Repeat("a", 40), asset, verify, validate)
			success := tc.name == "success" || tc.name == "replaced archive path"
			if !verified || (err == nil) != success {
				t.Fatalf("install: %v verified=%v", err, verified)
			}
			expected := "original"
			if success {
				expected = executable
			}
			body, err := os.ReadFile(target)
			if err != nil || string(body) != expected {
				t.Fatalf("target changed incorrectly: %q %v", body, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("staging files leaked: %v %v", entries, err)
			}
		})
	}
}

func privateInstallDir(t *testing.T) string {
	t.Helper()
	// testing.TempDir creates a numbered directory with mode 0777 before
	// applying umask; a permissive test runner must not weaken this fixture.
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "bin")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUnsafeTargetAndConcurrentLock(t *testing.T) {
	dir := privateInstallDir(t)
	target := filepath.Join(dir, "pf")
	if err := os.WriteFile(target, []byte("pf"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := safeTarget(target); err != nil {
		t.Fatal(err)
	}
	held, err := openInstallDir(target)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	l, err := lockAt(held, target)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if second, secondErr := lockAt(held, target); secondErr == nil {
		_ = second.Close()
		t.Fatal("second update acquired an existing lock")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := safeTarget(link); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.Chmod(target, 0777); err != nil {
		t.Fatal(err)
	}
	if err := safeTarget(target); err == nil {
		t.Fatal("accepted writable-by-others target")
	}
}

func TestUnsafeInstallAncestors(t *testing.T) {
	dir := privateInstallDir(t)
	target := filepath.Join(dir, "pf")
	if err := os.WriteFile(target, []byte("pf"), 0700); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(dir)
	link := filepath.Join(parent, "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := safeTarget(filepath.Join(link, "pf")); err == nil {
		t.Fatal("accepted symlinked ancestor")
	}
	if err := os.Chmod(parent, 0777); err != nil {
		t.Fatal(err)
	}
	if err := safeTarget(target); err == nil {
		t.Fatal("accepted untrusted writable ancestor")
	}
}

func TestRedirectPolicy(t *testing.T) {
	for _, address := range []string{"http://github.com", "https://github.com.evil.invalid", "https://user@github.com", "https://github.com:8443"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = httpClient().CheckRedirect(req, nil); err == nil {
			t.Fatalf("accepted redirect %s", address)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://release-assets.githubusercontent.com/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = httpClient().CheckRedirect(req, nil); err != nil {
		t.Fatal(err)
	}
}
