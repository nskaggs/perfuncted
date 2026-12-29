package workflow

import (
	"bufio"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestSplitShellPreservesEmptyQuotedArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		line string
		want []string
	}{
		{
			name: "empty double quoted arg",
			line: `type ""`,
			want: []string{"type", ""},
		},
		{
			name: "empty single quoted arg",
			line: `window find title=''`,
			want: []string{"window", "find", "title="},
		},
		{
			name: "multiple empty args",
			line: `type "" ''`,
			want: []string{"type", "", ""},
		},
		{
			name: "quoted empty prefix keeps token",
			line: `type ""suffix`,
			want: []string{"type", "suffix"},
		},
		{
			name: "quoted empty suffix keeps token",
			line: `type prefix""`,
			want: []string{"type", "prefix"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := SplitShell(tt.line, nil)
			if err != nil {
				t.Fatalf("SplitShell(%q) error = %v", tt.line, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("SplitShell(%q) = %#v, want %#v", tt.line, got, tt.want)
			}
		})
	}
}

func TestScriptRunnerQuotingPreservesEmptyAndEscapedArguments(t *testing.T) {
	var scratch [8]string
	for _, tc := range []struct {
		input string
		want  []string
		bad   bool
	}{
		{`window find a b c d e f "g h" i`, []string{"window", "find", "a", "b", "c", "d", "e", "f", "g h", "i"}, false},
		{`paste -- "one"suffix`, []string{"paste", "--", "onesuffix"}, false},
		{`type "two\" words"`, []string{"type", `two" words`}, false},
		{"type 'two words'", []string{"type", "two words"}, false},
		{`type ""`, []string{"type", ""}, false},
		{`type hello\ world`, []string{"type", "hello world"}, false},
		{`type "one 'inner' word"`, []string{"type", "one 'inner' word"}, false},
		{`type 'one "inner" word'`, []string{"type", "one \"inner\" word"}, false},
		{`type "unterminated`, nil, true},
		{`type trailing\`, nil, true},
	} {
		got, err := SplitShell(tc.input, scratch[:])
		if (err != nil) != tc.bad || (!tc.bad && !reflect.DeepEqual(got, tc.want)) {
			t.Errorf("SplitShell(%q)=%#v,%v; want %#v error=%v", tc.input, got, err, tc.want, tc.bad)
		}
	}
}

// Single quotes protect every enclosed byte from shell escape interpretation.
// Backslashes in a literal file path, regex, or command must reach the input
// backend unchanged; outside quotes they still escape the following byte.
func TestScriptSingleQuotedBackslashesRemainLiteral(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       []string
	}{
		{"path", `type 'C:\Users\Public\notes.txt'`, []string{"type", `C:\Users\Public\notes.txt`}},
		{"regex", `type '^\w+\s+\d+$'`, []string{"type", `^\w+\s+\d+$`}},
		{"escaped outside", `type one\ two`, []string{"type", "one two"}},
		{"literal trailing slash", `type 'tail\'`, []string{"type", `tail\`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SplitShell(tc.line, nil)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SplitShell(%q) = %#v, %v; want %#v", tc.line, got, err, tc.want)
			}
		})
	}
}

type scriptReadCounter struct{ reads int }

func (r *scriptReadCounter) Read([]byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

func TestWorkflowCancellationBeforeRead(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("script interrupted")
	cancel(cause)
	lifecycle := New(ctx, "synthetic")
	source := &scriptReadCounter{}
	err := Run(bufio.NewReader(source), lifecycle, func(int, []string) error {
		t.Fatal("canceled workflow dispatched a command")
		return nil
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, cause) || source.reads != 0 {
		t.Fatalf("Run error = %v, source reads = %d", err, source.reads)
	}
}

func TestWorkflowStatusIdentifiesMalformedStep(t *testing.T) {
	w := New(context.Background(), "fixture")
	var lines []int
	err := Run(bufio.NewReader(strings.NewReader("# comment\ninfo\n\ntype 'bad\ninfo\n")), w,
		func(line int, _ []string) error { lines = append(lines, line); return nil })
	if err == nil || !strings.Contains(err.Error(), "line 4") {
		t.Fatalf("parse error: %v", err)
	}
	_ = w.Finish(err)
	got := w.Status()
	if !reflect.DeepEqual(lines, []int{2}) || got.State != Failed || got.LastCompletedStep != 1 || got.CurrentStep != 2 || got.CurrentStepPhase != "failed" {
		t.Fatalf("dispatch=%v status=%+v", lines, got)
	}
}

func TestScriptUTF8BOM(t *testing.T) {
	const script = "\ufeff# comment\r\ntype '\ufefftext'\r\n\ufeffother\n"
	var got [][]string
	err := Run(bufio.NewReader(strings.NewReader(script)), New(t.Context(), ""), func(_ int, args []string) error {
		got = append(got, append([]string(nil), args...))
		return nil
	})
	want := [][]string{{"type", "\ufefftext"}, {"\ufeffother"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, %v; want %q", got, err, want)
	}
}

func TestSnapshotMatchesScriptReader(t *testing.T) {
	for _, script := range []string{
		"", "\u2003# ignored\r\n\toutput list \r\n\npaste -- a\\ ",
		"first\nbad 'quote\nlast", "first\nlast\r",
		"first\n#" + strings.Repeat(" ", bufio.MaxScanTokenSize-2) + "\nlast",
		"first\n#" + strings.Repeat(" ", bufio.MaxScanTokenSize-1) + "\nlast",
		"first\n" + strings.Repeat("x", bufio.MaxScanTokenSize),
	} {
		type command struct {
			line int
			args []string
		}
		run := func(snapshot bool) ([]command, Status, string) {
			life := New(t.Context(), "fixture")
			var commands []command
			dispatch := func(line int, args []string) error {
				commands = append(commands, command{line, append([]string(nil), args...)})
				return nil
			}
			var err error
			if snapshot {
				err = RunSnapshot([]byte(script), life, dispatch)
			} else {
				err = Run(bufio.NewReaderSize(strings.NewReader(script), bufio.MaxScanTokenSize), life, dispatch)
			}
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			_ = life.Finish(err)
			return commands, life.Status(), msg
		}
		want, status, msg := run(false)
		got, actual, failure := run(true)
		if !reflect.DeepEqual(got, want) || actual != status || failure != msg {
			t.Errorf("snapshot of %d bytes differs from stream, got %+v %q, want %+v %q", len(script), actual, failure, status, msg)
		}
	}
}
