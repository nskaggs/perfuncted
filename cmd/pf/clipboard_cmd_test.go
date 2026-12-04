package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
)

// Denied session opening must fail both clipboard commands before invoking a
// clipboard device. A failed clipboard read must likewise not produce stale
// or partial clipboard contents on stdout.
func TestClipboardCommandsFailClosedOnOpenAndReadErrors(t *testing.T) {
	denied := errors.New("clipboard session authorization denied")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"get", []string{"get"}},
		{"set", []string{"set", "private text"}},
	} {
		t.Run("open denied "+tc.name, func(t *testing.T) {
			cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) { return nil, denied })
			var stdout, stderr bytes.Buffer
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); !errors.Is(err, denied) {
				t.Fatalf("clipboard %s open error=%v, want denial", tc.name, err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("denied %s wrote clipboard data: %q", tc.name, stdout.String())
			}
		})
	}
	t.Run("get denied by backend", func(t *testing.T) {
		cb := &pftest.Clipboard{Text: "must not leak", GetErr: denied}
		cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, cb), nil })
		var stdout, stderr bytes.Buffer
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"get"})
		if err := cmd.Execute(); !errors.Is(err, denied) {
			t.Fatalf("clipboard read error=%v, want denial", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("failed clipboard read disclosed data: %q", stdout.String())
		}
	})
}

type cliPrimaryClipboard struct {
	pftest.Clipboard
	primary string
	reads   int
}

func (cb *cliPrimaryClipboard) GetPrimary(context.Context) (string, error) {
	cb.reads++
	return cb.primary, nil
}

func TestClipboardCLIPrimaryDoesNotReadRegularClipboard(t *testing.T) {
	cb := &cliPrimaryClipboard{Clipboard: pftest.Clipboard{Text: "regular"}, primary: "highlight π\n"}
	cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, cb), nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"get", "--primary"})
	if err := cmd.Execute(); err != nil || out.String() != "highlight π\n" || cb.reads != 1 || cb.Text != "regular" {
		t.Fatalf("primary output=%q reads=%d err=%v", out.String(), cb.reads, err)
	}
}
func TestClipboardCLIPrimaryUnsupportedDoesNotFallback(t *testing.T) {
	cb := &pftest.Clipboard{Text: "private"}
	cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, cb), nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"get", "--primary"})
	if err := cmd.Execute(); !errors.Is(err, perfuncted.ErrUnsupported) || out.Len() != 0 {
		t.Fatalf("unsupported primary leaked output=%q err=%v", out.String(), err)
	}
}
