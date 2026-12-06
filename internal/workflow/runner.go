package workflow

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// Run executes script lines in order using an existing lifecycle and the caller's buffered reader.
func Run(reader *bufio.Reader, lifecycle *Lifecycle, dispatch func(int, []string) error) error {
	ctx := lifecycle.Context()
	step := 0
	for lineNo := 1; ; lineNo++ {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		lineBytes, readErr := reader.ReadSlice('\n')
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		if errors.Is(readErr, io.EOF) && len(lineBytes) == 0 {
			return nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			return fmt.Errorf("script line %d: token too long", lineNo)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("script line %d: %w", lineNo, readErr)
		}
		if err := runLine(lifecycle, dispatch, lineNo, string(lineBytes), &step); err != nil {
			return err
		}
	}
}

func runLine(lifecycle *Lifecycle, dispatch func(int, []string) error, lineNo int, raw string, step *int) error {
	// SplitShell owns trailing whitespace: the last space may be escaped.
	line := strings.TrimSuffix(raw, "\n")
	line = strings.TrimLeftFunc(strings.TrimSuffix(line, "\r"), unicode.IsSpace)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}
	*step++
	toks, err := SplitShell(line)
	if err != nil {
		lifecycle.BeginStep(*step, "failed")
		return fmt.Errorf("script line %d: %w", lineNo, err)
	}
	return runStep(lifecycle, *step, func() error { return dispatch(lineNo, toks) })
}

// RunRepeated executes a prevalidated command in script order using the same
// cancellation and step handling as the text runner.
func RunRepeated(lifecycle *Lifecycle, count int, command func() error) error {
	for step := 1; step <= count; step++ {
		if err := contextutil.ErrorWithCause(lifecycle.Context()); err != nil {
			return err
		}
		if err := runStep(lifecycle, step, command); err != nil {
			return err
		}
	}
	return contextutil.ErrorWithCause(lifecycle.Context())
}

func runStep(lifecycle *Lifecycle, step int, run func() error) error {
	lifecycle.BeginStep(step, "waiting")
	if err := lifecycle.Checkpoint(); err != nil {
		return err
	}
	lifecycle.BeginStep(step, "running")
	if err := run(); err != nil {
		lifecycle.BeginStep(step, "failed")
		return err
	}
	lifecycle.CompleteStep(step)
	return nil
}

// SplitShell parses the existing workflow token grammar.
func SplitShell(s string) ([]string, error) {
	if !strings.ContainsAny(s, "\\\"'") {
		fields := strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '\t' })
		if len(fields) == 0 {
			return nil, nil
		}
		return fields, nil
	}
	return splitQuotedShell(s)
}

func splitQuotedShell(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inQuote := byte(0)
	escaped := false
	tokenStarted := false
	emit := func() {
		if tokenStarted {
			out = append(out, cur.String())
			cur.Reset()
			tokenStarted = false
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			tokenStarted = true
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			tokenStarted = true
			if inQuote == '\'' {
				cur.WriteByte(ch)
			} else {
				escaped = true
			}
		case '\'', '"':
			tokenStarted = true
			if inQuote == 0 {
				inQuote = ch
				continue
			}
			if inQuote == ch {
				inQuote = 0
				continue
			}
			cur.WriteByte(ch)
		case ' ', '\t':
			if inQuote != 0 {
				tokenStarted = true
				cur.WriteByte(ch)
				continue
			}
			emit()
		default:
			tokenStarted = true
			cur.WriteByte(ch)
		}
	}
	if escaped {
		return nil, fmt.Errorf("trailing escape")
	}
	if inQuote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	emit()
	return out, nil
}
