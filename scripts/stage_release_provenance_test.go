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
	for _, missing := range []string{"", "arm64", "flatpak", "deb", "rpm", "arch", "source"} {
		t.Run("missing-"+missing, func(t *testing.T) {
			dir := t.TempDir()
			assets := map[string]string{"checksums.txt": "fixture", "perfuncted.flatpak": "flatpak bytes"}
			packages := map[string]string{"perfuncted_2.3.0_amd64.deb": "deb", "perfuncted_2.3.0_arm64.deb": "deb", "perfuncted-2.3.0-1.x86_64.rpm": "rpm", "perfuncted-2.3.0-1.aarch64.rpm": "rpm", "perfuncted-2.3.0-1-x86_64.pkg.tar.zst": "arch", "perfuncted-2.3.0-1-aarch64.pkg.tar.zst": "arch", "perfuncted-2.3.0.tar.gz": "source"}
			for name, kind := range packages {
				if kind == missing {
					continue
				}
				assets[name] = name + " fixture"
				if err := os.WriteFile(filepath.Join(dir, name), []byte(assets[name]), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, arch := range []string{"amd64", "arm64"} {
				if arch == missing {
					continue
				}
				path := filepath.Join(dir, "perfuncted_2.3.0_linux_"+arch+".tar.gz")
				makeReleaseArchive(t, path, arch+" binary")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				assets[filepath.Base(path)] = string(data)
				assets["pf-linux-"+arch] = arch + " binary"
			}
			for _, asset := range []string{"checksums.txt", "perfuncted.flatpak"} {
				if missing == "flatpak" && asset == "perfuncted.flatpak" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, asset), []byte(assets[asset]), 0600); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(dir, "subjects")
			cmd := exec.CommandContext(t.Context(), "bash", "stage_release_provenance.sh", "v2.3.0", dir, filepath.Join(dir, "perfuncted.flatpak"), out)
			output, err := cmd.CombinedOutput()
			if missing != "" {
				if err == nil {
					t.Fatalf("accepted missing %s: %s", missing, output)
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
