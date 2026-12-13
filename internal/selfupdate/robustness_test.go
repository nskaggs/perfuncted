package selfupdate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSourceCommit(t *testing.T) {
	valid := strings.Repeat("a", 40)
	for _, body := range []string{valid + "\n", "", strings.Repeat("A", 40), strings.Repeat("a", 39), strings.Repeat("g", 40), strings.Repeat("a", 129)} {
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != commitAPI+"v2.3.0" || r.Header.Get("Accept") != "application/vnd.github.sha" {
				t.Fatalf("incorrect commit request: %s %q", r.URL, r.Header.Get("Accept"))
			}
			return response([]byte(body)), nil
		})}
		got, err := sourceCommit(t.Context(), client, "v2.3.0")
		if body == valid+"\n" {
			if err != nil || got != valid {
				t.Fatalf("source commit: %q %v", got, err)
			}
		} else if err == nil {
			t.Fatalf("accepted invalid source %q", body)
		}
	}
}

type cancelWriter struct {
	cancel  context.CancelFunc
	written int
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	w.written += len(p)
	w.cancel()
	return len(p), nil
}

type cancelReader struct {
	cancel context.CancelFunc
	src    io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	r.cancel()
	return n, err
}
func TestExtractionCancellation(t *testing.T) {
	body := strings.Repeat("a", 2<<20)
	archive := archiveFixture(t, member{"pf", body, tar.TypeReg})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dst := &cancelWriter{cancel: cancel}
	if err := extractBinary(ctx, bytes.NewReader(archive), dst); !errors.Is(err, context.Canceled) || dst.written <= 0 || dst.written >= len(body) {
		t.Fatalf("extraction cancellation: wrote %d, err=%v", dst.written, err)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "pf")
	if err := os.WriteFile(target, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	if _, err := prepareExecutable(ctx2, cancelReader{cancel2, bytes.NewReader(archive)}, dir, "v2.3.0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("staging cancellation: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "pf" {
		t.Fatalf("staging leaked: %v %v", files, err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "original" {
		t.Fatalf("target changed: %q %v", got, err)
	}
}
func TestProbeOutputLimit(t *testing.T) {
	for _, script := range []string{"head -c 65537 /dev/zero", "head -c 65537 /dev/zero >&2"} {
		if _, err := runProbe(t.Context(), "/bin/sh", "-c", script); err == nil || !strings.Contains(err.Error(), "output exceeds limit") {
			t.Fatalf("output bound: %v", err)
		}
	}
	out, err := runProbe(t.Context(), "/bin/sh", "-c", "printf good; printf diagnostic >&2")
	if err != nil || string(out) != "good" {
		t.Fatalf("probe output: %q %v", out, err)
	}
}

func TestLockedDirectoryReplacement(t *testing.T) {
	dir := privateInstallDir(t)
	target := filepath.Join(dir, "pf")
	if err := os.WriteFile(target, []byte("original"), 0700); err != nil {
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
	stage := filepath.Join(dir, "candidate")
	if err := os.WriteFile(stage, []byte("candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("new directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if another, err := lockAt(held, target); err == nil {
		another.Close()
		t.Fatal("held-directory lock was lost")
	}
	err = publishExecutable(t.Context(), held, dir, stage, target, safeTargetAt)
	if err == nil || !strings.Contains(err.Error(), "directory changed") {
		t.Fatalf("directory replacement: %v", err)
	}
	for path, want := range map[string]string{target: "new directory", filepath.Join(dir+".old", "pf"): "original"} {
		body, err := os.ReadFile(path)
		if err != nil || string(body) != want {
			t.Fatalf("target %s changed: %q %v", path, body, err)
		}
	}
}
