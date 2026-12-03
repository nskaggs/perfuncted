package find

import (
	"context"
	"errors"
	"image"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode"
)

type textTestCapture struct {
	capture VerifiedTemplateCapture
	err     error
	calls   int
}

func (s *textTestCapture) GrabVerified(_ context.Context, area image.Rectangle) (VerifiedTemplateCapture, error) {
	s.calls++
	if s.err != nil {
		return VerifiedTemplateCapture{}, s.err
	}
	if s.capture.DesktopRect != area {
		return VerifiedTemplateCapture{}, ErrUnverifiedCaptureGeometry
	}
	return s.capture, nil
}

type textTestRecognizer struct {
	words  []OCRWord
	err    error
	calls  int
	cancel context.CancelFunc
}

func (*textTestRecognizer) Name() string     { return "fixture" }
func (*textTestRecognizer) Language() string { return "eng" }
func (r *textTestRecognizer) Recognize(_ context.Context, _ image.Image) ([]OCRWord, error) {
	r.calls++
	if r.cancel != nil {
		r.cancel()
	}
	return r.words, r.err
}

func TestOCRWordMatchesLowercaseOracle(t *testing.T) {
	words := []string{"İSTANBUL", "istanbul", "KEY", "key", "ſ", "S", "Σ", "σ", "ς", "\ufffd", "word\ufffd", "WORD"}
	for _, mode := range []TextMatchMode{TextMatchExact, TextMatchNormalizeWhitespace, TextMatchNormalizeCase, TextMatchNormalize} {
		for _, word := range words {
			for _, query := range words {
				wantWord, wantQuery := word, query
				if mode == TextMatchNormalizeCase || mode == TextMatchNormalize {
					wantWord, wantQuery = strings.Map(unicode.ToLower, word), strings.Map(unicode.ToLower, query)
				}
				if got, want := ocrWordMatches(word, wantQuery, mode), wantWord == wantQuery; got != want {
					t.Fatalf("mode %q word %q query %q: got %t, want %t", mode, word, query, got, want)
				}
			}
		}
	}
}

func TestOCRLineSortPreservesProviderOrderForTiedWords(t *testing.T) {
	box := image.Rect(2, 3, 7, 8)
	provider := &textTestRecognizer{words: []OCRWord{
		{Text: "first", Word: 1, PixelRect: box},
		{Text: "second", Word: 1, PixelRect: box},
	}}
	img := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	got, err := RecognizeTextInImage(context.Background(), img, "first second", TextOptions{Recognizer: provider})
	if err != nil || len(got.Matches) != 1 || got.Matches[0].Text != "first second" || got.Matches[0].Rect != box {
		t.Fatalf("tied words: got %+v, %v", got, err)
	}
}

func TestOCRGroupingPreservesInterleavedOrderAndOwnsWords(t *testing.T) {
	box := image.Rect(1, 2, 5, 7)
	words := []OCRWord{
		{Text: "first", PixelRect: box, Line: 1},
		{Text: "other", PixelRect: box, Page: 2, Line: 1},
		{Text: "second", PixelRect: box, Line: 1},
	}
	original := slices.Clone(words)
	groups, err := groupOCRWords(context.Background(), words, box)
	if err != nil {
		t.Fatal(err)
	}
	line := groups.line(ocrLineKey{line: 1})
	other := groups.line(ocrLineKey{page: 2, line: 1})
	if !slices.Equal(line, []OCRWord{words[0], words[2]}) || !slices.Equal(other, []OCRWord{words[1]}) {
		t.Fatalf("grouped lines: %+v and %+v", line, other)
	}
	if cap(line) != len(line) || cap(other) != len(other) {
		t.Fatalf("group storage exceeds line bounds: %d/%d and %d/%d", len(line), cap(line), len(other), cap(other))
	}
	line[0], line[1] = line[1], line[0]
	if !slices.Equal(words, original) || other[0] != original[1] {
		t.Fatal("editing a line changed provider storage or another line")
	}
}

func TestOCRResultConfidenceSlotsRemainIndependentAfterCap(t *testing.T) {
	confidence := 93.5
	words := make([]OCRWord, 72)
	for i := range words {
		words[i] = OCRWord{Text: "CAFÉ", PixelRect: image.Rect(0, i*4, 4, i*4+3), Line: i, Confidence: &confidence}
	}
	words[2].Confidence = nil
	provider := &textTestRecognizer{words: words}
	options := TextOptions{Recognizer: provider, MatchMode: TextMatchNormalizeCase, MaxResults: 40}
	img := image.NewNRGBA(image.Rect(0, 0, 8, len(words)*4))
	result, err := RecognizeTextInImage(context.Background(), img, "café", options)
	if err != nil || !result.Truncated || len(result.Matches) != 40 {
		t.Fatalf("capped result count=%d truncated=%t, err=%v", len(result.Matches), result.Truncated, err)
	}
	slots := make(map[*float64]bool)
	for i, match := range result.Matches {
		if match.Rect != words[i].PixelRect {
			t.Fatalf("match %d out of order: %+v", i, match)
		}
		if i == 2 {
			if match.Confidence != nil {
				t.Fatal("unknown confidence became known")
			}
			continue
		}
		slot := match.Confidence
		if slot == nil || slot == &confidence || *slot != confidence || slots[slot] {
			t.Fatalf("match %d does not own its confidence", i)
		}
		slots[slot] = true
	}
	*result.Matches[34].Confidence = 1
	if confidence != 93.5 || *result.Matches[35].Confidence != 93.5 {
		t.Fatal("editing one match changed another confidence")
	}
	// A valid early span and a low result cap must not hide a later error.
	words[len(words)-1].PixelRect = image.Rectangle{}
	got, err := RecognizeTextInImage(context.Background(), img, "café", options)
	if !errors.Is(err, ErrOCRRecognition) || got.Provider != "" || got.Matches != nil {
		t.Fatalf("late invalid word returned %+v, %v", got, err)
	}
}

func TestFindTextMapsNormalizedPhraseAndOrdersMultipleMatches(t *testing.T) {
	area := image.Rect(100, 200, 120, 220)
	img := image.NewNRGBA(image.Rect(0, 0, 40, 40))
	confidence := 90.0
	words := []OCRWord{
		{Text: "Invoice", PixelRect: image.Rect(4, 4, 20, 14), Confidence: &confidence, Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 1},
		{Text: "PAID", PixelRect: image.Rect(22, 4, 34, 14), Confidence: &confidence, Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 2},
		{Text: "Invoice", PixelRect: image.Rect(4, 28, 20, 38), Confidence: &confidence, Page: 1, Block: 1, Paragraph: 1, Line: 2, Word: 1},
		{Text: "PAID", PixelRect: image.Rect(22, 28, 34, 38), Confidence: &confidence, Page: 1, Block: 1, Paragraph: 1, Line: 2, Word: 2},
	}
	backend := &textTestCapture{capture: VerifiedTemplateCapture{Image: img, DesktopRect: area, PixelScale: 2}}
	provider := &textTestRecognizer{words: words}
	got, err := RecognizeText(context.Background(), backend, area, "Invoice   paid", TextOptions{Recognizer: provider, MatchMode: TextMatchNormalize, MaxResults: 4})
	if err != nil {
		t.Fatal(err)
	}
	if backend.calls != 1 || provider.calls != 1 || len(got.Matches) != 2 || got.Truncated {
		t.Fatalf("calls=%d/%d result=%+v", backend.calls, provider.calls, got)
	}
	if got.Provider != "fixture" || got.Language != "eng" || got.SourceRect != area {
		t.Fatalf("provenance=%+v", got)
	}
	wantRects := []image.Rectangle{image.Rect(102, 202, 117, 207), image.Rect(102, 214, 117, 219)}
	for i, want := range wantRects {
		if got.Matches[i].Rect != want {
			t.Fatalf("match %d rect=%v want %v", i, got.Matches[i].Rect, want)
		}
		if got.Matches[i].Text != "Invoice PAID" || got.Matches[i].Confidence == nil || *got.Matches[i].Confidence != 90 {
			t.Fatalf("match %d=%+v", i, got.Matches[i])
		}
	}
}

func TestFindTextExactNoMatchAndResultLimit(t *testing.T) {
	area := image.Rect(0, 0, 20, 20)
	img := image.NewNRGBA(image.Rect(0, 0, 20, 20))
	words := make([]OCRWord, 0, 3)
	for i := 0; i < 3; i++ {
		words = append(words, OCRWord{Text: "Go", PixelRect: image.Rect(i*6, 0, i*6+4, 5), Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: i + 1})
	}
	backend := &textTestCapture{capture: VerifiedTemplateCapture{Image: img, DesktopRect: area, PixelScale: 1}}
	provider := &textTestRecognizer{words: words}
	got, err := RecognizeText(context.Background(), backend, area, "Go", TextOptions{Recognizer: provider, MatchMode: TextMatchExact, MaxResults: 2})
	if err != nil || len(got.Matches) != 2 || !got.Truncated {
		t.Fatalf("limited=%+v err=%v", got, err)
	}
	got, err = RecognizeText(context.Background(), backend, area, "go", TextOptions{Recognizer: provider, MatchMode: TextMatchExact})
	if err != nil || len(got.Matches) != 0 || got.Matches == nil {
		t.Fatalf("no-match=%+v err=%v", got, err)
	}
	got, err = RecognizeText(context.Background(), backend, area, "Go", TextOptions{Recognizer: provider, MatchMode: TextMatchNormalizeCase})
	if err != nil || len(got.Matches) != 3 {
		t.Fatalf("normalized=%+v err=%v", got, err)
	}
}

func TestFindTextUnicodeCaseAndExactWhitespaceModes(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 40, 10))
	provider := &textTestRecognizer{words: []OCRWord{
		{Text: "CAFÉ", PixelRect: image.Rect(0, 0, 16, 8), Line: 1, Word: 1},
		{Text: "ÉTÉ", PixelRect: image.Rect(18, 0, 30, 8), Line: 1, Word: 2},
	}}
	options := TextOptions{Recognizer: provider, MatchMode: TextMatchNormalizeCase}
	got, err := RecognizeTextInImage(context.Background(), img, "café été", options)
	if err != nil || len(got.Matches) != 1 || got.Matches[0].Text != "CAFÉ ÉTÉ" {
		t.Fatalf("Unicode case match = %+v, error = %v", got, err)
	}
	got, err = RecognizeTextInImage(context.Background(), img, "café été", TextOptions{Recognizer: provider})
	if err != nil || len(got.Matches) != 0 {
		t.Fatalf("default exact match = %+v, error = %v", got, err)
	}
	if err := ValidateTextOptions("café  été", TextOptions{Recognizer: provider}); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("default exact whitespace error = %v", err)
	}
	if err := ValidateTextOptions("café  été", TextOptions{Recognizer: provider, MatchMode: TextMatchNormalizeWhitespace}); err != nil {
		t.Fatalf("normalized whitespace error = %v", err)
	}
}

func TestFindTextRejectsProviderAndGeometryFailuresBeforeReturningMatches(t *testing.T) {
	area := image.Rect(0, 0, 4, 4)
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	provider := &textTestRecognizer{words: []OCRWord{{Text: "bad", PixelRect: image.Rect(0, 0, 0, 2)}}}
	backend := &textTestCapture{capture: VerifiedTemplateCapture{Image: img, DesktopRect: area, PixelScale: 1}}
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{}); !errors.Is(err, ErrOCRProviderUnavailable) || backend.calls != 0 {
		t.Fatalf("provider preflight err=%v capture calls=%d", err, backend.calls)
	}
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("invalid word error=%v", err)
	}
	provider.err = errors.New("fixture recognition failed")
	provider.words = nil
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("provider error=%v", err)
	}
	backend.capture.PixelScale = 0
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRGeometry) {
		t.Fatalf("geometry error=%v", err)
	}
	backend.capture = VerifiedTemplateCapture{Image: image.NewNRGBA(image.Rect(0, 0, 2, 4)), DesktopRect: area, PixelScale: 1}
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRGeometry) || provider.calls != 2 {
		t.Fatalf("clipped capture error=%v recognizer calls=%d", err, provider.calls)
	}
}

func TestFindTextRejectsInvalidBoundsConfidenceAndQueryBeforeCapture(t *testing.T) {
	area := image.Rect(0, 0, 10, 10)
	img := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	backend := &textTestCapture{capture: VerifiedTemplateCapture{Image: img, DesktopRect: area, PixelScale: 1}}
	provider := &textTestRecognizer{words: []OCRWord{{Text: "x", PixelRect: image.Rect(9, 9, 11, 11)}}}
	if _, err := RecognizeText(context.Background(), backend, area, " \t", TextOptions{Recognizer: provider}); !errors.Is(err, ErrInvalidFrame) || backend.calls != 0 {
		t.Fatalf("query preflight err=%v calls=%d", err, backend.calls)
	}
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("bounds error=%v", err)
	}
	confidence := math.NaN()
	provider.words = []OCRWord{{Text: "x", PixelRect: image.Rect(0, 0, 1, 1), Confidence: &confidence}}
	if _, err := RecognizeText(context.Background(), backend, area, "x", TextOptions{Recognizer: provider}); !errors.Is(err, ErrOCRRecognition) {
		t.Fatalf("confidence error=%v", err)
	}
}

func TestFindTextInImageUsesImagePixelCoordinatesWithoutScreenCapture(t *testing.T) {
	img := image.NewNRGBA(image.Rect(5, 7, 15, 17))
	provider := &textTestRecognizer{words: []OCRWord{{Text: "canvas", PixelRect: image.Rect(2, 3, 8, 6), Page: 1, Block: 1, Paragraph: 1, Line: 1, Word: 1}}}
	got, err := RecognizeTextInImage(context.Background(), img, "canvas", TextOptions{Recognizer: provider})
	if err != nil {
		t.Fatal(err)
	}
	if got.CoordinateSpace != "image-pixels" || got.SourceRect != image.Rect(0, 0, 10, 10) || len(got.Matches) != 1 || got.Matches[0].Rect != image.Rect(2, 3, 8, 6) {
		t.Fatalf("result=%+v", got)
	}
}

func TestRecognizeTextDiscardsProviderOutputAfterCancellation(t *testing.T) {
	area := image.Rect(0, 0, 2, 2)
	img := image.NewNRGBA(area)
	backend := &textTestCapture{capture: VerifiedTemplateCapture{Image: img, DesktopRect: area, PixelScale: 1}}
	ctx, cancel := context.WithCancel(context.Background())
	provider := &textTestRecognizer{words: []OCRWord{{Text: "secret", PixelRect: image.Rect(0, 0, 1, 1)}}, cancel: cancel}
	got, err := RecognizeText(ctx, backend, area, "secret", TextOptions{Recognizer: provider})
	if !errors.Is(err, context.Canceled) || len(got.Matches) != 0 || got.Provider != "" {
		t.Fatalf("result=%+v error=%v", got, err)
	}
}

func TestReviewOCRLimitPreservesGlobalReadingOrder(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	recognizer := &textTestRecognizer{words: []OCRWord{
		{Text: "Other", PixelRect: image.Rect(1, 1, 10, 11), Line: 1, Word: 1},
		{Text: "Go", PixelRect: image.Rect(20, 30, 30, 40), Line: 1, Word: 2},
		{Text: "Go", PixelRect: image.Rect(2, 10, 12, 20), Line: 2, Word: 1},
	}}
	got, err := RecognizeTextInImage(context.Background(), img, "Go", TextOptions{Recognizer: recognizer, MaxResults: 1})
	if err != nil || len(got.Matches) != 1 || !got.Truncated || got.Matches[0].PixelRect != image.Rect(2, 10, 12, 20) {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}

func TestOCRMatchCollectorMatchesFullStableSort(t *testing.T) {
	matches := make([]TextMatch, 129)
	for i := range matches {
		confidence := float64(i)
		x, y := (i*3)%4, (i*11)%7
		rect := image.Rect(x, y, x+1+i%3, y+2)
		matches[i] = TextMatch{Text: "CAFÉ", Rect: rect, PixelRect: rect, Confidence: &confidence}
	}
	sorted := slices.Clone(matches)
	slices.SortStableFunc(sorted, compareOCRMatches)
	for _, limit := range []int{1, 3, 8, 64, len(matches), defaultOCRMatches} {
		collector := ocrMatchCollector{limit: limit}
		for _, match := range matches {
			collector.add(match)
			if cap(collector.matches) > 2*limit || len(collector.matches) >= 2*limit {
				t.Fatalf("limit %d: retained %d of %d slots", limit, len(collector.matches), cap(collector.matches))
			}
		}
		collector.sortAndTrim()
		want := sorted[:min(limit, len(sorted))]
		if !slices.Equal(collector.matches, want) || collector.truncated != (limit < len(sorted)) {
			t.Fatalf("limit %d: result diverged from a full stable sort", limit)
		}
		for _, discarded := range collector.matches[len(collector.matches):cap(collector.matches)] {
			if discarded != (TextMatch{}) {
				t.Fatalf("limit %d: discarded match storage was not cleared", limit)
			}
		}
	}
}

func TestOCRRejectsMalformedPackedStorageBeforeRecognition(t *testing.T) {
	img := image.NewNRGBA(image.Rect(4, 8, 8, 12))
	img.Pix = img.Pix[:1]
	provider := &textTestRecognizer{}
	_, err := RecognizeTextInImage(context.Background(), img, "text", TextOptions{Recognizer: provider})
	if !errors.Is(err, ErrInvalidFrame) || provider.calls != 0 {
		t.Fatalf("error=%v recognizer calls=%d", err, provider.calls)
	}
	if _, _, _, err := encodeTesseractInput(context.Background(), img); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("PNG encoding error=%v", err)
	}
}
