package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/cliptext"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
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
	cmd := clipboardSelectionCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, cb), nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil || out.String() != "highlight π\n" || cb.reads != 1 || cb.Text != "regular" {
		t.Fatalf("primary output=%q reads=%d err=%v", out.String(), cb.reads, err)
	}
}
func TestClipboardCLIPrimaryUnsupportedDoesNotFallback(t *testing.T) {
	cb := &pftest.Clipboard{Text: "private"}
	cmd := clipboardSelectionCmd(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, nil, nil, cb), nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); !errors.Is(err, perfuncted.ErrUnsupported) || out.Len() != 0 {
		t.Fatalf("unsupported primary leaked output=%q err=%v", out.String(), err)
	}
}

// The top-level command reads primary selection only and never falls back to
// regular clipboard content or opens the input capability.
func TestClipboardSelectionCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary bool
	}{
		{"supported", true}, {"unsupported", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cb := &cliPrimaryClipboard{Clipboard: pftest.Clipboard{Text: "copied"}, primary: "highlighted"}
			out, stderr, code := captureRunIO(t, []string{"clipboard", "selection"}, func(cfg *cliConfig) sessionOpener {
				if len(cfg.required) != 1 || cfg.required[0] != perfuncted.CapabilityClipboard {
					t.Fatalf("clipboard selection requested unrelated capabilities: %v", cfg.required)
				}
				return func(context.Context) (*perfuncted.Session, error) {
					if tc.primary {
						return pftest.New(nil, nil, nil, cb), nil
					}
					return pftest.New(nil, nil, nil, &cb.Clipboard), nil
				}
			})
			if tc.primary {
				if code != 0 || out != "highlighted" || stderr != "" || cb.reads != 1 || cb.Text != "copied" {
					t.Fatalf("selection output=%q stderr=%q code=%d reads=%d clipboard=%q", out, stderr, code, cb.reads, cb.Text)
				}
			} else if code == 0 || out != "" || cb.reads != 0 || cb.Text != "copied" {
				t.Fatalf("unsupported selection output=%q stderr=%q code=%d", out, stderr, code)
			}
		})
	}
}

func TestClipboardSetStdin(t *testing.T) {
	for _, tc := range []struct {
		input  string
		args   []string
		want   string
		reject bool
	}{
		{"--report\nπ\n\n", []string{"--stdin"}, "--report\nπ\n\n", false},
		{"", []string{"--stdin"}, "", false},
		{"ignored", []string{"--", "--stdin"}, "--stdin", false},
		{"ignored", []string{"--stdin", "extra"}, "prior", true},
		{"bad\xff", []string{"--stdin"}, "prior", true},
		{"before\x00after", []string{"--stdin"}, "prior", true},
	} {
		cb := &pftest.Clipboard{Text: "prior"}
		opens := 0
		out, stderr, code := captureRunIOWithStdin(t, tc.input, append([]string{"clipboard", "set"}, tc.args...), func(cfg *cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				if len(cfg.required) != 1 || cfg.required[0] != perfuncted.CapabilityClipboard {
					t.Fatalf("unexpected capabilities %v", cfg.required)
				}
				opens++
				return pftest.New(nil, nil, nil, cb), nil
			}
		})
		wantOpens := 1
		if tc.reject {
			wantOpens = 0
		}
		if (code != 0) != tc.reject || opens != wantOpens || out != "" || cb.Text != tc.want || strings.Contains(stderr, "extra") {
			t.Fatalf("args %v input %q code %d stderr %q stdout %q opens %d result %q", tc.args, tc.input, code, stderr, out, opens, cb.Text)
		}
	}
}

func TestKeyboardStdinRejectsNULBeforeOpening(t *testing.T) {
	for _, op := range []string{"paste", "type", "key"} {
		out, stderr, code := captureRunIOWithStdin(t, "before\x00after", []string{op, "--stdin"}, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				t.Fatalf("%s opened a session for invalid text", op)
				return nil, nil
			}
		})
		if code == 0 || out != "" || !strings.Contains(stderr, "NUL") {
			t.Fatalf("%s exit=%d stdout=%q stderr=%q", op, code, out, stderr)
		}
	}
}

func TestClipboardSetStdinSelectionLimit(t *testing.T) {
	selection := strings.Repeat("x", cliptext.MaxSelectionBytes-4) + "界\n"
	for _, tc := range []struct {
		name  string
		input string
		valid bool
	}{
		{"exact limit", selection, true},
		{"one byte too many", selection + "x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cb := &pftest.Clipboard{Text: "prior"}
			cmd := clipboardCmd(func(context.Context) (*perfuncted.Session, error) {
				if !tc.valid {
					t.Fatal("opened clipboard for oversized input")
				}
				return pftest.New(nil, nil, nil, cb), nil
			})
			cmd.SetArgs([]string{"set", "--stdin"})
			cmd.SetIn(strings.NewReader(tc.input))
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			err := cmd.ExecuteContext(t.Context())
			if tc.valid && (err != nil || cb.Text != tc.input) {
				t.Fatalf("clipboard stored %d bytes, expected %d: %v", len(cb.Text), len(tc.input), err)
			}
			if !tc.valid && (err == nil || cb.Text != "prior") {
				t.Fatalf("oversized clipboard input returned %v, clipboard has %d bytes", err, len(cb.Text))
			}
		})
	}
}

func TestExplicitPasteCommand(t *testing.T) {
	in := &pftest.Inputter{}
	cb := &pftest.Clipboard{Text: "existing"}
	out, stderr, code := captureRunIO(t, []string{"paste", "café {ctrl+s}"}, func(cfg *cliConfig) sessionOpener {
		if len(cfg.required) != 2 {
			t.Fatalf("paste did not request input and clipboard: %v", cfg.required)
		}
		return func(ctx context.Context) (*perfuncted.Session, error) {
			if !contextutil.KeyboardCommandStartup(ctx) || contextutil.GuardedKeyboardStartup(ctx) {
				t.Fatal("plain paste must request only unguarded keyboard input")
			}
			return pftest.New(nil, in, nil, cb), nil
		}
	})
	if code != 0 || out != "" || stderr != "" || cb.Text != "café {ctrl+s}" || len(in.Calls) != 1 || in.Calls[0] != "type:{ctrl+v}" {
		t.Fatalf("paste output=%q stderr=%q code=%d clipboard=%q input=%v", out, stderr, code, cb.Text, in.Calls)
	}
}

func TestTerminalPaste(t *testing.T) {
	in := &pftest.Inputter{}
	cb := &pftest.Clipboard{}
	_, stderr, code := captureRunIO(t, []string{"paste", "--terminal", "--", "--literal"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, in, nil, cb), nil }
	})
	if code != 0 || cb.Text != "--literal" || len(in.Calls) != 1 || in.Calls[0] != "type:{ctrl+shift+v}" {
		t.Fatalf("terminal paste: %d %s %q %v", code, stderr, cb.Text, in.Calls)
	}
}

func TestPasteCLIUsesNativeOwnerWithGlobalFlagBeforeCommand(t *testing.T) {
	ctx := contextutil.WithProcessExit(context.Background())
	in := &pftest.Inputter{}
	cb := &pftest.Clipboard{}
	code := runWithFactory(ctx, []string{"--input-backend", "remote-desktop", "paste", "café"}, func(cfg *cliConfig) sessionOpener {
		if cfg.inputBackend != "remote-desktop" {
			t.Fatalf("input backend = %q", cfg.inputBackend)
		}
		return func(ctx context.Context) (*perfuncted.Session, error) {
			if contextutil.ClipboardOwnerExecutable(ctx) == "" {
				t.Fatal("paste opened without the native clipboard owner")
			}
			return pftest.New(nil, in, nil, cb), nil
		}
	})
	if code != 0 || cb.Text != "café" || len(in.Calls) != 1 || in.Calls[0] != "type:{ctrl+v}" {
		t.Fatalf("paste code=%d clipboard=%q input=%v", code, cb.Text, in.Calls)
	}
}

func TestRemovedCLIFormsFailBeforeOpening(t *testing.T) {
	out, stderr, code := captureRunIO(t, []string{"input"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			t.Fatal("input help opened a session")
			return nil, nil
		}
	})
	if code != 0 || stderr != "" || out == "" {
		t.Fatalf("input help: code=%d output=%q stderr=%q", code, out, stderr)
	}
	for _, args := range [][]string{
		{"input", "type", "hello"},
		{"input", "paste", "hello"},
		{"input", "sendkeys", "hello"},
		{"input", "click-window", "--id", "42", "--x", "1", "--y", "2"},
		{"input", "location"},
		{"input", "coordinate-space"},
		{"input", "sync"},
		{"sync"},
		{"double-click", "--x", "0", "--y", "0"},
		{"selected-text"},
		{"select-file", "file.txt"},
		{"keydown", "shift"},
		{"keyup", "shift"},
		{"mousedown"},
		{"mouseup"},
		{"screen", "grab"},
		{"screen", "grab-region"},
		{"screen", "pixel", "--x", "1", "--y", "2"},
		{"screen", "watch", "--output", "json"},
		{"window", "activate-id", "42"},
		{"window", "active-info"},
		{"window", "cursor"},
		{"window", "wait-close", "title=Editor"},
		{"window", "move", "--title", "Editor", "--x", "2"},
		{"window", "geometry", "--window-id", "42"},
		{"window", "activate", "--window-title", "Editor"},
		{"input", "select-file", "--path", "file.txt"},
		{"find", "text", "--query", "Save"},
		{"find", "image", "--template", "button.png"},
		{"a11y", "action", "--action", "press"},
		{"type", "--preserve-clipboard", "hello"},
		{"clipboard", "get", "--primary"},
	} {
		out, _, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				t.Fatalf("removed command opened session: %v", args)
				return nil, nil
			}
		})
		if code == 0 || out != "" {
			t.Fatalf("removed command accepted: %v, code=%d output=%q", args, code, out)
		}
	}
}

func TestClipboardRejectsReadOnlyOutput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	open := func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(nil, nil, nil, &pftest.Clipboard{Text: "fixture"}), nil
	}
	err = writeClipboardSelection(t.Context(), open, r, false)
	if !errors.Is(err, syscall.EBADF) {
		t.Errorf("read-only output error = %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(r); err != nil || len(data) != 0 {
		t.Fatalf("read-only output received %d bytes, error %v", len(data), err)
	}
}
