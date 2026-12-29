package workflow

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

// Run executes script lines in order using an existing lifecycle and the caller's buffered reader.
// Dispatch may retain individual strings, but the argument slice is borrowed until it returns.
func Run(reader *bufio.Reader, lifecycle *Lifecycle, dispatch func(int, []string) error) error {
	return runLines(lifecycle, dispatch, func() ([]byte, error) {
		return reader.ReadSlice('\n')
	})
}

// RunSnapshot executes the same complete file that was classified for startup.
// Honor ReadSlice's size limit even for an unterminated line or a comment.
func RunSnapshot(script []byte, lifecycle *Lifecycle, dispatch func(int, []string) error) error {
	return runLines(lifecycle, dispatch, func() ([]byte, error) {
		part := script[:min(len(script), bufio.MaxScanTokenSize)]
		if end := bytes.IndexByte(part, '\n'); end >= 0 {
			script = script[end+1:]
			return part[:end+1], nil
		}
		if len(part) == bufio.MaxScanTokenSize {
			return nil, bufio.ErrBufferFull
		}
		script = nil
		return part, io.EOF
	})
}

func runLines(lifecycle *Lifecycle, dispatch func(int, []string) error, next func() ([]byte, error)) error {
	ctx := lifecycle.Context()
	step := 0
	var fields [8]string
	for lineNo := 1; ; lineNo++ {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return err
		}
		lineBytes, readErr := next()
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
		if err := runLine(lifecycle, dispatch, lineNo, lineBytes, &step, fields[:]); err != nil {
			return err
		}
	}
}

// TrimBOM removes one optional UTF-8 signature at the start of a script.
func TrimBOM(script []byte) []byte {
	return bytes.TrimPrefix(script, []byte("\ufeff"))
}

// CommandText returns the command bytes shared by startup classification and
// execution. Empty lines and full-line comments yield nil.
func CommandText(line []byte, lineNo int) []byte {
	if lineNo == 1 {
		line = TrimBOM(line)
	}
	// SplitShell owns trailing whitespace: the last space may be escaped.
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	if len(line) != 0 && (line[0] <= ' ' || line[0] >= utf8.RuneSelf) {
		line = bytes.TrimLeftFunc(line, unicode.IsSpace)
	}
	if len(line) == 0 || line[0] == '#' {
		return nil
	}
	return line
}

func runLine(lifecycle *Lifecycle, dispatch func(int, []string) error, lineNo int, raw []byte, step *int, fields []string) error {
	line := CommandText(raw, lineNo)
	if line == nil {
		return nil
	}
	*step++
	toks, err := SplitShell(string(line), fields)
	if err != nil {
		lifecycle.BeginStep(*step, "failed")
		return fmt.Errorf("script line %d: %w", lineNo, err)
	}
	err = runStep(lifecycle, *step, func() error { return dispatch(lineNo, toks[:len(toks):len(toks)]) })
	clear(fields)
	return err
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

// SplitShell parses the workflow grammar, reusing scratch for the result.
func SplitShell(s string, scratch []string) ([]string, error) {
	fields := scratch[:0]
	// Only spaces and tabs delimit fields. Restart at the beginning of
	// the current field if it needs quoting or escape handling.
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t':
			if start < i {
				fields = append(fields, s[start:i])
			}
			start = i + 1
		case '\\', '\'', '"':
			return splitQuotedShell(s[start:], fields)
		}
	}
	if start < len(s) {
		fields = append(fields, s[start:])
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return fields, nil
}

func splitQuotedShell(s string, fields []string) ([]string, error) {
	for s != "" {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			break
		}
		if size := quotedLiteralSize(s); size != 0 {
			fields = append(fields, s[1:size-1])
			s = s[size:]
			continue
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

// quotedLiteralSize returns the size including both quotes when the whole
// field is a literal. Escapes in double quotes and joined spans need parsing.
func quotedLiteralSize(s string) int {
	if s[0] != '\'' && s[0] != '"' {
		return 0
	}
	end := 1 + strings.IndexByte(s[1:], s[0])
	if end == 0 || end+1 < len(s) && s[end+1] != ' ' && s[end+1] != '\t' {
		return 0
	}
	if s[0] == '"' && strings.IndexByte(s[1:end], '\\') >= 0 {
		return 0
	}
	return end + 1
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
