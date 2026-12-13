package scripts_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func makeReleaseArchive(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	g := gzip.NewWriter(f)
	w := tar.NewWriter(g)
	if err = w.WriteHeader(&tar.Header{Name: "pf", Mode: 0755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStageReleaseProvenance(t *testing.T) {
	for _, problem := range []string{"", "arm64", "flatpak", "source", "checksums", "missing-checksum", "duplicate-checksum", "tampered", "deb", "rpm", "arch"} {
		t.Run("problem-"+problem, func(t *testing.T) {
			dir := t.TempDir()
			const source = "perfuncted-2.3.0.tar.gz"
			assets := map[string]string{source: "source bytes", "perfuncted.flatpak": "flatpak bytes"}
			var checksums strings.Builder
			for _, arch := range []string{"amd64", "arm64"} {
				name := "perfuncted_2.3.0_linux_" + arch + ".tar.gz"
				path := filepath.Join(dir, name)
				makeReleaseArchive(t, path, arch+" binary")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				assets[name] = string(data)
				assets["pf-linux-"+arch] = arch + " binary"
				if problem != "missing-checksum" || arch != "amd64" {
					fmt.Fprintf(&checksums, "%x  %s\n", sha256.Sum256(data), name)
				}
				if problem == "duplicate-checksum" && arch == "amd64" {
					fmt.Fprintf(&checksums, "%x  %s\n", sha256.Sum256(data), name)
				}
				if arch == problem {
					if err = os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			fmt.Fprintf(&checksums, "%x  %s\n", sha256.Sum256([]byte(assets[source])), source)
			assets["checksums.txt"] = checksums.String()
			for _, name := range []string{source, "checksums.txt", "perfuncted.flatpak"} {
				if (problem == "source" && name == source) || (problem == "flatpak" && name == "perfuncted.flatpak") || (problem == "checksums" && name == "checksums.txt") {
					continue
				}
				body := assets[name]
				if problem == "tampered" && name == source {
					body = "changed source"
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if ext := map[string]string{"deb": ".deb", "rpm": ".rpm", "arch": ".pkg.tar.zst"}[problem]; ext != "" {
				if err := os.WriteFile(filepath.Join(dir, "unexpected"+ext), []byte("package"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(dir, "subjects")
			cmd := exec.CommandContext(t.Context(), "bash", "stage_release_provenance.sh", "v2.3.0", dir, filepath.Join(dir, "perfuncted.flatpak"), out)
			output, err := cmd.CombinedOutput()
			if problem != "" {
				if err == nil {
					t.Fatalf("accepted %s: %s", problem, output)
				}
				if _, err = os.Stat(filepath.Join(out, "subjects.sha256")); !os.IsNotExist(err) {
					t.Fatalf("published incomplete manifest: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("stage: %v %s", err, output)
			}
			manifest, err := os.ReadFile(filepath.Join(out, "subjects.sha256"))
			if err != nil {
				t.Fatal(err)
			}
			if len(strings.Split(strings.TrimSpace(string(manifest)), "\n")) != len(assets) {
				t.Fatalf("wrong subject count: %s", manifest)
			}
			for name, body := range assets {
				digest := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(body)), name)
				if !strings.Contains(string(manifest), digest) {
					t.Errorf("missing exact digest for %s", name)
				}
				got, err := os.ReadFile(filepath.Join(out, name))
				if err != nil || string(got) != body {
					t.Errorf("subject changed: %s %v", name, err)
				}
			}
		})
	}
}
