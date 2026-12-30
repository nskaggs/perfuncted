package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"image"
	"image/color"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/pftest"
)

func TestCanonicalCommandsPropagateAuthorizationFailureBeforeBackendUse(t *testing.T) {
	denied := errors.New("synthetic session access denied")
	calls := 0
	open := func(context.Context) (*perfuncted.Session, error) { calls++; return nil, denied }
	for _, factory := range []func(sessionOpener) []*cobra.Command{visualHashContractCommands, keyboardContractCommands} {
		for _, cmd := range factory(open) {
			t.Run(cmd.Name(), func(t *testing.T) {
				var out bytes.Buffer
				cmd.SilenceUsage = true
				cmd.SetOut(&out)
				if cmd.Name() == "stable" {
					cmd.SetArgs([]string{"--rect", "0,0,2,2"})
				} else if cmd.Name() == "type" {
					cmd.SetArgs([]string{"private data"})
				} else {
					cmd.SetArgs(nil)
				}
				err := cmd.ExecuteContext(context.Background())
				if !errors.Is(err, denied) || out.Len() != 0 {
					t.Fatalf("unauthorized generated command accepted: err=%v out=%q", err, out.String())
				}
			})
		}
	}
	if calls != 3 {
		t.Fatalf("expected three explicit authorization attempts; got %d", calls)
	}
}

func TestCanonicalWaitCommandsRejectMalformedUserInputBeforeCapture(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"invalid rectangle", []string{"stable", "--rect", "invalid"}, "rect"},
		{"explicit empty rectangle", []string{"stable", "--rect", ""}, "rect"},
		{"invalid polling interval", []string{"stable", "--rect", "0,0,2,2", "--poll", "not-a-duration"}, "duration"},
		{"invalid from rectangle", []string{"stable", "--rect", "invalid", "--initial", "2"}, "rect"},
		{"invalid initial hash", []string{"stable", "--rect", "0,0,2,2", "--initial", "invalid"}, "hash"},
		{"invalid from polling", []string{"stable", "--rect", "0,0,2,2", "--initial", "2", "--poll", "nonduration"}, "duration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := visualHashContractCommands(func(context.Context) (*perfuncted.Session, error) {
				t.Fatal("invalid arguments opened a desktop session")
				return nil, nil
			})
			cmd := findContractCommand(t, group, tc.args[0])
			cmd.SetArgs(tc.args[1:])
			cmd.SilenceUsage = true
			if err := cmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("invalid generated CLI input accepted: %v", err)
			}
		})
	}
}

func findContractCommand(t *testing.T, commands []*cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, c := range commands {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("missing generated command %q", name)
	return nil
}

func TestCanonicalCommandsUseActualSyntheticBackendAndWriteCompleteHash(t *testing.T) {
	pixels := pftest.SolidImage(2, 2, color.RGBA{R: 21, G: 32, B: 43, A: 255})
	want := fmt.Sprintf("0x%08x", find.PixelHash(pixels, nil))
	for _, tc := range []struct {
		name string
		args []string
		rect image.Rectangle
	}{
		{"hash", nil, image.Rectangle{}},
		{"stable", []string{"--rect", "0,0,2,2", "--stable", "1", "--poll", "1ms"}, pixels.Bounds()},
		{"stable", []string{"--rect", "0,0,2,2", "--initial", want, "--stable", "1", "--poll", "1ms"}, pixels.Bounds()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := findContractCommand(t, visualHashContractCommands(func(context.Context) (*perfuncted.Session, error) {
				return pftest.New(&pftest.Screenshotter{GrabFunc: func(_ context.Context, rect image.Rectangle) (image.Image, error) {
					if rect != tc.rect {
						return nil, fmt.Errorf("requested region %v, want %v", rect, tc.rect)
					}
					return pixels, nil
				}}, nil, nil, nil), nil
			}), tc.name)
			var out bytes.Buffer
			command.SetArgs(tc.args)
			command.SetOut(&out)
			command.SilenceUsage = true
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := command.ExecuteContext(ctx); err != nil || strings.TrimSpace(out.String()) != want {
				t.Fatalf("generated command output=%q err=%v want=%q", out.String(), err, want)
			}
		})
	}
}

func TestCanonicalLiteralInputDispatchesActualBackend(t *testing.T) {
	typed := &pftest.Inputter{}
	command := findContractCommand(t, keyboardContractCommands(func(context.Context) (*perfuncted.Session, error) { return pftest.New(nil, typed, nil, nil), nil }), "type")
	command.SetArgs([]string{"{ctrl+x} copied literally"})
	if err := command.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := typed.Typed(); got != "{ctrl+x} copied literally" {
		t.Fatalf("literal command altered private text: %q", got)
	}
}

type deniedGeneratedOutput struct{}

func (deniedGeneratedOutput) Write([]byte) (int, error) { return 0, os.ErrPermission }
func TestCanonicalScreenOutputFailureCannotAcknowledgeHash(t *testing.T) {
	pixels := pftest.SolidImage(2, 2, color.RGBA{A: 255})
	cmd := findContractCommand(t, visualHashContractCommands(func(context.Context) (*perfuncted.Session, error) {
		return pftest.New(&pftest.Screenshotter{Frames: []image.Image{pixels}}, nil, nil, nil), nil
	}), "hash")
	cmd.SetOut(deniedGeneratedOutput{})
	cmd.SilenceUsage = true
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unwritable output acknowledged success: %v", err)
	}
}

func TestCanonicalCommandsPropagateProviderFailureWithoutResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		isInput bool
	}{
		{"hash", nil, false},
		{"stable", []string{"--rect", "0,0,2,2", "--stable", "1", "--poll", "1ms"}, false},
		{"stable", []string{"--rect", "0,0,2,2", "--initial", "1", "--stable", "1", "--poll", "1ms"}, false},
		{"type", []string{"private input payload"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opener := func(ctx context.Context) (*perfuncted.Session, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if tc.isInput {
					return pftest.New(nil, &pftest.Inputter{Err: os.ErrPermission}, nil, nil), nil
				}
				return pftest.New(&pftest.Screenshotter{Err: os.ErrPermission}, nil, nil, nil), nil
			}
			var cmds []*cobra.Command
			if tc.isInput {
				cmds = keyboardContractCommands(opener)
			} else {
				cmds = visualHashContractCommands(opener)
			}
			cmd := findContractCommand(t, cmds, tc.name)
			var out bytes.Buffer
			cmd.SetArgs(tc.args)
			cmd.SetOut(&out)
			cmd.SilenceUsage = true
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := cmd.ExecuteContext(ctx)
			if !errors.Is(err, os.ErrPermission) || out.Len() != 0 {
				t.Fatalf("provider denied but result reported: %v out=%q", err, out.String())
			}
		})
	}
}

func TestCanonicalWaitHashOutputFailureDoesNotReportSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"stable", []string{"--rect", "0,0,2,2", "--stable", "1", "--poll", "1ms"}},
		{"stable", []string{"--rect", "0,0,2,2", "--initial", "1", "--stable", "1", "--poll", "1ms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := findContractCommand(t, visualHashContractCommands(func(ctx context.Context) (*perfuncted.Session, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				pixels := pftest.SolidImage(2, 2, color.RGBA{A: 255})
				return pftest.New(&pftest.Screenshotter{Frames: []image.Image{pixels}}, nil, nil, nil), nil
			}), tc.name)
			command.SetArgs(tc.args)
			command.SetOut(deniedGeneratedOutput{})
			command.SilenceUsage = true
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := command.ExecuteContext(ctx); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("unwritable hash result acknowledged: %v", err)
			}
		})
	}
}

func keyboardContractCommands(open sessionOpener) []*cobra.Command {
	return []*cobra.Command{keyboardTextCmd(open, nil, nil, func(context.Context, *perfuncted.Session) error { return nil }, false, nil)}
}

func visualHashContractCommands(open sessionOpener) []*cobra.Command {
	return []*cobra.Command{findContractCommandForGroup(screenCmd(open), "hash"), findContractCommandForGroup(visualWaitCmd(open, open), "stable")}
}

func findContractCommandForGroup(group *cobra.Command, name string) *cobra.Command {
	for _, command := range group.Commands() {
		if command.Name() == name {
			group.RemoveCommand(command)
			return command
		}
	}
	panic("missing command " + name)
}
