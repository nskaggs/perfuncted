package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAptUsesOnlyUbuntuSources(t *testing.T) {
	root := t.TempDir()
	parts := filepath.Join(root, "sources.list.d")
	if err := os.Mkdir(parts, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ubuntu", "unrelated"} {
		data := "Types: deb\nURIs: https://" + name + ".invalid/ubuntu\nSuites: resolute\nComponents: main\n"
		if err := os.WriteFile(filepath.Join(parts, name+".sources"), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	err := install(root, []string{"wev"}, func(args ...string) error {
		if !slices.Contains(args, "update") {
			return nil
		}
		// Ask APT to resolve its real index URLs without fetching anything.
		options := []string{"--print-uris", "-o", "Dir::Etc=" + root}
		options = append(options, args[slices.Index(args, "apt-get")+1:]...)
		out, err := exec.Command("apt-get", options...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "https://ubuntu.invalid/ubuntu") || strings.Contains(string(out), "unrelated.invalid") {
			t.Fatalf("apt-get --print-uris: %v: %s", err, out)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestInstall(t *testing.T) {
	for _, layout := range []string{"legacy", "direct", "mirrorlist"} {
		for _, failure := range []string{"none", "update", "download", "exhausted"} {
			t.Run(layout+"/"+failure, func(t *testing.T) {
				testInstall(t, layout, failure)
			})
		}
	}
}

func testInstall(t *testing.T, layout, failure string) {
	root := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	const original = "http://azure.archive.ubuntu.com/ubuntu"
	const backup = "https://archive.ubuntu.com/ubuntu"
	const security = "https://security.ubuntu.com/ubuntu"
	const fields = "\nSuites: resolute resolute-updates\nComponents: main universe\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n"
	write("sources.list.d/unrelated.list", "deb https://unrelated.invalid stable main\n")
	source := "sources.list.d/ubuntu.sources"
	content := "URIs: " + original + " " + security + fields
	switch layout {
	case "legacy":
		source = "sources.list"
		content = "deb " + original + " resolute main universe\n"
	case "mirrorlist":
		content = "URIs: mirror+file:/etc/apt/apt-mirrors.txt" + fields
		write("apt-mirrors.txt", original+"/ priority:1\n"+security+"/\n")
	}
	write(source, content)
	var calls []string
	attempt := 0
	failed := errors.New("acquisition failed")
	err := install(root, []string{"sway", "wev"}, func(args ...string) error {
		if !slices.Contains(args, "Dir::Etc::sourcelist=-") {
			t.Fatal("default sources enabled")
		}
		var dir string
		for _, arg := range args {
			if value, ok := strings.CutPrefix(arg, "Dir::Etc::sourceparts="); ok {
				dir = value
			}
		}
		if dir == "" {
			t.Fatal("missing private source directory")
		}
		if _, err := os.Stat(filepath.Join(dir, "unrelated.list")); !os.IsNotExist(err) {
			t.Fatal("unexpected third-party feed")
		}
		step := "install"
		if slices.Contains(args, "update") {
			step = "update"
			attempt++
			if !slices.Contains(args, "APT::Update::Error-Mode=any") {
				t.Fatal("update errors must fail acquisition")
			}
		} else if slices.Contains(args, "--download-only") {
			step = "download"
		} else if !slices.Contains(args, "--no-download") {
			t.Fatal("unexpected network install")
		}
		if step != "update" && !slices.Equal(args[len(args)-2:], []string{"sway", "wev"}) {
			t.Fatalf("missing packages: %v", args)
		}
		if (step != "install") != (args[0] == "timeout") {
			t.Fatalf("incorrect timeout scope: %v", args)
		}
		want := content
		if attempt > 1 {
			want = strings.ReplaceAll(content, original, backup)
			if layout == "mirrorlist" {
				path := filepath.Join(dir, "apt-mirrors.txt")
				want = "URIs: mirror+file:" + path + fields
				checkFile(t, path, backup+"/ priority:1\n"+security+"/\n")
			}
		}
		checkFile(t, filepath.Join(dir, filepath.Base(source)), want)
		calls = append(calls, step)
		if (failure == step && attempt == 1) || (failure == "exhausted" && step == "download") {
			return failed
		}
		return nil
	})
	checkFile(t, filepath.Join(root, source), content)
	want := "update download install"
	switch failure {
	case "update":
		want = "update " + want
	case "download":
		want = "update download " + want
	case "exhausted":
		want = "update download update download"
	}
	if (failure == "exhausted") != errors.Is(err, failed) || strings.Join(calls, " ") != want {
		t.Fatalf("calls %v, error %v, want %s", calls, err, want)
	}
}

func checkFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q, error %v, want %q", path, got, err, want)
	}
}
