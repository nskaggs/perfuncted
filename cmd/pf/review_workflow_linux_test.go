package main

import (
	"github.com/nskaggs/perfuncted/v2/internal/sessionregistry"

	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/workflow"
	"golang.org/x/sys/unix"
)

func TestRunRejectsNonregularScriptPaths(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "script.fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	// O_RDWR keeps the FIFO open without blocking the test itself. The
	// runner must reject it before opening a desktop or reading.
	fd, err := unix.Open(fifo, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	id := "rv-" + workflow.New(context.Background(), "").ID()[:24]
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"controlled FIFO", []string{fifo, "--workflow-id", id}},
		{"controlled device", []string{"/dev/null", "--workflow-id", id}},
		{"uncontrolled FIFO", []string{fifo}},
		{"uncontrolled device", []string{"/dev/null"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			cmd := runCmd(func(context.Context) (*perfuncted.Session, error) {
				called = true
				return nil, errors.New("unexpected session open")
			}, nil)
			cmd.SetArgs(tc.args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := cmd.ExecuteContext(ctx)
			if root, e := sessionregistry.WorkflowRegistry(); e == nil {
				_ = sessionregistry.Recover(root, id)
				root.Close()
			}
			if called || err == nil || !strings.Contains(err.Error(), "regular") {
				t.Fatalf("opened session=%v; error=%v", called, err)
			}
		})
	}
}

func TestScriptFileStatFailure(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "script-*.pf")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := validateScriptFile(file); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("closed script stat error=%v", err)
	}
}
