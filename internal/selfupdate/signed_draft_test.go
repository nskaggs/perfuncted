package selfupdate

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// This uses genuine draft bytes and the shipped verifier, with a local
// transport for otherwise-inaccessible draft assets. No production endpoint
// override, fixture signing key or fake provenance verifier is needed.
func TestSignedDraftUpdate(t *testing.T) {
	path, tag, proof := os.Getenv("PF_RELEASE_ARTIFACT"), os.Getenv("PF_RELEASE_TAG"), os.Getenv("PF_RELEASE_ATTESTATION")
	source, arch := os.Getenv("PF_RELEASE_COMMIT"), os.Getenv("PF_RELEASE_ARCH")
	if path == "" && tag == "" && proof == "" {
		t.Skip("requires a signed draft")
	}
	if path == "" || proof == "" || !stableVersion(tag) || len(source) != 40 || arch != runtime.GOARCH {
		t.Fatal("incomplete or non-native draft fixture")
	}
	data, verifier, binary := inspectPackagedArchive(t, path, arch)
	bundle, err := os.ReadFile(proof)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	dir := privateInstallDir(t)
	target := filepath.Join(dir, "pf")
	old := []byte("#!/bin/sh\nprintf 'pf 0.0.0\\n'\n")
	if err = os.WriteFile(target, old, 0700); err != nil {
		t.Fatal(err)
	}
	held, err := openInstallDir(target)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	lock, err := lockAt(held, target)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	asset := filepath.Base(path)
	verify := func(ctx context.Context, path, tag, source, name string, digest []byte) error {
		return verifyWith(ctx, verifier, "", path, tag, source, name, digest)
	}
	for _, tamper := range []bool{true, false} {
		archive := data
		if tamper {
			archive = append(bytes.Clone(data), byte(0))
		}
		client := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			base := repoURL + "/releases/download/" + tag + "/"
			switch r.URL.String() {
			case base + asset:
				return response(archive), nil
			case base + attestationName:
				return response(bundle), nil
			default:
				t.Fatalf("unexpected draft request %s", r.URL)
				return nil, nil
			}
		})}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		err = install(ctx, client, held, target, tag, source, asset, verify, safeTargetAt)
		cancel()
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if tamper {
			if err == nil || !strings.Contains(err.Error(), "attestation verification failed") || !bytes.Equal(got, old) {
				t.Fatalf("tampered draft replaced installed binary or failed for wrong reason: %v", err)
			}
		} else if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("genuine signed draft installation failed: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 2 || entries[0].Name() != "pf" || entries[1].Name() != "pf.update.lock" {
			t.Fatalf("update left unexpected staging entries: %v", entries)
		}
	}
	out, err := runProbe(t.Context(), target, "version")
	if err != nil || strings.SplitN(string(out), "\n", 2)[0] != "pf "+strings.TrimPrefix(tag, "v") {
		t.Fatalf("updated executable version: %q %v", out, err)
	}
}
