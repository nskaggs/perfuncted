// Install the desktop test packages on GitHub's Ubuntu runners.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func main() {
	if err := install("/etc/apt", strings.Fields(os.Getenv("PACKAGES")), run); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args ...string) error {
	cmd := exec.Command("sudo", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

type command func(...string) error

func install(root string, packages []string, execute command) error {
	if len(packages) == 0 {
		return fmt.Errorf("empty desktop package list")
	}
	for _, pkg := range packages {
		if strings.HasPrefix(pkg, "-") {
			return fmt.Errorf("unexpected apt option %q", pkg)
		}
	}
	// Scope all three apt operations to the same Ubuntu sources. Unrelated
	// runner feeds must neither block updates nor supply desktop packages.
	sources, err := os.MkdirTemp("", "desktop-sources-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sources)
	// APT's unprivileged mirror reader must be able to traverse the
	// directory to read the public mirror list on the second attempt.
	if err := os.Chmod(sources, 0711); err != nil {
		return err
	}
	if err := copySources(root, sources, false); err != nil {
		return err
	}
	options := []string{"apt-get", "-o", "Dir::Etc::sourcelist=-", "-o", "Dir::Etc::sourceparts=" + sources}
	if err := acquire(options, packages, execute); err != nil {
		fmt.Printf("::warning::Desktop dependency acquisition failed (%v); retrying once\n", err)
		if err := copySources(root, sources, true); err != nil {
			return err
		}
		if err := acquire(options, packages, execute); err != nil {
			return err
		}
	}
	// Never interrupt dpkg to switch mirrors or make another network fetch.
	args := append(options, "install", "-y", "--no-install-recommends", "--no-download")
	return execute(append(args, packages...)...)
}

func acquire(options, packages []string, execute command) error {
	deadline := time.Now().Add(210 * time.Second)
	download := func(args ...string) error {
		remaining := time.Until(deadline)
		if remaining < time.Millisecond {
			return fmt.Errorf("desktop package acquisition timed out")
		}
		cmd := []string{"timeout", "--kill-after=10s", fmt.Sprintf("%.3fs", remaining.Seconds())}
		cmd = append(cmd, options...)
		cmd = append(cmd, "-o", "Acquire::Retries=1", "-o", "Acquire::http::Timeout=20", "-o", "Acquire::https::Timeout=20")
		return execute(append(cmd, args...)...)
	}
	if err := download("-o", "APT::Update::Error-Mode=any", "-o", "APT::Get::List-Cleanup=false", "update"); err != nil {
		return err
	}
	return download(append([]string{"install", "-y", "--no-install-recommends", "--download-only"}, packages...)...)
}

var azure = regexp.MustCompile("https?://azure\\.archive\\.ubuntu\\.com/ubuntu([/[:space:]]|$)")

func copySources(root, dir string, retry bool) error {
	// Preserve suites, components, signing keys and mirror priorities. The
	// runner's original sources and mirror list are never edited.
	found := false
	for _, name := range []string{"sources.list", "sources.list.d/ubuntu.sources", "sources.list.d/ubuntu.list"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		found = true
		if retry {
			data = azure.ReplaceAll(data, []byte("https://archive.ubuntu.com/ubuntu$1"))
			const mirror = "mirror+file:/etc/apt/apt-mirrors.txt"
			if strings.Contains(string(data), mirror) {
				list, err := os.ReadFile(filepath.Join(root, "apt-mirrors.txt"))
				if err != nil {
					return err
				}
				path := filepath.Join(dir, "apt-mirrors.txt")
				if err := os.WriteFile(path, azure.ReplaceAll(list, []byte("https://archive.ubuntu.com/ubuntu$1")), 0644); err != nil {
					return err
				}
				data = []byte(strings.ReplaceAll(string(data), mirror, "mirror+file:"+path))
			}
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(name)), data, 0644); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("no Ubuntu apt sources in %s", root)
	}
	return nil
}
