package find

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"iter"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/util"
)

var (
	// ErrOCRProviderUnavailable reports that no explicitly selected local provider or language is available.
	ErrOCRProviderUnavailable = errors.New("find: OCR provider unavailable")
	// ErrOCRRecognition reports a failed or malformed provider response.
	ErrOCRRecognition = errors.New("find: OCR recognition failed")
	// ErrOCRGeometry reports that OCR pixel boxes cannot be mapped to trusted source coordinates.
	ErrOCRGeometry = errors.New("find: OCR capture geometry is unverified")
)

const (
	maxOCRWords       = 16_384
	maxOCRWordBytes   = 4_096
	maxOCRMatches     = 1_024
	defaultOCRMatches = 256
	maxOCRImagePixels = 16 * 1024 * 1024
)

// TextMatchMode controls how a query is compared with consecutive recognized
// words. Exact preserves case and the single spaces used between OCR words.
// The normalized modes optionally lowercase Unicode text and/or collapse
// Unicode whitespace to one ASCII space.
type TextMatchMode string

const (
	// TextMatchExact preserves case and single-space OCR token separators.
	TextMatchExact TextMatchMode = "exact"
	// TextMatchNormalizeCase lowercases Unicode text while preserving whitespace.
	TextMatchNormalizeCase TextMatchMode = "normalize-case"
	// TextMatchNormalizeWhitespace collapses Unicode whitespace without changing case.
	TextMatchNormalizeWhitespace TextMatchMode = "normalize-whitespace"
	// TextMatchNormalize lowercases Unicode text and collapses Unicode whitespace.
	TextMatchNormalize TextMatchMode = "normalize"
	// TextMatchLines returns one match per recognized line. Pass an empty
	// query. Words are joined with single spaces in provider word order.
	TextMatchLines TextMatchMode = "lines"
)

// OCRWord is one provider-recognized word in image pixel coordinates. The
// provider must return half-open, non-empty bounds inside the supplied image.
// Confidence, when present, uses that provider's 0..100 scale.
type OCRWord struct {
	Text       string
	PixelRect  image.Rectangle
	Confidence *float64
	Page       int
	Block      int
	Paragraph  int
	Line       int
	Word       int
}

// OCRRecognizer is an explicitly selected local recognition provider.
type OCRRecognizer interface {
	Name() string
	Language() string
	Recognize(context.Context, image.Image) ([]OCRWord, error)
}

// TextOptions selects the OCR provider and matching behavior. Exact matching
// is case-sensitive; the normalize modes control Unicode lowercasing and
// whitespace folding. MaxResults is bounded to limit repeated-label output.
type TextOptions struct {
	Recognizer OCRRecognizer
	MatchMode  TextMatchMode
	MaxResults int
}

// TextMatch contains one matched phrase. Rect uses the coordinate space named
// by TextResult.CoordinateSpace; PixelRect always uses captured-image pixels.
// Confidence is the mean of word confidences when every word provides one.
type TextMatch struct {
	Text       string          `json:"text"`
	Rect       image.Rectangle `json:"rect"`
	PixelRect  image.Rectangle `json:"pixel_rect"`
	Confidence *float64        `json:"confidence,omitempty"`
}

// TextResult records the requested capture provenance and its text matches.
// An empty Matches slice with nil error is a successful recognition with no
// query match. Truncated indicates that MaxResults limited the returned list.
type TextResult struct {
	Provider        string          `json:"provider"`
	Language        string          `json:"language"`
	CoordinateSpace string          `json:"coordinate_space"`
	SourceRect      image.Rectangle `json:"source_rect"`
	Matches         []TextMatch     `json:"matches"`
	Truncated       bool            `json:"truncated,omitempty"`
}

// RecognizeText captures a complete, backend-attested region once, runs the
// explicitly supplied OCR provider, and maps matching word boxes to desktop
// coordinates. Backends that cannot attest exact coverage and integer pixel
// scale fail closed.
func RecognizeText(ctx context.Context, sc VerifiedTemplateScreenshotter, area image.Rectangle, query string, options TextOptions) (TextResult, error) {
	ctx = contextutil.Default(ctx)
	if options.MatchMode == "" {
		options.MatchMode = TextMatchExact
	}
	if err := ValidateTextOptions(query, options); err != nil {
		return TextResult{}, err
	}
	if err := contextErr(ctx); err != nil {
		return TextResult{}, err
	}
	if area.Empty() {
		return TextResult{}, fmt.Errorf("find: OCR search area is empty: %w", ErrInvalidFrame)
	}
	if util.IsNil(sc) {
		return TextResult{}, fmt.Errorf("find: OCR screen backend %w", ErrOCRGeometry)
	}
	capture, err := sc.GrabVerified(ctx, area)
	if err != nil {
		return TextResult{}, fmt.Errorf("find: OCR capture: %w", err)
	}
	if err := contextErr(ctx); err != nil {
		return TextResult{}, err
	}
	if err := capture.ValidateRegion(area); err != nil {
		return TextResult{}, fmt.Errorf("%w: %w", ErrOCRGeometry, err)
	}
	if err := validateOCRImage(capture.Image); err != nil {
		return TextResult{}, err
	}
	return recognizeText(ctx, capture, query, options, "desktop")
}

// RecognizeTextInImage recognizes and searches an image supplied by the caller.
// It does not open a desktop session or require capture permissions. Returned
// Rect values use image-pixel coordinates and CoordinateSpace is "image-pixels".
func RecognizeTextInImage(ctx context.Context, img image.Image, query string, options TextOptions) (TextResult, error) {
	ctx = contextutil.Default(ctx)
	if options.MatchMode == "" {
		options.MatchMode = TextMatchExact
	}
	if err := ValidateTextOptions(query, options); err != nil {
		return TextResult{}, err
	}
	if err := contextErr(ctx); err != nil {
		return TextResult{}, err
	}
	if err := validateOCRImage(img); err != nil {
		return TextResult{}, err
	}
	bounds := img.Bounds()
	capture := VerifiedTemplateCapture{Image: img, DesktopRect: image.Rect(0, 0, bounds.Dx(), bounds.Dy()), PixelScale: 1}
	return recognizeText(ctx, capture, query, options, "image-pixels")
}

func validateOCRImage(img image.Image) error {
	if err := checkImage(img, "OCR input"); err != nil {
		return fmt.Errorf("%w: %w", ErrOCRGeometry, err)
	}
	if !validPackedImageLayout(img) {
		return fmt.Errorf("find: malformed OCR pixel storage: %w", ErrInvalidFrame)
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	if width <= 0 || height <= 0 || width > 8192 || height > 8192 || width > maxOCRImagePixels/height {
		return fmt.Errorf("find: OCR image dimensions %dx%d exceed supported limits: %w", width, height, ErrInvalidFrame)
	}
	return nil
}

func recognizeText(ctx context.Context, capture VerifiedTemplateCapture, query string, options TextOptions, coordinateSpace string) (TextResult, error) {
	words, err := options.Recognizer.Recognize(ctx, capture.Image)
	if err != nil {
		if ctxErr := contextErr(ctx); ctxErr != nil {
			return TextResult{}, ctxErr
		}
		return TextResult{}, fmt.Errorf("%w (%s): %w", ErrOCRRecognition, options.Recognizer.Name(), err)
	}
	if err := contextErr(ctx); err != nil {
		return TextResult{}, err
	}
	if len(words) > maxOCRWords {
		return TextResult{}, fmt.Errorf("find: OCR provider returned %d words (limit %d): %w", len(words), maxOCRWords, ErrOCRRecognition)
	}
	return matchOCRWords(ctx, words, capture, options.Recognizer, query, options, coordinateSpace)
}

// ValidateTextOptions performs side-effect-free OCR request validation. It is
// exported so a session facade can reject malformed requests before capture.
func ValidateTextOptions(query string, options TextOptions) error {
	if err := options.ValidateQuery(query); err != nil {
		return err
	}
	if util.IsNil(options.Recognizer) {
		return fmt.Errorf("%w: select a local OCR recognizer explicitly", ErrOCRProviderUnavailable)
	}
	if options.Recognizer.Name() == "" || options.Recognizer.Language() == "" {
		return fmt.Errorf("%w: recognizer must identify its provider and language", ErrOCRProviderUnavailable)
	}
	return nil
}

// ValidateQuery checks OCR matching options without requiring a recognizer.
func (options TextOptions) ValidateQuery(query string) error {
	if options.MatchMode == TextMatchLines {
		if query != "" {
			return fmt.Errorf("find: line extraction requires an empty query: %w", ErrInvalidFrame)
		}
	} else if strings.TrimSpace(query) == "" || len(query) > maxOCRWordBytes || !utf8.ValidString(query) || strings.ContainsRune(query, '\x00') {
		return fmt.Errorf("find: OCR query must be non-empty valid UTF-8 without NUL: %w", ErrInvalidFrame)
	}
	mode := options.MatchMode
	if mode == "" {
		mode = TextMatchExact
	}
	switch mode {
	case TextMatchExact, TextMatchNormalizeCase, TextMatchNormalizeWhitespace, TextMatchNormalize, TextMatchLines:
	default:
		return fmt.Errorf("find: unsupported OCR match mode %q: %w", options.MatchMode, ErrInvalidFrame)
	}
	if options.MaxResults < 0 || options.MaxResults > maxOCRMatches {
		return fmt.Errorf("find: OCR result limit must be in [0,%d]: %w", maxOCRMatches, ErrInvalidFrame)
	}
	return validateOCRQueryTokens(query, mode)
}

func validateOCRQueryTokens(query string, mode TextMatchMode) error {
	queryWords, err := ocrQueryTokens(query, mode)
	if err != nil {
		return fmt.Errorf("find: invalid OCR query whitespace: %w", ErrInvalidFrame)
	}
	if len(queryWords) > 128 {
		return fmt.Errorf("find: OCR query may contain at most 128 words: %w", ErrInvalidFrame)
	}
	return nil
}

type ocrLineKey struct{ page, block, paragraph, line int }

func matchOCRWords(ctx context.Context, words []OCRWord, capture VerifiedTemplateCapture, recognizer OCRRecognizer, query string, options TextOptions, coordinateSpace string) (TextResult, error) {
	bounds := capture.Image.Bounds()
	lines, err := groupOCRWords(ctx, words, image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	if err != nil {
		return TextResult{}, err
	}
	queryTokens, err := ocrQueryTokens(query, options.MatchMode)
	if err != nil || len(queryTokens) == 0 && options.MatchMode != TextMatchLines {
		return TextResult{}, fmt.Errorf("find: OCR query is empty after normalization: %w", ErrInvalidFrame)
	}
	result := TextResult{Provider: recognizer.Name(), Language: recognizer.Language(), CoordinateSpace: coordinateSpace, SourceRect: capture.DesktopRect, Matches: []TextMatch{}}
	limit := options.MaxResults
	if limit == 0 {
		limit = defaultOCRMatches
	}
	var confidences ocrConfidenceSlots
	collector := ocrMatchCollector{matches: result.Matches, limit: limit}
	for _, line := range sortedOCRLines(lines.all, len(lines.spans)) {
		if err := collectOCRLineMatches(ctx, &collector, lines.line(line.key), capture, queryTokens, options.MatchMode, &confidences); err != nil {
			return TextResult{}, err
		}
	}
	collector.sortAndTrim()
	if err := contextErr(ctx); err != nil {
		return TextResult{}, err
	}
	result.Matches = collector.matches
	result.Truncated = collector.truncated
	if result.Truncated {
		result.Matches = slices.Clone(result.Matches)
	}
	return result, nil
}

// Keep at most two batches of candidates while still checking every span.
// A stable trim retains the earliest discovery on ties, including ties
// between candidates already kept and candidates discovered later.
type ocrMatchCollector struct {
	matches   []TextMatch
	limit     int
	truncated bool
}

func (c *ocrMatchCollector) add(match TextMatch) {
	ceiling := 2 * c.limit
	if len(c.matches) == cap(c.matches) {
		next := min(ceiling, max(1, 2*cap(c.matches)))
		grown := make([]TextMatch, len(c.matches), next)
		copy(grown, c.matches)
		c.matches = grown
	}
	c.matches = append(c.matches, match)
	if len(c.matches) == ceiling {
		c.sortAndTrim()
	}
}

func (c *ocrMatchCollector) sortAndTrim() {
	slices.SortStableFunc(c.matches, compareOCRMatches)
	if len(c.matches) > c.limit {
		clear(c.matches[c.limit:])
		c.matches = c.matches[:c.limit]
		c.truncated = true
	}
}

func validOCRWord(word OCRWord, bounds image.Rectangle) bool {
	return utf8.ValidString(word.Text) && len(word.Text) <= maxOCRWordBytes &&
		word.Text != "" && strings.IndexFunc(word.Text, unicode.IsSpace) < 0 &&
		!strings.ContainsRune(word.Text, '\x00') && word.Page >= 0 && word.Block >= 0 &&
		word.Paragraph >= 0 && word.Line >= 0 && word.Word >= 0 &&
		!word.PixelRect.Empty() && word.PixelRect.In(bounds)
}

type ocrLineSpan struct{ start, end int }

type groupedOCRWords struct {
	spans map[ocrLineKey]ocrLineSpan
	words []OCRWord
}

func (g groupedOCRWords) line(key ocrLineKey) []OCRWord {
	span := g.spans[key]
	return g.words[span.start:span.end:span.end]
}

func (g groupedOCRWords) all(yield func(ocrLineKey, []OCRWord) bool) {
	for key, span := range g.spans {
		if !yield(key, g.words[span.start:span.end:span.end]) {
			return
		}
	}
}

func groupOCRWords(ctx context.Context, words []OCRWord, bounds image.Rectangle) (groupedOCRWords, error) {
	spans := make(map[ocrLineKey]ocrLineSpan)
	for _, word := range words {
		if err := contextErr(ctx); err != nil {
			return groupedOCRWords{}, err
		}
		if !validOCRWord(word, bounds) {
			return groupedOCRWords{}, fmt.Errorf("%w: provider returned invalid text or pixel bounds", ErrOCRRecognition)
		}
		if word.Confidence != nil && (math.IsNaN(*word.Confidence) || math.IsInf(*word.Confidence, 0) || *word.Confidence < 0 || *word.Confidence > 100) {
			return groupedOCRWords{}, fmt.Errorf("%w: provider returned invalid confidence", ErrOCRRecognition)
		}
		key := ocrLineKey{word.Page, word.Block, word.Paragraph, word.Line}
		span := spans[key]
		span.end++
		spans[key] = span
	}
	// Reserve one disjoint span per line. Fill in provider order so stable
	// sorts on the owned copy preserve ties even for interleaved input.
	offset := 0
	for key, count := range spans {
		spans[key] = ocrLineSpan{start: offset, end: offset}
		offset += count.end
	}
	packed := make([]OCRWord, len(words))
	for _, word := range words {
		if err := contextErr(ctx); err != nil {
			return groupedOCRWords{}, err
		}
		key := ocrLineKey{word.Page, word.Block, word.Paragraph, word.Line}
		span := spans[key]
		packed[span.end] = word
		span.end++
		spans[key] = span
	}
	return groupedOCRWords{spans: spans, words: packed}, nil
}

type orderedOCRLine struct {
	key  ocrLineKey
	x, y int
}

func sortedOCRLines(lines iter.Seq2[ocrLineKey, []OCRWord], count int) []orderedOCRLine {
	ordered := make([]orderedOCRLine, 0, count)
	for key, words := range lines {
		x, y := lineTopLeft(words)
		ordered = append(ordered, orderedOCRLine{key: key, x: x, y: y})
	}
	slices.SortFunc(ordered, func(a, b orderedOCRLine) int {
		// Compare without subtraction so large line IDs cannot overflow.
		if n := cmp.Compare(a.y, b.y); n != 0 {
			return n
		}
		if n := cmp.Compare(a.x, b.x); n != 0 {
			return n
		}
		if n := cmp.Compare(a.key.page, b.key.page); n != 0 {
			return n
		}
		if n := cmp.Compare(a.key.block, b.key.block); n != 0 {
			return n
		}
		if n := cmp.Compare(a.key.paragraph, b.key.paragraph); n != 0 {
			return n
		}
		return cmp.Compare(a.key.line, b.key.line)
	})
	return ordered
}

func collectOCRLineMatches(ctx context.Context, collector *ocrMatchCollector, line []OCRWord, capture VerifiedTemplateCapture, tokens []string, mode TextMatchMode, confidences *ocrConfidenceSlots) error {
	slices.SortStableFunc(line, func(a, b OCRWord) int {
		if n := cmp.Compare(a.Word, b.Word); n != 0 {
			return n
		}
		if n := cmp.Compare(a.PixelRect.Min.X, b.PixelRect.Min.X); n != 0 {
			return n
		}
		return cmp.Compare(a.PixelRect.Min.Y, b.PixelRect.Min.Y)
	})
	if mode == TextMatchLines {
		match, err := ocrSpanMatch(line, capture, confidences)
		if err != nil {
			return err
		}
		collector.add(match)
		return nil
	}
	for start := 0; start+len(tokens) <= len(line); start++ {
		if err := contextErr(ctx); err != nil {
			return err
		}
		span := line[start : start+len(tokens)]
		if !slices.EqualFunc(span, tokens, func(word OCRWord, token string) bool {
			return ocrWordMatches(word.Text, token, mode)
		}) {
			continue
		}
		match, err := ocrSpanMatch(span, capture, confidences)
		if err != nil {
			return err
		}
		collector.add(match)
	}
	return nil
}

// Each match gets its own value. Small chunks avoid allocating per match while
// limiting how much storage an individually retained confidence keeps alive.
type ocrConfidenceSlots struct {
	available []float64
	nextSize  int
}

func (slots *ocrConfidenceSlots) store(value float64) *float64 {
	if len(slots.available) == 0 {
		size := max(1, slots.nextSize)
		slots.available = make([]float64, size)
		slots.nextSize = min(32, size*2)
	}
	slot := &slots.available[0]
	*slot = value
	slots.available = slots.available[1:]
	return slot
}

func ocrSpanMatch(words []OCRWord, capture VerifiedTemplateCapture, confidences *ocrConfidenceSlots) (TextMatch, error) {
	textBytes := len(words) - 1 // Separating ASCII spaces.
	var pixelRect image.Rectangle
	var confidence float64
	confidenceKnown := true
	for offset, word := range words {
		textBytes += len(word.Text)
		if offset == 0 {
			pixelRect = word.PixelRect
		} else {
			pixelRect = pixelRect.Union(word.PixelRect)
		}
		if word.Confidence == nil {
			confidenceKnown = false
		} else {
			confidence += *word.Confidence
		}
	}
	mapped, err := mapOCRRect(pixelRect, capture)
	if err != nil {
		return TextMatch{}, err
	}
	match := TextMatch{Text: joinOCRSpanText(words, textBytes), Rect: mapped, PixelRect: pixelRect}
	if confidenceKnown {
		match.Confidence = confidences.store(confidence / float64(len(words)))
	}
	return match, nil
}

func joinOCRSpanText(words []OCRWord, textBytes int) string {
	if len(words) == 1 {
		return words[0].Text
	}
	var text strings.Builder
	text.Grow(textBytes)
	for i, word := range words {
		if i != 0 {
			text.WriteByte(' ')
		}
		text.WriteString(word.Text)
	}
	return text.String()
}

func compareOCRMatches(a, b TextMatch) int {
	if n := cmp.Compare(a.Rect.Min.Y, b.Rect.Min.Y); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Rect.Min.X, b.Rect.Min.X); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Rect.Max.Y, b.Rect.Max.Y); n != 0 {
		return n
	}
	return cmp.Compare(a.Text, b.Text)
}

func lineTopLeft(words []OCRWord) (x, y int) {
	if len(words) == 0 {
		return 0, 0
	}
	x, y = words[0].PixelRect.Min.X, words[0].PixelRect.Min.Y
	for _, word := range words[1:] {
		if word.PixelRect.Min.Y < y || word.PixelRect.Min.Y == y && word.PixelRect.Min.X < x {
			x, y = word.PixelRect.Min.X, word.PixelRect.Min.Y
		}
	}
	return x, y
}

func ocrQueryTokens(query string, mode TextMatchMode) ([]string, error) {
	tokens := strings.Fields(query)
	if len(tokens) == 0 {
		return nil, nil
	}
	if mode == TextMatchExact || mode == TextMatchNormalizeCase {
		position := 0
		for i, token := range tokens {
			if i > 0 {
				if position >= len(query) || query[position] != ' ' {
					return nil, fmt.Errorf("query whitespace does not match exact OCR token separators")
				}
				position++
			}
			if !strings.HasPrefix(query[position:], token) {
				return nil, fmt.Errorf("query whitespace does not match exact OCR token separators")
			}
			position += len(token)
		}
		if position != len(query) {
			return nil, fmt.Errorf("query whitespace does not match exact OCR token separators")
		}
	}
	if mode == TextMatchNormalizeCase || mode == TextMatchNormalize {
		for i := range tokens {
			tokens[i] = strings.Map(unicode.ToLower, tokens[i])
		}
	}
	return tokens, nil
}

// Tokens are already normalized and provider words have been validated.
// Compare lowercase runes directly so unsuccessful spans need no strings.
func ocrWordMatches(text, token string, mode TextMatchMode) bool {
	if text == token {
		return true
	}
	if mode != TextMatchNormalizeCase && mode != TextMatchNormalize {
		return false
	}
	for _, r := range text {
		want, width := utf8.DecodeRuneInString(token)
		if width == 0 || unicode.ToLower(r) != want {
			return false
		}
		token = token[width:]
	}
	return token == ""
}

func mapOCRRect(rect image.Rectangle, capture VerifiedTemplateCapture) (image.Rectangle, error) {
	if rect.Empty() || !rect.In(image.Rect(0, 0, capture.Image.Bounds().Dx(), capture.Image.Bounds().Dy())) || capture.PixelScale <= 0 {
		return image.Rectangle{}, fmt.Errorf("%w: OCR pixel box is outside the verified capture", ErrOCRGeometry)
	}
	scale := capture.PixelScale
	minX, minY := rect.Min.X/scale, rect.Min.Y/scale
	maxX, maxY := (rect.Max.X+scale-1)/scale, (rect.Max.Y+scale-1)/scale
	mapped := image.Rect(capture.DesktopRect.Min.X+minX, capture.DesktopRect.Min.Y+minY, capture.DesktopRect.Min.X+maxX, capture.DesktopRect.Min.Y+maxY)
	if mapped.Empty() || !mapped.In(capture.DesktopRect) {
		return image.Rectangle{}, fmt.Errorf("%w: mapped OCR box exceeds verified desktop region", ErrOCRGeometry)
	}
	return mapped, nil
}
