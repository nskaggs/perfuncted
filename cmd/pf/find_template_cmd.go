package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"os"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

const (
	maxFindPNGBytes    = 32 << 20
	maxFindPNGSide     = 8192
	maxTemplatePNGArea = 2 * 1024 * 1024
	maxSourcePNGArea   = 16 * 1024 * 1024
)

//nolint:gocyclo // Cobra validation and both output modes share a single command lifecycle.
func findTemplateCmd(openPF sessionOpener, script *scriptRunner) *cobra.Command {
	var rectFlag, imagePath string
	var confidence float64
	var timeoutFlag, until string
	var all bool
	var maxResults int
	cmd := &cobra.Command{
		Use:   "image <file> [file...]",
		Short: "Find a PNG template or wait for any of several images",
		Long: `Search a screen region for a PNG template and print its desktop position and
similarity score. The score is one minus the reference-alpha-weighted mean absolute
RGB channel difference, normalized to [0,1]; it is a similarity measure, not a
probability. Transparent template pixels are ignored and partial alpha weights a
pixel. Matching does not compensate for scale or rotation. For exact pixel matching,
the Go API provides find.LocateExact. The PNG must be no larger than 32 MiB and 2
million pixels, with neither dimension above 8192 pixels. The active capture backend
must verify that it captured the complete requested region.
Use --image to search a PNG up to 16 million pixels under
the same byte and side limits. Use --image - to read one complete PNG from stdin.
Add --rect to search only part of the PNG.
Results use pixels from the top left of the PNG and include
coordinates=image-pixels. Waiting requires a live region.
With multiple files, search one capture in argument order. The first file with
a match wins. The output adds template=N (1 for the first file). Use --until
present for any match or --until absent for none. The pixel limit applies to
all templates combined. Use --all with a single file only.
With --until present or absent, check immediately and repeat until a verified
capture satisfies the condition. Absence prints nothing and does not require a
prior sighting. Use a region that can fit the template at its captured scale.
With --all, print up to --max-results non-overlapping matches (default 64)
in descending score order, ties top-to-bottom then left-to-right. Overlapping
candidates are greedily suppressed by earlier matches. Each match uses the
same output line format as best-match mode. No matches prints no lines.
The limit bounds output and candidate retention, but the exact greedy ordering
may require more than --max-results candidates in memory. In the worst allowed
16-Mpixel capture, this can require up to 128 MiB of additional retained heap
storage plus allocation overhead. The full search is scanned once.`,
		Example: "pf find image button.png --rect 0,0,1280,720 --confidence 0.9\npf find image loading.png --rect 0,0,800,600 --until absent\npf find image button.png --rect 0,0,1280,720 --confidence 0.9 --all --max-results 10",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if script != nil {
				if err := validateScriptFindSource(cmd, imagePath); err != nil {
					return err
				}
			}
			if all && len(args) > 1 {
				return fmt.Errorf("--all requires a single template")
			}
			if cmd.Flags().Changed("until") && until != "present" && until != "absent" {
				return fmt.Errorf("--until must be present or absent")
			}
			if all && until == "absent" {
				return fmt.Errorf("--all cannot be used with --until absent")
			}
			if all && (maxResults < 1 || maxResults > 64) {
				return fmt.Errorf("--max-results must be in [1,64]")
			}
			if !all && cmd.Flags().Changed("max-results") {
				return fmt.Errorf("--max-results requires --all")
			}
			if math.IsNaN(confidence) || math.IsInf(confidence, 0) || confidence < 0 || confidence > 1 {
				return fmt.Errorf("--confidence must be finite and in [0,1], got %g", confidence)
			}
			rect, err := findCaptureRect(cmd, rectFlag, imagePath)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(timeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			if script != nil && script.checkOnly {
				for _, path := range args {
					if path == "" {
						return fmt.Errorf("empty template path")
					}
				}
				return nil
			}
			templates := make([]image.Image, len(args))
			pixels := 0
			for i, path := range args {
				templates[i], err = decodeTemplatePNG(path)
				if err != nil {
					return err
				}
				size := templates[i].Bounds().Size()
				pixels += size.X * size.Y
				if pixels > maxTemplatePNGArea {
					return fmt.Errorf("combined templates exceed %d pixels", maxTemplatePNGArea)
				}
			}

			if script != nil && imagePath == "" {
				if timeout == 0 {
					return context.DeadlineExceeded
				}
				if _, err = script.session(cmd.Context()); err != nil {
					return err
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			if !all {
				maxResults = 1
			}
			var matches []find.TemplateMatch
			var winner int
			if imagePath != "" {
				src, decodeErr := decodeFindRegion(ctx, cmd.InOrStdin(), imagePath, "source PNG", rect)
				if decodeErr != nil {
					return decodeErr
				}
				if len(templates) == 1 && !all {
					var match find.TemplateMatch
					match, err = find.MatchTemplateInImage(ctx, src, src.Bounds(), templates[0], confidence)
					matches = []find.TemplateMatch{match}
				} else {
					matches, winner, err = matchImageTemplates(ctx, src, src.Bounds(), templates, confidence, maxResults)
				}
			} else {
				if script == nil {
					ctx = contextutil.WithScreenVerifiedGrabStartup(ctx, rect)
				}
				pf, openErr := openPF(ctx)
				if openErr != nil {
					return openErr
				}
				if script == nil {
					defer pf.Close()
				}
				screen := pf.Screen().WithContext(ctx).WithTimeout(timeout)
				search := func(ctx context.Context) (bool, error) {
					var captureErr error
					if len(templates) == 1 {
						matches, captureErr = screen.WithContext(ctx).FindTemplates(rect, templates[0], confidence, maxResults) //nolint:contextcheck // The scoped handle binds the wait context.
					} else {
						frame, grabErr := screen.WithContext(ctx).GrabVerified(rect) //nolint:contextcheck // WithContext binds the poll context.
						if grabErr != nil {
							return false, grabErr
						}
						matches, winner, captureErr = matchImageTemplates(ctx, frame.Image, rect, templates, confidence, maxResults)
					}
					return (len(matches) > 0) == (until != "absent"), captureErr
				}
				switch {
				case until != "":
					err = pf.WithContext(ctx).WithTimeout(timeout).Wait(perfuncted.Predicate("image "+until, search), perfuncted.WaitFailFast())
				case len(templates) == 1 && !all:
					var match find.TemplateMatch
					match, err = screen.FindTemplate(rect, templates[0], confidence)
					matches = []find.TemplateMatch{match}
				default:
					_, err = search(ctx)
				}
			}
			if err != nil {
				return err
			}
			if len(matches) == 0 {
				if until == "" && !all {
					return find.ErrNotFound
				}
				return nil
			}
			out := cmd.OutOrStdout()
			if script == nil {
				var closeOutput func()
				out, closeOutput, err = cancellableOutput(cmd.Context(), out)
				if err != nil {
					return err
				}
				defer closeOutput()
			}
			suffix := ""
			if winner != 0 {
				suffix = fmt.Sprintf(" template=%d", winner)
			}
			if imagePath != "" {
				suffix += " coordinates=image-pixels"
			}
			for _, match := range matches {
				if outputErr := writeCLIOutput(out, "match x=%d y=%d width=%d height=%d confidence=%.6f%s\n", match.Rect.Min.X, match.Rect.Min.Y, match.Rect.Dx(), match.Rect.Dy(), match.Confidence, suffix); outputErr != nil {
					return outputErr
				}
			}
			return nil
		},
	}
	cmd.Flags().Float64Var(&confidence, "confidence", 0.95, "minimum similarity score (0..1)")
	cmd.Flags().StringVar(&until, "until", "", "wait for the template to be present or absent")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "5s", "capture, stdin and matching timeout")
	if script == nil {
		cmd.Flags().BoolVar(&all, "all", false, "return non-overlapping matches in score order")
		decimalIntVar(cmd.Flags(), &maxResults, "max-results", 64, "maximum matches with --all (1..64)")
	}
	addFindSourceFlags(cmd, &rectFlag, &imagePath)
	return cmd
}

func matchImageTemplates(ctx context.Context, src image.Image, rect image.Rectangle, templates []image.Image, confidence float64, limit int) ([]find.TemplateMatch, int, error) {
	for i, template := range templates {
		matches, err := find.MatchTemplatesInImage(ctx, src, rect, template, confidence, limit)
		if len(templates) == 1 || err != nil {
			return matches, 0, err
		}
		if len(matches) > 0 {
			return matches, i + 1, nil
		}
	}
	return nil, 0, nil
}

func decodeFindPNG(path, label string, maxArea uint64) (image.Image, error) {
	data, err := readCLIRegularFile(path, label, maxFindPNGBytes)
	if err != nil {
		return nil, err
	}
	return decodeFindPNGFrame(bytes.NewReader(data), label, maxArea)
}

// decodeFindRegion keeps the cropped bounds in the original PNG's coordinates.
func decodeFindRegion(ctx context.Context, in io.Reader, path, label string, rect image.Rectangle) (image.Image, error) {
	img, err := decodeFindSourcePNG(ctx, in, path, label)
	if err != nil || rect.Empty() {
		return img, err
	}
	if !rect.In(img.Bounds()) {
		return nil, fmt.Errorf("--rect %v is outside PNG bounds %v", rect, img.Bounds())
	}
	sub, ok := img.(interface {
		SubImage(image.Rectangle) image.Image
	})
	if !ok {
		return nil, fmt.Errorf("unsupported decoded PNG type %T", img)
	}
	return sub.SubImage(rect), nil
}

func decodeFindSourcePNG(ctx context.Context, in io.Reader, path, label string) (image.Image, error) {
	if path != "-" {
		return decodeFindPNG(path, label, maxSourcePNGArea)
	}
	// A regular file is finite, and cancellableInput can interrupt a pipe.
	// Avoid blocking indefinitely on a terminal or another device.
	if file, ok := in.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return nil, fmt.Errorf("inspect stdin: %w", err)
		}
		if !info.Mode().IsRegular() && info.Mode()&os.ModeNamedPipe == 0 {
			return nil, fmt.Errorf("redirect stdin from a PNG file or pipe")
		}
	}
	reader, release, err := cancellableInput(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("open stdin: %w", err)
	}
	defer release()
	label += " from stdin"
	limited := &io.LimitedReader{R: contextutil.Reader(ctx, reader), N: maxFindPNGBytes + 1}
	img, err := decodeFindPNGFrame(limited, label, maxSourcePNGArea)
	if cancelErr := contextutil.ErrorWithCause(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	if limited.N == 0 {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", label, maxFindPNGBytes)
	}
	return img, err
}

func decodeFindPNGFrame(in io.Reader, label string, maxArea uint64) (image.Image, error) {
	// Replay only the prefix consumed by the dimension check. Decode finishes
	// at IEND even when the producer keeps the pipe open.
	var prefix bytes.Buffer
	config, err := png.DecodeConfig(io.TeeReader(in, &prefix))
	if err != nil {
		return nil, fmt.Errorf("decode %s header: %w", label, err)
	}
	if config.Width <= 0 || config.Height <= 0 ||
		config.Width > maxFindPNGSide || config.Height > maxFindPNGSide ||
		uint64(config.Width)*uint64(config.Height) > maxArea {
		return nil, fmt.Errorf("%s dimensions %dx%d exceed supported limits", label, config.Width, config.Height)
	}
	img, err := png.Decode(io.MultiReader(&prefix, in))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", label, err)
	}
	if img.Bounds().Dx() != config.Width || img.Bounds().Dy() != config.Height {
		return nil, fmt.Errorf("%s dimensions changed while decoding", label)
	}
	return img, nil
}

func decodeTemplatePNG(path string) (image.Image, error) {
	template, err := decodeFindPNG(path, "template PNG", maxTemplatePNGArea)
	if err != nil {
		return nil, err
	}
	// The matcher weights pixels by eight-bit alpha, even for 16-bit PNGs.
	// Reject an empty mask before asking the desktop for capture access.
	pixels, ok := template.(image.RGBA64Image)
	if !ok {
		return nil, fmt.Errorf("unsupported decoded PNG type %T", template)
	}
	bounds := template.Bounds()
	for y := range bounds.Dy() {
		for x := range bounds.Dx() {
			if pixels.RGBA64At(x, y).A>>8 != 0 {
				return template, nil
			}
		}
	}
	return nil, fmt.Errorf("template PNG has no visible pixels at 8-bit alpha")
}
