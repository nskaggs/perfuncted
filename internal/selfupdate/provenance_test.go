package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Inspect the actual packaged pf, rather than just the local helper build.
// The verifier blob must be present byte-for-byte in the correct architecture.
func inspectPackagedArchive(t *testing.T, archive, arch string) ([]byte, string, string) {
	t.Helper()
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxBinary {
		t.Fatal("published archive exceeds updater download limit")
	}
	var executable bytes.Buffer
	if err := extractBinary(t.Context(), bytes.NewReader(data), &executable); err != nil {
		t.Fatalf("archive layout: %v", err)
	}
	elfFile, err := elf.NewFile(bytes.NewReader(executable.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer elfFile.Close()
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[arch]
	if machine == 0 || elfFile.Machine != machine || elfFile.Class != elf.ELFCLASS64 {
		t.Fatalf("wrong ELF architecture %s for %s", elfFile.Machine, arch)
	}
	blob, err := os.ReadFile(filepath.Join("build", "pf-attest-linux-"+arch+".gz"))
	if err != nil {
		t.Fatal(err)
	}
	if len(blob) == 0 || !bytes.Contains(executable.Bytes(), blob) {
		t.Fatal("shipped binary does not contain the expected verifier")
	}
	path := filepath.Join(t.TempDir(), "pf")
	if err := os.WriteFile(path, executable.Bytes(), 0700); err != nil {
		t.Fatal(err)
	}
	return data, string(blob), path
}

func TestSnapshotArchives(t *testing.T) {
	dir, version := os.Getenv("PF_SNAPSHOT_DIR"), os.Getenv("PF_SNAPSHOT_VERSION")
	if dir == "" && version == "" {
		t.Skip("requires a GoReleaser snapshot")
	}
	if dir == "" || version == "" {
		t.Fatal("incomplete snapshot fixture")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		_, _, _ = inspectPackagedArchive(t, filepath.Join(dir, "perfuncted_"+version+"_linux_"+arch+".tar.gz"), arch)
	}
}

func TestReleaseProvenance(t *testing.T) {
	path, tag, proof := os.Getenv("PF_RELEASE_ARTIFACT"), os.Getenv("PF_RELEASE_TAG"), os.Getenv("PF_RELEASE_ATTESTATION")
	source, arch, emulator := os.Getenv("PF_RELEASE_COMMIT"), os.Getenv("PF_RELEASE_ARCH"), os.Getenv("PF_RELEASE_EMULATOR")
	if path == "" && tag == "" && proof == "" {
		t.Skip("requires a release artifact and signed attestation")
	}
	if path == "" || !stableVersion(tag) || proof == "" || len(source) != 40 || arch == "" {
		t.Fatal("incomplete provenance fixture")
	}
	if arch != runtime.GOARCH && emulator == "" {
		t.Fatal("cross-architecture verifier test requires an emulator")
	}
	info, err := os.Stat(proof)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 0 || info.Size() > maxBundle {
		t.Fatal("attestation exceeds updater bundle limit")
	}
	data, verifier, binary := inspectPackagedArchive(t, path, arch)
	digest := sha256.Sum256(data)
	probeName, probeArgs := binary, []string{"version"}
	if emulator != "" {
		probeName, probeArgs = emulator, []string{binary, "version"}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	output, err := runProbe(ctx, probeName, probeArgs...)
	cancel()
	if err != nil || strings.SplitN(string(output), "\n", 2)[0] != "pf "+strings.TrimPrefix(tag, "v") {
		t.Fatalf("shipped binary version: %q %v", output, err)
	}
	check := func(expectedTag, expectedSource, name string, hash []byte, accept bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		err := verifyWith(ctx, verifier, emulator, proof, expectedTag, expectedSource, name, hash)
		if accept {
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		// Timeout, missing helper, trust service outage or crash is not a
		// successful negative policy test. Exit 1 denotes verification rejection.
		var exitErr *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("expected policy rejection, got %v", err)
		}
	}
	check(tag, source, filepath.Base(path), digest[:], true)
	badDigest := digest
	badDigest[0] ^= 0xff
	check(tag, source, filepath.Base(path), badDigest[:], false)
	check("v0.0.0", source, filepath.Base(path), digest[:], false)
	wrongSource := strings.Repeat("0", 40)
	if source == wrongSource {
		wrongSource = strings.Repeat("1", 40)
	}
	check(tag, wrongSource, filepath.Base(path), digest[:], false)
	check(tag, source, "wrong-name", digest[:], false)
}
