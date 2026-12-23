// Package check_module_consumer verifies the shipped module boundary.
package check_module_consumer

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"
)

func TestPublishedModuleConsumer(t *testing.T) {
	if testing.Short() {
		t.Skip("module archive and downstream compile are an explicit release gate")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	revision, err := exec.CommandContext(t.Context(), "git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("resolve module source revision: %v", err)
	}
	commit := strings.TrimSpace(string(revision))
	tmp := t.TempDir()
	const path = "github.com/nskaggs/perfuncted/v2"
	// Each invocation uses a different synthetic prerelease to avoid reusing a
	// previously cached module zip or altering the real release's identity.
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	version := "v2.999.0-consumer." + hex.EncodeToString(nonce[:])
	proxy := filepath.Join(tmp, "proxy", filepath.FromSlash(path), "@v")
	if err := os.MkdirAll(proxy, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, content []byte) {
		t.Helper()
		if err := os.WriteFile(name, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Package the committed source with the same module zip rules Go uses
	// for Git revisions. The checkout can also contain benchmark artifacts.
	archive, err := os.Create(filepath.Join(proxy, version+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	zipErr := zip.CreateFromVCS(archive, module.Version{Path: path, Version: version}, root, commit, "")
	closeErr := archive.Close()
	if zipErr != nil || closeErr != nil {
		t.Fatalf("create module archive: %v; close: %v", zipErr, closeErr)
	}
	mod, err := exec.CommandContext(t.Context(), "git", "-C", root, "show", commit+":go.mod").Output()
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(proxy, version+".mod"), mod)
	info, err := json.Marshal(struct {
		Version string
		Time    time.Time
	}{version, time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(proxy, version+".info"), info)
	consumer := filepath.Join(tmp, "consumer")
	if err := os.Mkdir(consumer, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(consumer, "go.mod"), []byte("module example.invalid/perfuncted-consumer\n\ngo 1.27.5\n\nrequire "+path+" "+version+"\n"))
	// Compile the caller's targeting and observation journey against the
	// archive. Imports alone would miss a change in public method signatures.
	write(filepath.Join(consumer, "consumer.go"), []byte(`package consumer

import (
	"context"
	"image"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/accessibility"
	_ "github.com/nskaggs/perfuncted/v2/input"
	_ "github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

func Save(ctx context.Context, s *perfuncted.Session) (accessibility.ActionReceipt, perfuncted.WaitEvidence, error) {
	w, err := s.WithContext(ctx).Windows().Find(window.Title("Editor"))
	if err != nil {
		return accessibility.ActionReceipt{}, perfuncted.WaitEvidence{}, err
	}
	return w.Locator(accessibility.Selector{NameExact: "Save", RoleExact: "button"}).
		ClickAndWait(w.TextContains("Saved"))
}

func ClickPixel(ctx context.Context, w *perfuncted.Window, capture screen.WindowCapture, pixel image.Point) error {
	return w.WithContext(ctx).ClickCaptured(capture, pixel, 1)
}

func Latest(ctx context.Context, s *perfuncted.Session, name string) (*perfuncted.FrameStream, error) {
	return s.Screen().WithContext(ctx).Latest(name)
}

func Watch(ctx context.Context, s *perfuncted.Session) (*perfuncted.ScreenWatch, error) {
	return s.Screen().WithContext(ctx).Watch()
}
`))
	localProxy := (&url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(tmp, "proxy"))}).String()
	sharedCache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Use existing dependency downloads as a file proxy. The temporary module
	// cache owns the synthetic release and is removed with the fixture.
	downloads := filepath.Join(strings.TrimSpace(string(sharedCache)), "cache", "download")
	cachedProxy := (&url.URL{Scheme: "file", Path: filepath.ToSlash(downloads)}).String()
	fallback, err := exec.Command("go", "env", "GOPROXY").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Only the synthetic candidate bypasses the public checksum database.
	// Ordinary dependencies retain the normal proxy/checksum configuration.
	command := exec.Command("go", "test", "-modcacherw", "-mod=mod", "-run", "^$", "./...")
	command.Dir = consumer
	command.Env = append(os.Environ(), "GOWORK=off", "GOMODCACHE="+filepath.Join(tmp, "modcache"), "GOPROXY="+localProxy+","+cachedProxy+","+strings.TrimSpace(string(fallback)), "GONOPROXY=none", "GONOSUMDB="+path)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("external module consumer failed: %v\n%s", err, output)
	}
	// Go-installed CLI binaries have no GoReleaser ldflags. Confirm that their
	// version command instead reports the published module version.
	bin := filepath.Join(tmp, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	install := exec.Command("go", "install", "-modcacherw", path+"/cmd/pf@"+version)
	install.Dir = consumer
	install.Env = append(install.Env, command.Env...)
	install.Env = append(install.Env, "GOBIN="+bin)
	if output, err := install.CombinedOutput(); err != nil {
		t.Fatalf("external module CLI install failed: %v\n%s", err, output)
	}
	output, err := exec.Command(filepath.Join(bin, "pf"), "version").CombinedOutput()
	if err != nil {
		t.Fatalf("installed pf version failed: %v\n%s", err, output)
	}
	wantVersion := "pf " + strings.TrimPrefix(version, "v") + "\n"
	if !strings.HasPrefix(string(output), wantVersion) {
		t.Fatalf("installed module version = %q, want prefix %q", output, wantVersion)
	}
}
