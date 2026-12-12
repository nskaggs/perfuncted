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
	if err := lifecycle.checkpoint(step); err != nil {
		return err
	}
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
	fields := make([]string, 0, 4)
	for s != "" {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			break
		}
		field, consumed, err := readShellField(s)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
		s = s[consumed:]
	}
	return fields, nil
}

// A field made of one literal span can share the input string, as unquoted
// fields do. Only concatenated spans need to copy their bytes.
func readShellField(s string) (string, int, error) {
	var joined strings.Builder
	var first string
	appendSpan := func(part string) {
		if part == "" {
			return
		}
		if first == "" {
			first = part
			return
		}
		if joined.Len() == 0 {
			joined.Grow(len(first) + len(part))
			joined.WriteString(first)
		}
		joined.WriteString(part)
	}
	start, end := 0, 0
	inDoubleQuote := false
scan:
	for end < len(s) {
		switch s[end] {
		case ' ', '\t':
			if !inDoubleQuote {
				break scan
			}
		case '\\':
			appendSpan(s[start:end])
			end++
			if end == len(s) {
				return "", 0, fmt.Errorf("trailing escape")
			}
			start = end
		case '"':
			appendSpan(s[start:end])
			start = end + 1
			inDoubleQuote = !inDoubleQuote
		case '\'':
			if !inDoubleQuote {
				appendSpan(s[start:end])
				start = end + 1
				closing := strings.IndexByte(s[start:], '\'')
				if closing < 0 {
					return "", 0, fmt.Errorf("unterminated quote")
				}
				end = start + closing
				appendSpan(s[start:end])
				start = end + 1
			}
		}
		end++
	}
	if inDoubleQuote {
		return "", 0, fmt.Errorf("unterminated quote")
	}
	appendSpan(s[start:end])
	if joined.Len() != 0 {
		return joined.String(), end, nil
	}
	return first, end, nil
}
