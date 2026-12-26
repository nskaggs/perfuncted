package find

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
)

const (
	maxOCRPNGBytes = 32 << 20
	maxOCRTSVBytes = 4 << 20
	maxOCRStderr   = 16 << 10
	maxOCRLangList = 64 << 10
)

func validTesseractLanguage(language string) bool {
	for part := range strings.SplitSeq(language, "+") {
		if part == "" {
			return false
		}
		for i := range len(part) {
			c := part[i]
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
				return false
			}
		}
	}
	return true
}

// TesseractProvider runs an optional local Tesseract executable without a
// shell, temporary files, network access, or unbounded output. Construct it
// explicitly with NewTesseractProvider; the default Perfuncted runtime never
// enables OCR implicitly.
type TesseractProvider struct {
	executable string
	language   string
}

// NewTesseractProvider resolves the executable before callers capture a
// screen. An empty executable selects "tesseract" from PATH. Language is a
// Tesseract language identifier such as "eng" or "eng+deu".
func NewTesseractProvider(executable, language string) (*TesseractProvider, error) {
	return NewTesseractProviderContext(context.Background(), executable, language)
}

// NewTesseractProviderContext resolves the executable and checks installed
// languages within the caller's deadline and the two-second discovery limit.
func NewTesseractProviderContext(ctx context.Context, executable, language string) (*TesseractProvider, error) {
	ctx, cancel := context.WithTimeout(contextutil.Default(ctx), 2*time.Second)
	defer cancel()
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	if executable == "" {
		executable = "tesseract"
	}
	if !validTesseractLanguage(language) {
		return nil, fmt.Errorf("find: invalid Tesseract language %q: %w", language, ErrOCRProviderUnavailable)
	}
	path, err := exec.LookPath(executable)
	if err == nil && !filepath.IsAbs(path) {
		// Retain the original path components: cleaning link/../engine can
		// change which executable the filesystem resolves.
		var cwd string
		cwd, err = os.Getwd()
		path = cwd + string(os.PathSeparator) + path
	}
	if err != nil {
		return nil, fmt.Errorf("find: resolve Tesseract executable: %w: %w", ErrOCRProviderUnavailable, err)
	}
	stdout, _, err := runBoundedOCRCommand(ctx, path, []string{"--list-langs"}, nil, maxOCRLangList)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return nil, fmt.Errorf("find: query Tesseract languages: %w: %w", ErrOCRProviderUnavailable, ctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("find: query Tesseract languages: %w", ErrOCRProviderUnavailable)
	}
	available := map[string]bool{}
	for _, languageLine := range strings.Split(string(stdout), "\n") {
		languageLine = strings.TrimSpace(languageLine)
		if languageLine != "" && !strings.HasPrefix(languageLine, "List of available languages") {
			available[languageLine] = true
		}
	}
	for _, requestedLanguage := range strings.Split(language, "+") {
		if !available[requestedLanguage] {
			return nil, fmt.Errorf("find: Tesseract language %q is not installed: %w", requestedLanguage, ErrOCRProviderUnavailable)
		}
	}
	return &TesseractProvider{executable: path, language: language}, nil
}

// Name identifies the local OCR engine.
func (p *TesseractProvider) Name() string { return "tesseract" }

// Language reports the language configuration selected for this provider.
func (p *TesseractProvider) Language() string { return p.language }

// Recognize sends a bounded PNG over stdin and parses Tesseract TSV output.
// Tesseract's relative word boxes are returned in image pixel coordinates.
func (p *TesseractProvider) Recognize(ctx context.Context, img image.Image) ([]OCRWord, error) {
	if p == nil || p.executable == "" || p.language == "" {
		return nil, fmt.Errorf("%w: Tesseract provider was not constructed", ErrOCRProviderUnavailable)
	}
	ctx = contextutil.Default(ctx)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	input, width, height, err := encodeTesseractInput(ctx, img)
	if err != nil {
		return nil, err
	}
	stdout, stderr, runErr := runBoundedOCRCommand(ctx, p.executable, []string{"stdin", "stdout", "--psm", "6", "-l", p.language, "tsv"}, input, maxOCRTSVBytes)
	if runErr != nil {
		if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(runErr, executil.ErrOutputLimit) {
			return nil, fmt.Errorf("find: Tesseract output exceeded configured limit: %w", ErrOCRRecognition)
		}
		if missingTesseractLanguage(string(stderr)) {
			return nil, fmt.Errorf("find: Tesseract language %q became unavailable: %w", p.language, ErrOCRProviderUnavailable)
		}
		return nil, fmt.Errorf("find: Tesseract process failed: %w", runErr)
	}
	return parseTesseractTSV(ctx, stdout, width, height)
}

func runBoundedOCRCommand(ctx context.Context, executable string, args []string, input []byte, stdoutLimit int) (stdout, stderr []byte, err error) {
	ctx = contextutil.Default(ctx)
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return nil, nil, ctxErr
	}
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdoutBuffer := executil.BoundedBuffer{Limit: stdoutLimit, OnOverflow: cancel}
	stderrBuffer := executil.BoundedBuffer{Limit: maxOCRStderr, OnOverflow: cancel}
	cmd := exec.CommandContext(commandCtx, executable, args...)
	// A wrapper can exit while a child still holds its output pipes open.
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout, cmd.Stderr = &stdoutBuffer, &stderrBuffer
	err = cmd.Run()
	if stdoutBuffer.Overflowed() || stderrBuffer.Overflowed() {
		err = executil.ErrOutputLimit
	}
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		err = ctxErr
	}
	return stdoutBuffer.Bytes(), stderrBuffer.Bytes(), err
}

func missingTesseractLanguage(stderr string) bool {
	return strings.Contains(stderr, "Failed loading language") || strings.Contains(stderr, "Error opening data file")
}

func parseTesseractTSV(ctx context.Context, data []byte, width, height int) ([]OCRWord, error) {
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxOCRTSVBytes || !utf8.Valid(data) {
		return nil, fmt.Errorf("find: malformed or oversized Tesseract TSV: %w", ErrOCRRecognition)
	}
	header, rows, _ := strings.Cut(string(data), "\n")
	header = strings.TrimSuffix(header, "\r")
	if header != "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext" {
		return nil, fmt.Errorf("find: malformed Tesseract TSV header: %w", ErrOCRRecognition)
	}
	words := make([]OCRWord, 0, 64)
	for line := range strings.SplitSeq(rows, "\n") {
		if err := contextutil.ErrorWithCause(ctx); err != nil {
			return nil, err
		}
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		word, ok, err := parseTesseractTSVRow(line, width, height)
		if err != nil {
			return nil, err
		}
		if ok {
			if len(words) >= maxOCRWords {
				return nil, fmt.Errorf("find: Tesseract returned too many words: %w", ErrOCRRecognition)
			}
			words = append(words, word)
		}
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return nil, err
	}
	return words, nil
}

func parseTesseractTSVRow(line string, width, height int) (OCRWord, bool, error) {
	row, valid := splitTesseractRow(line)
	if !valid {
		return OCRWord{}, false, fmt.Errorf("find: malformed Tesseract TSV row: %w", ErrOCRRecognition)
	}
	level, err := strconv.Atoi(row[0])
	if err != nil || level < 1 || level > 5 {
		return OCRWord{}, false, fmt.Errorf("find: invalid Tesseract TSV level: %w", ErrOCRRecognition)
	}
	if level != 5 {
		return OCRWord{}, false, nil
	}
	return parseTesseractWord(row[:], width, height)
}

func splitTesseractRow(line string) (row [12]string, ok bool) {
	for i := range len(row) - 1 {
		row[i], line, ok = strings.Cut(line, "\t")
		if !ok {
			return row, false
		}
	}
	row[len(row)-1] = line
	return row, !strings.ContainsRune(line, '\t')
}

func encodeTesseractInput(ctx context.Context, img image.Image) ([]byte, int, int, error) {
	if err := validateOCRImage(img); err != nil {
		return nil, 0, 0, fmt.Errorf("%w: %w", ErrInvalidFrame, err)
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	input := executil.BoundedBuffer{Limit: maxOCRPNGBytes}
	dst := contextutil.Writer(ctx, &input)
	// The PNG is used once over a local pipe. Keep the faster lossless encode
	// for frames whose 16-bit RGBA pixels and PNG framing fit the input budget.
	encoder := png.Encoder{CompressionLevel: png.DefaultCompression}
	var err error
	var encoded bool
	if width*height <= maxOCRPNGBytes/10 {
		encoder.CompressionLevel = png.BestSpeed
		encoded, err = capture.TryEncodeFastPNG(ctx, dst, img)
	}
	if err == nil && !encoded {
		err = encoder.Encode(dst, img)
	}
	if err != nil {
		if input.Overflowed() {
			return nil, 0, 0, fmt.Errorf("find: Tesseract input PNG exceeded %d bytes: %w", maxOCRPNGBytes, ErrInvalidFrame)
		}
		if errors.Is(err, ctx.Err()) {
			err = contextutil.ErrorWithCause(ctx)
		}
		return nil, 0, 0, fmt.Errorf("find: encode Tesseract input PNG: %w", err)
	}
	return input.Bytes(), width, height, nil
}

func parseTesseractWord(row []string, width, height int) (OCRWord, bool, error) {
	text := row[11]
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return OCRWord{}, false, nil
	}
	if len(text) > maxOCRWordBytes || !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return OCRWord{}, false, fmt.Errorf("find: invalid Tesseract word text: %w", ErrOCRRecognition)
	}
	ids, coords, err := parseTesseractWordGeometry(row, width, height)
	if err != nil {
		return OCRWord{}, false, err
	}
	confidence, err := strconv.ParseFloat(row[10], 64)
	if err != nil || math.IsNaN(confidence) || math.IsInf(confidence, 0) || confidence < 0 || confidence > 100 {
		return OCRWord{}, false, fmt.Errorf("find: invalid Tesseract confidence: %w", ErrOCRRecognition)
	}
	return OCRWord{Text: trimmed, PixelRect: image.Rect(coords[0], coords[1], coords[0]+coords[2], coords[1]+coords[3]), Confidence: &confidence, Page: ids[0], Block: ids[1], Paragraph: ids[2], Line: ids[3], Word: ids[4]}, true, nil
}
func parseTesseractWordGeometry(row []string, width, height int) ([5]int, [4]int, error) {
	var ids [5]int
	var coords [4]int
	for i := range ids {
		n, err := strconv.Atoi(row[i+1])
		if err != nil || n < 0 {
			return ids, coords, fmt.Errorf("find: invalid Tesseract TSV identity: %w", ErrOCRRecognition)
		}
		ids[i] = n
	}
	for i := range coords {
		n, err := strconv.Atoi(row[i+6])
		if err != nil || n < 0 {
			return ids, coords, fmt.Errorf("find: invalid Tesseract TSV bounds: %w", ErrOCRRecognition)
		}
		coords[i] = n
	}
	if coords[2] <= 0 || coords[3] <= 0 || coords[0] > width-coords[2] || coords[1] > height-coords[3] {
		return ids, coords, fmt.Errorf("find: Tesseract word box exceeds input image: %w", ErrOCRRecognition)
	}
	return ids, coords, nil
}
