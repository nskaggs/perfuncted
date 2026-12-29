package main

import (
	"context"
	"fmt"
	"image"
	"io"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/find"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/spf13/cobra"
)

type textRecognizerFactory func(ctx context.Context, executable, language string) (find.OCRRecognizer, error)

func findTextCmd(openPF sessionOpener, newRecognizer textRecognizerFactory, script *scriptRunner) *cobra.Command {
	var rectFlag, imagePath, providerName, language, matchMode, timeoutFlag, until string
	var outputJSON, extract bool
	var maxResults int
	cmd := &cobra.Command{
		Use:   "text [<text> | --extract]",
		Short: "Find or extract rendered text with a local OCR provider",
		Long: `Capture one authorized screen region and recognize its visible text with an
explicitly selected local provider. Tesseract is optional and is never enabled
implicitly. The provider runs locally without a shell, network fallback, or
temporary screenshot files. Confidence is provider-specific, not a probability.
A one-shot search succeeds even with no match. Use --json for
machine-readable matches with desktop and capture-pixel rectangles. Tesseract
verifies the selected language pack before screen capture.
Use --image FILE to read a PNG without desktop access, or --image - to read
one complete PNG from stdin. Both report image-pixel coordinates.
Add --rect to recognize a region of the PNG in its original coordinates.

With --until present or absent, repeat screen recognition within one timeout.
The first successful OCR sample satisfying the condition supplies the result.
Absent means OCR found no matching words in that sample. Recognition can
miss visible text. Capture and provider errors stop the wait.

Use --extract without a query to print recognized lines in screen order.
Words are joined with single spaces. No text produces empty output.
Plain extraction fails before writing if the line limit is exceeded.
Use --json for line rectangles, confidence and truncation status.

Matches are contiguous OCR words on one line and are ordered top-to-bottom,
then left-to-right. Exact matching is case-sensitive and requires one ASCII
space between words. normalize-case lowercases Unicode text while preserving
space separators; normalize-whitespace collapses Unicode whitespace without
changing case; normalize applies both. JSON reports screen coordinates and
image-pixel coordinates, the source rectangle and whether --max-results
truncated the result. Tesseract confidence is on its 0–100 provider scale.`,
		Example: "pf find text 'Continue' --rect 0,0,1280,720 --provider tesseract --until present\npf find text 'Invoice paid' --rect 0,0,1280,720 --provider tesseract --match normalize --json\npf find text --extract --image invoice.png --provider tesseract",
		Args: func(cmd *cobra.Command, args []string) error {
			if extract {
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if script != nil {
				if err := validateScriptFindSource(cmd, imagePath); err != nil {
					return err
				}
			}
			if err := validateTextSearchFlags(cmd, providerName, until, maxResults); err != nil {
				return err
			}
			rect, err := findCaptureRect(cmd, rectFlag, imagePath)
			if err != nil {
				return err
			}
			timeout, err := parseDuration(timeoutFlag, 5*time.Second)
			if err != nil {
				return err
			}
			options := find.TextOptions{MatchMode: find.TextMatchMode(matchMode), MaxResults: maxResults}
			var query string
			if extract {
				options.MatchMode = find.TextMatchLines
			} else {
				query = args[0]
			}
			if validationErr := options.ValidateQuery(query); validationErr != nil {
				return validationErr
			}
			if script != nil && script.checkOnly {
				return nil
			}
			// Resolve the optional executable before opening the desktop session so a
			// missing provider cannot trigger capture or permission side effects.
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			recognizer, err := newRecognizer(ctx, "", language)
			if err != nil {
				return err
			}
			options.Recognizer = recognizer
			if validationErr := find.ValidateTextOptions(query, options); validationErr != nil {
				return validationErr
			}
			result, err := recognizeText(cmd.Context(), ctx, openPF, script, rect, cmd.InOrStdin(), imagePath, query, options, until, timeout)
			if err != nil {
				return err
			}
			return writeTextResult(cmd, result, extract, outputJSON, script == nil)
		},
	}
	cmd.Flags().StringVar(&providerName, "provider", "", "explicit local OCR provider (tesseract)")
	cmd.Flags().StringVar(&language, "language", "eng", "Tesseract language code or combination")
	cmd.Flags().StringVar(&matchMode, "match", string(find.TextMatchExact), "exact|normalize-case|normalize-whitespace|normalize")
	cmd.Flags().StringVar(&until, "until", "", "wait for recognized text to be present or absent on screen")
	addJSONFlag(cmd, &outputJSON)
	decimalIntVar(cmd.Flags(), &maxResults, "max-results", 256, "maximum matches to return (1..1024)")
	cmd.Flags().StringVar(&timeoutFlag, "timeout", "5s", "capture, stdin and OCR timeout")
	_ = cmd.MarkFlagRequired("provider")
	cmd.Flags().BoolVar(&extract, "extract", false, "read all recognized lines without a search query")
	addFindSourceFlags(cmd, &rectFlag, &imagePath)
	cmd.MarkFlagsMutuallyExclusive("until", "extract")
	cmd.MarkFlagsMutuallyExclusive("extract", "match")
	return cmd
}

func validateTextSearchFlags(cmd *cobra.Command, provider, until string, maxResults int) error {
	if cmd.Flags().Changed("until") && until != "present" && until != "absent" {
		return fmt.Errorf("--until must be present or absent")
	}
	if provider != "tesseract" {
		return fmt.Errorf("unsupported OCR provider %q (supported: tesseract)", provider)
	}
	if maxResults < 1 || maxResults > 1024 {
		return fmt.Errorf("--max-results must be in [1,1024]")
	}
	return nil
}

func recognizeText(parent, ctx context.Context, openPF sessionOpener, script *scriptRunner, rect image.Rectangle, in io.Reader, imagePath, query string, options find.TextOptions, until string, timeout time.Duration) (find.TextResult, error) {
	if imagePath != "" {
		img, decodeErr := decodeFindRegion(ctx, in, imagePath, "OCR PNG", rect)
		if decodeErr != nil {
			return find.TextResult{}, decodeErr
		}
		result, err := find.RecognizeTextInImage(ctx, img, query, options)
		if err != nil {
			return find.TextResult{}, err
		}
		result.SourceRect = img.Bounds()
		origin := result.SourceRect.Min
		for i := range result.Matches {
			match := &result.Matches[i]
			match.Rect = match.Rect.Add(origin)
			match.PixelRect = match.PixelRect.Add(origin)
		}
		return result, nil
	}
	var result find.TextResult
	if script == nil {
		ctx = contextutil.WithScreenVerifiedGrabStartup(ctx, rect)
	} else if script.openPF != nil {
		// Charge the language probe to the search, but exclude script session startup.
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return result, context.DeadlineExceeded
		}
		if _, err := script.session(parent); err != nil {
			return result, err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, remaining)
		defer cancel()
	}
	pf, err := openPF(ctx)
	if err != nil {
		return result, err
	}
	if script == nil {
		defer pf.Close() //nolint:contextcheck // Cleanup must run even when the caller has canceled.
	}
	screen := pf.Screen().WithTimeout(timeout)
	search := func(ctx context.Context) (bool, error) {
		var searchErr error
		result, searchErr = screen.WithContext(ctx).FindText(rect, query, options) //nolint:contextcheck // The scoped handle binds the wait context.
		return (len(result.Matches) > 0) == (until != "absent"), searchErr
	}
	if until == "" {
		_, err = search(ctx)
	} else {
		err = pf.WithContext(ctx).WithTimeout(timeout).Wait(perfuncted.Predicate("text "+until, search), perfuncted.WaitEvery(250*time.Millisecond), perfuncted.WaitFailFast()) //nolint:contextcheck // WithContext binds the command deadline to the wait.
	}
	return result, err
}

func writeTextResult(cmd *cobra.Command, result find.TextResult, extract, outputJSON, standalone bool) error {
	out := cmd.OutOrStdout()
	if standalone {
		var closeOutput func()
		var err error
		out, closeOutput, err = cancellableOutput(cmd.Context(), out)
		if err != nil {
			return err
		}
		defer closeOutput()
	}
	if extract && !outputJSON {
		if result.Truncated {
			return fmt.Errorf("OCR line limit exceeded, raise --max-results or select a smaller region")
		}
		for _, line := range result.Matches {
			if err := writeCLIOutput(out, "%s\n", line.Text); err != nil {
				return err
			}
		}
		return nil
	}
	return writeTextMatches(out, string(cliOutputMode(outputJSON)), result)
}

func writeTextMatches(w io.Writer, output string, result find.TextResult) error {
	if output == "json" {
		return newCLIJSONEncoder(w).Encode(result)
	}
	if len(result.Matches) == 0 {
		return writeCLIOutput(w, "no match\n")
	}
	prefix := ""
	if result.CoordinateSpace == "image-pixels" {
		prefix = "image-pixels "
	}
	for _, match := range result.Matches {
		if match.Confidence == nil {
			if err := writeCLIOutput(w, "%smatch text=%q x=%d y=%d width=%d height=%d\n", prefix, match.Text, match.Rect.Min.X, match.Rect.Min.Y, match.Rect.Dx(), match.Rect.Dy()); err != nil {
				return err
			}
		} else if err := writeCLIOutput(w, "%smatch text=%q x=%d y=%d width=%d height=%d confidence=%.3f\n", prefix, match.Text, match.Rect.Min.X, match.Rect.Min.Y, match.Rect.Dx(), match.Rect.Dy(), *match.Confidence); err != nil {
			return err
		}
	}
	if result.Truncated {
		return writeCLIOutput(w, "warning: result limit reached; use --max-results to raise it\n")
	}
	return nil
}

func defaultTextRecognizer(ctx context.Context, executable, language string) (find.OCRRecognizer, error) {
	return find.NewTesseractProviderContext(ctx, executable, language)
}
