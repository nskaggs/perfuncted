package find

import (
	"context"
	"errors"
	"image"
	"image/color"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/executil"
)

func TestTesseractProviderRecognizesRenderedLocalText(t *testing.T) {
	provider, err := NewTesseractProvider("", "eng")
	if errors.Is(err, ErrOCRProviderUnavailable) {
		t.Skip("optional local Tesseract is not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	const scale = 12
	glyphs := map[rune][]string{
		'H': {"10001", "10001", "10001", "11111", "10001", "10001", "10001"},
		'E': {"11111", "10000", "10000", "11110", "10000", "10000", "11111"},
		'L': {"10000", "10000", "10000", "10000", "10000", "10000", "11111"},
		'O': {"01110", "10001", "10001", "10001", "10001", "10001", "01110"},
	}
	img := image.NewGray(image.Rect(0, 0, 420, 140))
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := 0; x < img.Bounds().Dx(); x++ {
			img.SetGray(x, y, color.Gray{Y: 255})
		}
	}
	xOrigin, yOrigin := 12, 24
	for i, letter := range []rune("HELLO") {
		for y, row := range glyphs[letter] {
			for x, bit := range row {
				if bit != '1' {
					continue
				}
				for sy := 0; sy < scale; sy++ {
					for sx := 0; sx < scale; sx++ {
						img.SetGray(xOrigin+i*7*scale+x*scale+sx, yOrigin+y*scale+sy, color.Gray{Y: 0})
					}
				}
			}
		}
	}
	result, err := RecognizeTextInImage(context.Background(), img, "HELLO", TextOptions{Recognizer: provider, MatchMode: TextMatchExact})
	if err != nil {
		t.Fatal(err)
	}
	if result.CoordinateSpace != "image-pixels" || len(result.Matches) != 1 || result.Matches[0].Text != "HELLO" || result.Matches[0].PixelRect.Empty() || result.Matches[0].Confidence == nil {
		t.Fatalf("Tesseract image query result=%+v", result)
	}
}

const validTesseractHeader = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n"

type canceledOCRPixels struct {
	*image.NRGBA
	cancel context.CancelFunc
	reads  int
}

func (img *canceledOCRPixels) At(x, y int) color.Color {
	img.reads++
	if img.reads == 4096 {
		img.cancel()
	}
	return img.NRGBA.At(x, y)
}

func TestTesseractProviderInterruptsPNGEncoding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const width, height = 1024, 1024
	img := &canceledOCRPixels{NRGBA: image.NewNRGBA(image.Rect(0, 0, width, height)), cancel: cancel}
	random := rand.New(rand.NewPCG(15, 31))
	for i := range img.Pix {
		img.Pix[i] = byte(random.Uint32())
	}
	provider := &TesseractProvider{executable: filepath.Join(t.TempDir(), "must-not-start"), language: "eng"}
	if _, err := provider.Recognize(ctx, img); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PNG returned %v", err)
	}
	if img.reads >= width*height/2 {
		t.Fatalf("PNG read %d pixels after cancellation at 4096 reads", img.reads)
	}
}

func TestParseTesseractTSVWordsAndConfidence(t *testing.T) {
	data := validTesseractHeader +
		"5\t1\t2\t3\t4\t1\t8\t9\t10\t11\t87.5\tContinue\n" +
		"5\t1\t2\t3\t4\t2\t20\t9\t15\t11\t92\tnow\n"
	words, err := parseTesseractTSV(t.Context(), []byte(data), 40, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(words) != 2 || words[0].Text != "Continue" || words[0].PixelRect != image.Rect(8, 9, 18, 20) || words[0].Page != 1 || words[0].Block != 2 || words[0].Paragraph != 3 || words[0].Line != 4 || words[0].Word != 1 || words[0].Confidence == nil || *words[0].Confidence != 87.5 {
		t.Fatalf("first word=%+v", words)
	}
}

func TestParseTesseractTSVUnicodeWordBoundaries(t *testing.T) {
	const row = "5\t1\t2\t3\t4\t1\t0\t0\t2\t2\t90\t"
	const surrounded = "\u2003café\u00a0"
	words, err := parseTesseractTSV(t.Context(), []byte(validTesseractHeader+row+surrounded+"\n"+row+"\u2003"), 10, 10)
	if err != nil || len(words) != 1 || words[0].Text != "café" {
		t.Fatalf("parse = %+v, %v", words, err)
	}
	if _, err := parseTesseractTSV(t.Context(), []byte(validTesseractHeader+row+"two\u2003words"), 10, 10); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("Unicode-separated words returned %v", err)
	}
}

func TestParseTesseractTSVRejectsMalformedUntrustedRows(t *testing.T) {
	cases := map[string]string{
		"header":                "wrong\theader\n",
		"columns":               validTesseractHeader + "5\t1\t2\n",
		"extra column":          validTesseractHeader + "5\t1\t2\t3\t4\t1\t0\t0\t2\t2\t90\tword\textra",
		"extra non-word column": validTesseractHeader + "1\t1\t0\t0\t0\t0\t0\t0\t2\t2\t-1\t\t",
		"negative coordinate":   validTesseractHeader + "5\t1\t2\t3\t4\t1\t-1\t0\t2\t2\t90\tbad\n",
		"outside image":         validTesseractHeader + "5\t1\t2\t3\t4\t1\t9\t9\t2\t2\t90\tbad\n",
		"invalid confidence":    validTesseractHeader + "5\t1\t2\t3\t4\t1\t0\t0\t2\t2\t101\tbad\n",
		"whitespace word":       validTesseractHeader + "5\t1\t2\t3\t4\t1\t0\t0\t2\t2\t90\ttwo words\n",
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseTesseractTSV(t.Context(), []byte(data), 10, 10); !errors.Is(err, ErrOCRRecognition) {
				t.Fatalf("error=%v", err)
			}
		})
	}
	if _, err := parseTesseractTSV(t.Context(), []byte(validTesseractHeader+"5\t1\t2\t3\t4\t1\t0\t0\t2\t2\tNaN\tbad\n"), 10, 10); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("NaN confidence error=%v", err)
	}
}

func TestTesseractDiscoveryPreservesCancellationCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("document closed")
	cancel(cause)
	provider, err := NewTesseractProviderContext(ctx, "must-not-start", "eng")
	if provider != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("provider = %v, error = %v", provider, err)
	}
}

func TestNewTesseractProviderRequiresSafeLanguageAndInstalledExecutable(t *testing.T) {
	if _, err := NewTesseractProvider(filepath.Join(t.TempDir(), "missing"), "eng"); !errors.Is(err, ErrOCRProviderUnavailable) {
		t.Fatalf("missing executable error=%v", err)
	}
	if _, err := NewTesseractProvider("tesseract", "eng;touch-owned-file"); !errors.Is(err, ErrOCRProviderUnavailable) {
		t.Fatalf("unsafe language error=%v", err)
	}
}

func TestTesseractLanguageDiagnosticsAreClassified(t *testing.T) {
	if !missingTesseractLanguage("Error opening data file /private/path/eng.traineddata") || missingTesseractLanguage("generic recognition failure") {
		t.Fatal("Tesseract language diagnostics were not classified")
	}

}

func TestBoundedOCRCommandKillsCanceledProcess(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep executable is not available for process-cancellation test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, err = runBoundedOCRCommand(ctx, sleep, []string{"30"}, nil, maxOCRTSVBytes)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command error=%v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("canceled child took %s to exit", time.Since(started))
	}
}

func TestTesseractCancellationReturnsCallerCause(t *testing.T) {
	cause := errors.New("recognition superseded")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(cause)
	provider := &TesseractProvider{executable: "unused-ocr-executable", language: "eng"}
	words, err := provider.Recognize(ctx, image.NewGray(image.Rect(0, 0, 2, 2)))
	if words != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("canceled recognition returned %v, %v, want both cancellation and %v", words, err, cause)
	}
}

func TestTesseractTSVCancellationDiscardsPartialWords(t *testing.T) {
	const firstRow = "5\t1\t1\t1\t1\t1\t0\t0\t2\t2\t90\tword\n"
	cause := errors.New("recognition superseded while parsing")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	input := &cancelDuringTSV{Context: ctx, cancel: func() { cancel(cause) }}
	words, err := parseTesseractTSV(input, []byte(validTesseractHeader+firstRow+"partial row"), 2, 2)
	if words != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatalf("canceled TSV returned %v, %v, want both cancellation and %v", words, err, cause)
	}
}

type cancelDuringTSV struct {
	context.Context
	cancel func()
	checks int
}

func (c *cancelDuringTSV) Err() error {
	c.checks++
	if c.checks == 3 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestOCRCommandBoundsPipeOutput(t *testing.T) {
	const script = "head -c 17000 /dev/zero >&2; exec sleep 2"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, stderr, err := runBoundedOCRCommand(ctx, "sh", []string{"-c", script}, nil, maxOCRTSVBytes)
	if !errors.Is(err, executil.ErrOutputLimit) || len(stderr) != maxOCRStderr {
		t.Fatalf("stderr bytes=%d err=%v", len(stderr), err)
	}
}

func TestTesseractWordLimitCountsOnlyWords(t *testing.T) {
	const word = "5\t1\t1\t1\t1\t1\t0\t0\t2\t2\t90\tword\n"
	const trailer = "4\t1\t1\t1\t2\t0\t0\t0\t2\t2\t-1\t\n5\t1\t1\t1\t2\t1\t0\t0\t2\t2\t90\t \n"
	data := validTesseractHeader + strings.Repeat(word, maxOCRWords) + trailer
	words, err := parseTesseractTSV(t.Context(), []byte(data), 2, 2)
	if err != nil || len(words) != maxOCRWords {
		t.Fatalf("word limit with structural and blank rows: got %d words, %v", len(words), err)
	}
	if _, err := parseTesseractTSV(t.Context(), []byte(data+word), 2, 2); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("extra word: %v", err)
	}
}

func TestOCRCommandBoundsWaitForInheritedPipes(t *testing.T) {
	_, _, err := runBoundedOCRCommand(context.Background(), "sh", []string{"-c", "sleep 2 &"}, nil, maxOCRTSVBytes)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("inherited output pipes: %v", err)
	}
}

func TestTesseractProviderKeepsResolvedRelativeExecutable(t *testing.T) {
	t.Chdir(t.TempDir())
	const script = "#!/bin/sh\nif [ \"$1\" = --list-langs ]; then echo eng; else cat >/dev/null; printf '%s' '" + validTesseractHeader + "'; fi\n"
	if err := os.WriteFile("engine", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	provider, err := NewTesseractProvider("./engine", "eng")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if _, err := provider.Recognize(context.Background(), image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
}
