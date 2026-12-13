package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

func TestExplicitUpdateCommand(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		check, called bool
	}{
		{"update", nil, false, true},
		{"check", []string{"--check"}, true, true},
		{"reject automatic updates", []string{"--auto"}, false, false},
		{"reject arguments", []string{"v2.3.0"}, false, false},
		{"help without network", []string{"--help"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			sentinel := errors.New("test update result")
			cmd := updateCommand(func(_ context.Context, out io.Writer, current, builder string, check bool) error {
				called = true
				if check != tc.check || current != reportedVersion() || builder != builtBy {
					t.Fatal("update request did not preserve CLI version and flags")
				}
				return sentinel
			})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(t.Context())
			if called != tc.called || (called && !errors.Is(err, sentinel)) {
				t.Fatalf("called=%v error=%v", called, err)
			}
			if !tc.called && tc.name != "help without network" && err == nil {
				t.Fatal("invalid update invocation succeeded")
			}
		})
	}
	root := newRootCmd(defaultOpenPFFactory)
	cmd, _, err := root.Find([]string{"update"})
	if err != nil || cmd.Name() != "update" || !cmd.Runnable() {
		t.Fatalf("update is not registered in the real CLI: %v", err)
	}
}
