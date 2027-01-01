//go:build linux

package main

import (
	"context"
	"errors"
	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/pftest"
	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type filePickerFailOnRestoreClipboard struct {
	*pftest.Clipboard
	fail error
	sets []string
}

func (c *filePickerFailOnRestoreClipboard) Set(ctx context.Context, text string) error {
	c.sets = append(c.sets, text)
	if len(c.sets) == 2 {
		return c.fail
	}
	return c.Clipboard.Set(ctx, text)
}

func TestSelectFileClipboardFailuresNeverReportSuccess(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fixture.epub")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("synthetic clipboard failure")
	cases := []struct {
		name                                        string
		getError, setError, restoreError, typeError bool
		want                                        string
		typed                                       int
		setCount                                    int
		clipboard                                   string
	}{
		{name: "clipboard read fails", getError: true, want: "synthetic clipboard failure", typed: 0, clipboard: "prior"},
		{name: "clipboard staging fails", setError: true, want: "synthetic clipboard failure", typed: 0, clipboard: "prior"},
		{name: "first typing fails and clipboard restored", typeError: true, want: "synthetic typing failure", typed: 1, clipboard: "prior"},
		{name: "clipboard restore failure reported", restoreError: true, want: "restore clipboard", typed: 4, clipboard: file},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &pftest.Inputter{}
			if tc.typeError {
				in.Err = errors.New("synthetic typing failure")
			}
			mgr := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "dialog-1", Title: "File Upload", AppID: "chooser", Active: true}}}}
			chooserInput := chooserInputClosingAfter(in, mgr, 2)
			cb := &pftest.Clipboard{Text: "prior"}
			if tc.getError {
				cb.GetErr = failure
			}
			if tc.setError {
				cb.SetErr = failure
			}
			var clipboard interface {
				Get(context.Context) (string, error)
				Set(context.Context, string) error
				Close() error
			} = cb
			if tc.restoreError {
				clipboard = &filePickerFailOnRestoreClipboard{Clipboard: cb, fail: failure}
			}
			stdout, stderr, exit := captureRunIO(t, []string{"input", "select-file", "--window-contains", "File Upload", file}, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					return pftest.New(nil, chooserInput, mgr, clipboard), nil
				}
			})
			if exit == 0 || stdout != "" || !strings.Contains(stderr, tc.want) || len(in.Calls) != tc.typed || cb.Text != tc.clipboard {
				t.Fatalf("case=%s exit=%d stdout=%q stderr=%q calls=%v clipboard=%q want=%q", tc.name, exit, stdout, stderr, in.Calls, cb.Text, tc.want)
			}
		})
	}
}

func TestSelectFilePreflightRejectsUnsafePathsBeforeDesktopAuthorization(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "fixture.txt")
	if err := os.WriteFile(regular, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "special.fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		args  []string
		want  string
		opens int
	}{
		{"missing selector", []string{regular}, "exactly one", 0},
		{"both selectors", []string{"--id", "dialog", "--window-contains", "chooser", regular}, "exactly one", 0},
		{"missing relative file", []string{"--id", "dialog", "fixture.txt"}, "file chooser path", 0},
		{"missing file", []string{"--id", "dialog", filepath.Join(dir, "missing.txt")}, "file chooser path", 0},
		{"missing parent", []string{"--id", "dialog", dir + "/missing/../fixture.txt"}, "file chooser path", 0},
		{"trailing slash", []string{"--id", "dialog", regular + "/"}, "file chooser path", 0},
		{"directory", []string{"--id", "dialog", dir}, "regular file, not a directory", 0},
		{"special file", []string{"--id", "dialog", fifo}, "not a regular file", 0},
		{"valid file reaches authorization", []string{"--id", "dialog", regular}, "synthetic authorization refused", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opens := 0
			args := append([]string{"input", "select-file"}, tc.args...)
			out, stderr, exit := captureRunIO(t, args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					opens++
					return nil, errors.New("synthetic authorization refused")
				}
			})
			if exit == 0 || out != "" || opens != tc.opens || !strings.Contains(stderr, tc.want) {
				t.Fatalf("args=%v exit=%d opens=%d out=%q stderr=%q want=%q", args, exit, opens, out, stderr, tc.want)
			}
		})
	}
}

func TestSelectFileResolvesSymlinkBeforeParent(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.MkdirAll("actual/nested", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual/nested", "alias"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"note.txt", "actual/note.txt"} {
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cb := &filePickerFailOnRestoreClipboard{Clipboard: &pftest.Clipboard{Text: "prior"}}
	manager := &pftest.Manager{Lists: [][]window.Info{{{NativeID: "dialog", PID: 42, Active: true}}}}
	_, stderr, code := captureRunIO(t, []string{"input", "select-file", "--id", "dialog", "alias/../note.txt"}, func(*cliConfig) sessionOpener {
		return func(context.Context) (*perfuncted.Session, error) {
			return pftest.New(nil, &pftest.Inputter{Err: os.ErrPermission}, manager, cb), nil
		}
	})
	if code == 0 || len(cb.sets) != 2 || cb.sets[0] != filepath.Join(dir, "actual/note.txt") || cb.sets[1] != "prior" {
		t.Fatalf("exit=%d stderr=%q clipboard writes=%q", code, stderr, cb.sets)
	}
}

func TestClipboardlessChooserStopsOnFocusLoss(t *testing.T) {
	info := window.Info{NativeID: "chooser", PID: 42, Title: "Fixture", Active: true}
	manager := &pftest.Manager{Lists: [][]window.Info{{info}}}
	in := &chooserObservingInput{Inputter: &pftest.Inputter{}}
	in.after = func(keys string) {
		if keys == "{ctrl+a}" {
			info.Active = false
			manager.Lists = [][]window.Info{{info}}
		}
	}
	pf := pftest.New(nil, in, manager, nil)
	defer pf.Close()
	target, err := resolveWindowID(t.Context(), pf.Windows(), "chooser", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := typeChooserPath(t.Context(), pf, target, "/example.txt", true, false, false); !errors.Is(err, perfuncted.ErrWindowFocusUnverified) {
		t.Fatalf("focus loss: %v", err)
	}
	if len(in.Calls) != 2 {
		t.Fatalf("sent input after focus loss: %v", in.Calls)
	}
	if err := typeChooserPath(t.Context(), pf, target, "/line\nbreak", true, false, false); err == nil || len(in.Calls) != 2 {
		t.Fatalf("control character accepted: %v %v", err, in.Calls)
	}
}

func TestTypedFileChooserChecksFocusAtFirstShortcutDispatch(t *testing.T) {
	for _, mode := range []struct {
		name         string
		focusedField bool
		virtual      bool
	}{
		{name: "X11 location"},
		{name: "X11 focused field", focusedField: true},
		{name: "virtual location", virtual: true},
		{name: "virtual focused field", focusedField: true, virtual: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			chooser := window.Info{NativeID: "chooser", Title: "Fixture", PID: 42, Active: true}
			decoy := window.Info{NativeID: "decoy", Title: "Decoy", PID: 43, Active: true}
			manager := &pftest.Manager{Lists: [][]window.Info{{chooser}}}
			in := &pftest.Inputter{}
			pf := pftest.New(nil, in, manager, nil)
			defer pf.Close()
			target, err := resolveWindowID(t.Context(), pf.Windows(), "chooser", true)
			if err != nil {
				t.Fatal(err)
			}
			// The initial chooser check sees focus. The next observation,
			// at input dispatch, must reject the newly focused decoy.
			inactiveChooser := chooser
			inactiveChooser.Active = false
			manager.Lists = [][]window.Info{{chooser}, {inactiveChooser, decoy}}
			manager.Reset()
			err = typeChooserPath(t.Context(), pf, target, "/fixture.txt", true, mode.focusedField, mode.virtual)
			if !errors.Is(err, perfuncted.ErrWindowFocusUnverified) || len(in.Calls) != 0 {
				t.Fatalf("focus change at dispatch: err=%v, keys=%v", err, in.Calls)
			}
		})
	}
}

type chooserLiteralProbe struct {
	*chooserObservingInput
	preflight func(string) error
	afterType func()
}

func (p *chooserLiteralProbe) PreflightLiteral(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.preflight(text)
}

func (p *chooserLiteralProbe) TypeLiteral(ctx context.Context, text string) error {
	err := p.Inputter.TypeLiteral(ctx, text)
	p.afterType()
	return err
}

func TestX11TypedFileChooserStopsBeforeConfirmation(t *testing.T) {
	unsupported := errors.New("test layout cannot type the final character")
	for _, tc := range []struct {
		name         string
		wantErr      error
		wantLiterals int
	}{
		{name: "untypeable file", wantErr: unsupported},
		{name: "focus changes during literal", wantErr: perfuncted.ErrWindowFocusUnverified, wantLiterals: 1},
		{name: "canceled before confirmation", wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			chooser := window.Info{NativeID: "chooser", PID: 42, Active: true}
			decoy := window.Info{NativeID: "decoy", PID: 43, Active: true}
			manager := &pftest.Manager{Lists: [][]window.Info{{chooser}}}
			in := &chooserLiteralProbe{chooserObservingInput: &chooserObservingInput{Inputter: &pftest.Inputter{}}}
			path := "/fixture.txt"
			if errors.Is(tc.wantErr, unsupported) {
				path += "界"
			}
			var planned string
			in.preflight = func(text string) error {
				planned = text
				if strings.ContainsRune(text, '界') {
					return unsupported
				}
				return nil
			}
			in.afterType = func() {
				if errors.Is(tc.wantErr, perfuncted.ErrWindowFocusUnverified) {
					chooser.Active = false
					manager.Lists = [][]window.Info{{chooser, decoy}}
				}
			}
			in.after = func(keys string) {
				if keys == "{delete}" && errors.Is(tc.wantErr, context.Canceled) {
					cancel()
				}
			}
			pf := pftest.New(nil, in, manager, nil)
			defer pf.Close()
			target, err := resolveWindowID(ctx, pf.Windows(), "chooser", true)
			if err != nil {
				t.Fatal(err)
			}
			err = typeChooserPath(ctx, pf, target, path, true, true, false)
			if errors.Is(tc.wantErr, unsupported) && len(in.Calls) != 0 {
				t.Fatalf("unsupported path sent chooser input: %v", in.Calls)
			}
			wantLiterals := tc.wantLiterals
			if errors.Is(tc.wantErr, context.Canceled) {
				if !strings.HasSuffix(planned, path) {
					t.Fatalf("typed path was not prepared: %q", planned)
				}
				wantLiterals = len(planned) // This fixture path and the staging prefix are ASCII.
			}
			literalCount := 0
			for _, call := range in.Calls {
				if strings.HasPrefix(call, "type-literal:") {
					literalCount++
				}
				if strings.Contains(call, "{enter}") {
					t.Fatalf("confirmed a failed selection: %v", in.Calls)
				}
			}
			if !errors.Is(err, tc.wantErr) || literalCount != wantLiterals || len(manager.Activated) != 0 {
				t.Fatalf("err=%v literal count=%d activations=%v input=%v", err, literalCount, manager.Activated, in.Calls)
			}
		})
	}
}
