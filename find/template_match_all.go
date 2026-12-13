package find

import (
	"context"
	"encoding/binary"
	"image"
)

// A row-major position in a 16-Mpixel capture fits in 24 bits.
// Even a fully opaque 2-Mpixel template loses at most 2^21 * 255 * 765
// units. That fits in 39 bits and consecutive losses give distinct float64
// confidence values. Lower loss wins, then earlier position.
const templateIndexBits = 24

type templateRank uint64

func rankTemplate(loss uint64, index int) templateRank {
	return templateRank(loss<<templateIndexBits | uint64(index))
}

func (r templateRank) loss() uint64 { return uint64(r) >> templateIndexBits }
func (r templateRank) index() int   { return int(r & (1<<templateIndexBits - 1)) }

// templateRankHeap collects a bounded prefix. Build the worst-first heap once
// the prefix fills, when replacements first need its worst retained score.
type templateRankHeap []templateRank

func (h templateRankHeap) pushTop(ctx context.Context, candidate templateRank, limit int) (templateRankHeap, error) {
	if len(h) == limit {
		if candidate >= h[0] {
			return h, nil
		}
		h[0] = candidate
		h.down(0, false)
		return h, nil
	}
	if len(h) == cap(h) {
		// Grow toward the overlap bound without retaining extra placements.
		next := make(templateRankHeap, len(h), min(limit, max(4096, 2*cap(h))))
		copy(next, h)
		h = next
	}
	h = append(h, candidate)
	if len(h) == limit {
		return h, h.build(ctx, false)
	}
	return h, nil
}

// down works for the worst-first retention heap and the best-first extraction
// heap, selected by bestFirst. It never allocates.
func (h templateRankHeap) down(i int, bestFirst bool) {
	for {
		left := i*2 + 1
		if left >= len(h) {
			return
		}
		child := left
		if right := left + 1; right < len(h) {
			if (bestFirst && h[right] < h[left]) ||
				(!bestFirst && h[left] < h[right]) {
				child = right
			}
		}
		if (bestFirst && h[child] >= h[i]) ||
			(!bestFirst && h[i] >= h[child]) {
			return
		}
		h[i], h[child] = h[child], h[i]
		i = child
	}
}

func (h templateRankHeap) build(ctx context.Context, bestFirst bool) error {
	for i := len(h)/2 - 1; i >= 0; i-- {
		if i%1024 == 0 {
			if err := contextErr(ctx); err != nil {
				return err
			}
		}
		h.down(i, bestFirst)
	}
	return contextErr(ctx)
}

func (h templateRankHeap) popBest() (templateRank, templateRankHeap) {
	best := h[0]
	last := len(h) - 1
	h[0] = h[last]
	h = h[:last]
	if len(h) > 0 {
		h.down(0, true)
	}
	return best, h
}

// templateRetentionLimit is a provably sufficient top-rank prefix for greedy
// suppression. One selected rectangle overlaps at most D pixel placements.
// Each of the first K-1 survivors accounts for itself and at most D-1
// suppressed placements. If a Kth survivor exists, its rank is therefore
// at most (K-1)*D+1.
//
// Integer screenshot-to-desktop scaling can make adjacent pixel placements
// share a logical rectangle. The conservative bound expands each radius by
// the integer scale. It may overretain candidates; it cannot underretain them.
// Memory is O(min(candidate placements, K*D)), not always O(K). The 16-Mpixel
// capture cap bounds even the worst case, but a very large near-uniform
// template can require substantial candidate storage.
func templateRetentionLimit(g templateGeometry, maxResults int) int {
	columns := g.sourceW - g.referenceW + 1
	rows := g.sourceH - g.referenceH + 1
	scale := g.sourceW / g.screenW
	radiusX := 2*(g.referenceW+scale-1) - 1
	radiusY := 2*(g.referenceH+scale-1) - 1
	overlapWidth := min(columns, radiusX)
	overlapHeight := min(rows, radiusY)
	total := int64(columns) * int64(rows)
	bound := int64(maxResults-1)*int64(overlapWidth)*int64(overlapHeight) + 1
	if bound > total {
		return int(total)
	}
	return int(bound)
}

func collectTemplateMatches(ctx context.Context, source *image.NRGBA, samples []templateSample, weightSum uint64, g templateGeometry, minConfidence float64, maxResults int) ([]TemplateMatch, error) {
	prioritizeTemplateContrast(source, samples)
	if minConfidence == 1 {
		return collectExactTemplateMatches(ctx, source, samples, g, maxResults)
	}
	columns := g.sourceW - g.referenceW + 1
	rows := g.sourceH - g.referenceH + 1
	limit := templateRetentionLimit(g, maxResults)
	// Sparse matches can stay on the stack through final suppression.
	var initial [64]templateRank
	heap := templateRankHeap(initial[:0:min(limit, len(initial))])
	maxDiff := float64(weightSum) * 3 * 255
	budget := templatePruneBudget(minConfidence, maxDiff)
	const cancelStride = 128
scan:
	for y := 0; y < rows; y++ {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		for x := 0; x < columns; x++ {
			if x%cancelStride == 0 {
				if err := contextErr(ctx); err != nil {
					return nil, err
				}
			}
			diff, rejected, err := templateCandidateDiff(ctx, source.Pix, y*source.Stride+x*4, samples, budget)
			if err != nil {
				return nil, err
			}
			if rejected {
				continue
			}
			confidence := 1 - float64(diff)/maxDiff
			if confidence < minConfidence {
				continue
			}
			heap, err = heap.pushTop(ctx, rankTemplate(diff, y*columns+x), limit)
			if err != nil {
				return nil, err
			}
			if len(heap) == limit {
				worst := heap[0].loss()
				if worst == 0 {
					break scan
				}
				// Later ties lose, so only a smaller loss can enter the heap.
				budget = worst - 1
			}
		}
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	return extractTemplateMatches(ctx, heap, g, columns, maxResults, maxDiff)
}

// Equal perfect scores rank in scan order, so exact matches can apply greedy
// suppression during the scan. No later candidate can displace a result.
//
//nolint:gocyclo // Anchor skips, cancellation and overlap suppression share the ordered scan.
func collectExactTemplateMatches(ctx context.Context, source *image.NRGBA, samples []templateSample, g templateGeometry, maxResults int) ([]TemplateMatch, error) {
	columns := g.sourceW - g.referenceW + 1
	rows := g.sourceH - g.referenceH + 1
	scale := g.sourceW / g.screenW
	anchor := samples[0]
	want := uint32(anchor.r) | uint32(anchor.g)<<8 | uint32(anchor.b)<<16
	verify := samples[1:]
	secondOffset, secondRGB := anchor.offset, want
	if len(verify) != 0 {
		second := verify[0]
		secondOffset = second.offset
		secondRGB = uint32(second.r) | uint32(second.g)<<8 | uint32(second.b)<<16
		verify = verify[1:]
	}
	matches := []TemplateMatch{}
scan:
	for y := 0; y < rows; y++ {
		base := y * source.Stride
		start := base + anchor.offset
		row := source.Pix[start : start+4*columns]
		nextCheck := 0
	candidate:
		for x := 0; x < columns; x++ {
			if x >= nextCheck {
				if err := contextErr(ctx); err != nil {
					return nil, err
				}
				nextCheck = x + 128
			}
			if binary.LittleEndian.Uint32(row[4*x:])&0xffffff != want {
				end := min(columns, nextCheck)
				delta := nextTemplateAnchor(row[4*(x+1):4*end], want)
				if delta < 0 {
					x = end - 1
					continue
				}
				x += 1 + delta
			}
			offset := base + 4*x
			if binary.LittleEndian.Uint32(source.Pix[offset+secondOffset:])&0xffffff != secondRGB {
				continue
			}
			if len(verify) <= 1024 {
				if !equalTemplatePixelBlock(source.Pix, offset, verify) {
					continue
				}
			} else {
				equal, err := equalTemplatePixels(ctx, source.Pix, offset, verify)
				if err != nil {
					return nil, err
				}
				if !equal {
					continue
				}
			}
			rect := templateScreenRect(x, y, g)
			for _, earlier := range matches {
				if rect.Overlaps(earlier.Rect) {
					// All intervening placements on this row overlap that
					// match too. Resume at its logical right edge.
					x = (earlier.Rect.Max.X-g.searchArea.Min.X)*scale - 1
					continue candidate
				}
			}
			if len(matches) == 0 {
				matches = make([]TemplateMatch, 0, maxResults)
			}
			matches = append(matches, TemplateMatch{Rect: rect, Confidence: 1})
			if len(matches) == maxResults {
				break scan
			}
			x = (rect.Max.X-g.searchArea.Min.X)*scale - 1
		}
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	return matches, nil
}

// nextTemplateAnchor skips nonmatching pixel pairs within one cancellation
// interval. The two aligned RGB values ignore their respective alpha bytes.
func nextTemplateAnchor(row []byte, want uint32) int {
	pair := uint64(want) | uint64(want)<<32
	offset := 0
	for len(row) >= 8 {
		diff := binary.LittleEndian.Uint64(row) ^ pair
		if uint32(diff)&0xffffff == 0 {
			return offset
		}
		if uint32(diff>>32)&0xffffff == 0 {
			return offset + 1
		}
		offset += 2
		row = row[8:]
	}
	if len(row) == 4 && binary.LittleEndian.Uint32(row)&0xffffff == want {
		return offset
	}
	return -1
}

func equalTemplatePixels(ctx context.Context, pixels []byte, start int, samples []templateSample) (bool, error) {
	// Every sample has positive template alpha. At confidence one, any
	// difference in RGB rejects the placement regardless of its weight.
	for len(samples) > 0 {
		count := min(len(samples), 1024)
		if !equalTemplatePixelBlock(pixels, start, samples[:count]) {
			return false, nil
		}
		samples = samples[count:]
		if len(samples) > 0 {
			if err := contextErr(ctx); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func equalTemplatePixelBlock(pixels []byte, start int, samples []templateSample) bool {
	for _, sample := range samples {
		want := uint32(sample.r) | uint32(sample.g)<<8 | uint32(sample.b)<<16
		if binary.LittleEndian.Uint32(pixels[start+sample.offset:])&0xffffff != want {
			return false
		}
	}
	return true
}

// extractTemplateMatches consumes retained placements in exact priority order,
// applying the same greedy overlap policy as repeated best-match scans.
func extractTemplateMatches(ctx context.Context, heap templateRankHeap, g templateGeometry, columns, maxResults int, maxDiff float64) ([]TemplateMatch, error) {
	if err := heap.build(ctx, true); err != nil {
		return nil, err
	}
	matches := make([]TemplateMatch, 0, min(maxResults, len(heap)))
	for len(heap) > 0 && len(matches) < maxResults {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		var candidate templateRank
		candidate, heap = heap.popBest()
		index := candidate.index()
		x, y := index%columns, index/columns
		rect := templateScreenRect(x, y, g)
		overlaps := false
		for _, earlier := range matches {
			if rect.Overlaps(earlier.Rect) {
				overlaps = true
				break
			}
		}
		if !overlaps {
			matches = append(matches, TemplateMatch{Rect: rect, Confidence: 1 - float64(candidate.loss())/maxDiff})
		}
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	return matches, nil
}
