package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
)

func TestClickWindowCaptureRejectsUnsupportedMetadataBeforeOpening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.json")
	for _, payload := range []string{
		`{"window_id":"editor"}`,
		`{"window_id":"editor","input_mapping":{}}{}`,
		strings.Repeat(" ", 17<<10),
	} {
		if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		opens := 0
		args := []string{"input", "click-window", "--capture", path, "--x", "0", "--y", "0"}
		out, _, code := captureRunIO(t, args, func(*cliConfig) sessionOpener {
			return func(context.Context) (*perfuncted.Session, error) {
				opens++
				return nil, errors.New("unexpected session open")
			}
		})
		if code == 0 || out != "" || opens != 0 {
			t.Fatalf("unsupported metadata reached input session: code=%d out=%q opens=%d", code, out, opens)
		}
	}
}
