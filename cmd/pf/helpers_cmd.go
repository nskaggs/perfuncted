package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/capture"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/pflag"
)

// readCLIRegularFile checks the opened file, then bounds the read even if
// the file grows. Nonblocking open prevents a named pipe from stalling
// validation before the file type can be checked.
func readCLIRegularFile(path, label string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", label)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", label, limit)
	}
	return readCLILimited(file, label, limit)
}

func readCLILimited(in io.Reader, label string, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", label, limit)
	}
	return data, nil
}

func parseDuration(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("duration must be non-negative, got %q", s)
	}
	return v, nil
}

type outputMode string

const (
	outputModePlain outputMode = "plain"
	outputModeJSON  outputMode = "json"
)

func parseHash(s string) (uint32, error) {
	base := 10
	digits := s
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		base, digits = 16, s[2:]
	}
	v, err := strconv.ParseUint(digits, base, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid hash %q (want decimal or 0x-prefixed hexadecimal): %w", s, err)
	}
	return uint32(v), nil
}

func parseMatchPairs(args []string) ([]image.Rectangle, []uint32, error) {
	if len(args) == 0 {
		return nil, nil, fmt.Errorf("wait match requires at least one rectangle=hash pair")
	}
	rects := make([]image.Rectangle, 0, len(args))
	hashes := make([]uint32, 0, len(args))
	for _, arg := range args {
		rectText, hashText, ok := strings.Cut(arg, "=")
		if !ok {
			return nil, nil, fmt.Errorf("invalid wait match pair %q: want x0,y0,x1,y1=HASH", arg)
		}
		rect, err := parseRect(rectText)
		if err != nil {
			return nil, nil, err
		}
		hash, err := parseHash(hashText)
		if err != nil {
			return nil, nil, err
		}
		rects = append(rects, rect)
		hashes = append(hashes, hash)
	}
	return rects, hashes, nil
}

func parsePoints(s string) ([]image.Point, error) {
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ";")
	out := make([]image.Point, 0, len(parts))
	for _, p := range parts {
		pt, err := parsePoint(strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		out = append(out, pt)
	}
	return out, nil
}

func parseRect(s string) (image.Rectangle, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return image.Rectangle{}, fmt.Errorf("--rect must be x0,y0,x1,y1; got %q", s)
	}
	vals := make([]int, 4)
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return image.Rectangle{}, fmt.Errorf("--rect: invalid number %q", p)
		}
		vals[i] = v
	}
	// An empty Rectangle is the screenshot backend's full-screen sentinel.
	// Reject explicit zero-area and reversed --rect bounds rather than
	// silently granting a larger capture than the user requested.
	if vals[2] <= vals[0] || vals[3] <= vals[1] {
		return image.Rectangle{}, fmt.Errorf("--rect requires x1 > x0 and y1 > y0; got %q", s)
	}
	if _, ok := capture.AxisSpan(vals[0], vals[2]); !ok {
		return image.Rectangle{}, fmt.Errorf("--rect width exceeds supported range: %q", s)
	}
	if _, ok := capture.AxisSpan(vals[1], vals[3]); !ok {
		return image.Rectangle{}, fmt.Errorf("--rect height exceeds supported range: %q", s)
	}
	return image.Rect(vals[0], vals[1], vals[2], vals[3]), nil
}

func parsePoint(s string) (image.Point, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 2 {
		return image.Point{}, fmt.Errorf("--points must be semicolon-separated x,y pairs; got %q", s)
	}
	x, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return image.Point{}, fmt.Errorf("--points: invalid x %q", parts[0])
	}
	y, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return image.Point{}, fmt.Errorf("--points: invalid y %q", parts[1])
	}
	return image.Pt(x, y), nil
}

func screenPredicate(name string) (func(context.Context, image.Image) bool, error) {
	alphaOnly := false
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "non-zero":
	case "non-transparent":
		alphaOnly = true
	default:
		return nil, fmt.Errorf("invalid predicate %q: want non-transparent or non-zero", name)
	}
	return func(ctx context.Context, img image.Image) bool {
		ctx = contextutil.Default(ctx)
		bounds := img.Bounds()
		matches := screenPixelMatcher(img, alphaOnly)
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				// Bound cancellation latency even on a very wide row.
				if (x-bounds.Min.X)&63 == 0 && ctx.Err() != nil {
					return false
				}
				if matches(x, y) {
					return ctx.Err() == nil
				}
			}
		}
		return false
	}, nil
}

func screenPixelMatcher(img image.Image, alphaOnly bool) func(int, int) bool {
	switch frame := img.(type) {
	case *image.RGBA:
		return func(x, y int) bool {
			pixel := frame.RGBAAt(x, y)
			return pixel.A != 0 || (!alphaOnly && pixel.R|pixel.G|pixel.B != 0)
		}
	case *image.NRGBA:
		return func(x, y int) bool {
			// NRGBA's RGB channels contribute only when alpha is nonzero.
			return frame.NRGBAAt(x, y).A != 0
		}
	default:
		return func(x, y int) bool {
			r, g, b, a := img.At(x, y).RGBA()
			return a != 0 || (!alphaOnly && r|g|b != 0)
		}
	}
}

// parseColor parses a hex colour string like "ff0000" or "FF0000" into color.RGBA.
func parseColor(s string) (color.RGBA, error) {
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 {
		return color.RGBA{}, fmt.Errorf("colour must be 6-digit hex RRGGBB; got %q", s)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return color.RGBA{}, fmt.Errorf("colour: invalid hex %q: %w", s, err)
	}
	return color.RGBA{R: b[0], G: b[1], B: b[2], A: 0xff}, nil
}

func cliOutputMode(jsonOutput bool) outputMode {
	if jsonOutput {
		return outputModeJSON
	}
	return outputModePlain
}

// decimalGeometryValue parses user-facing geometry as decimal, including
// leading zeros. The built-in pflag int parser otherwise interprets padding
// as octal, while script coordinates use strconv.Atoi.
type decimalGeometryValue int

func (v *decimalGeometryValue) String() string { return strconv.Itoa(int(*v)) }
func (*decimalGeometryValue) Type() string     { return "int" }
func (v *decimalGeometryValue) Set(raw string) error {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("must be a decimal integer: %w", err)
	}
	*v = decimalGeometryValue(n)
	return nil
}

func decimalIntVar(flags *pflag.FlagSet, target *int, name string, value int, usage string) {
	*target = value
	flags.Var((*decimalGeometryValue)(target), name, usage)
}

// Parse --pid like pid= in window matches. Reading padding as octal can
// select a different process.
type decimalPIDValue int32

func (v *decimalPIDValue) String() string { return strconv.FormatInt(int64(*v), 10) }
func (*decimalPIDValue) Type() string     { return "int32" }
func (v *decimalPIDValue) Set(raw string) error {
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return fmt.Errorf("must be a decimal process ID: %w", err)
	}
	*v = decimalPIDValue(n)
	return nil
}

func validateCLIButton(button int) error {
	if button < 1 || button > 3 {
		return fmt.Errorf("unsupported mouse button %d (only 1=left,2=middle,3=right supported)", button)
	}
	return nil
}
