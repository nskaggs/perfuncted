package clipboard

import (
	"errors"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2/internal/executil"
)

func TestDecodeX11SelectionStringBoundsUTF8(t *testing.T) {
	latin1 := strings.Repeat("\xe9", maxExternalClipboardBytes/2)
	got, err := decodeX11SelectionString(latin1)
	if err != nil || len(got) != maxExternalClipboardBytes || strings.Count(got, "é") != len(latin1) {
		t.Fatalf("decoded size = %d, error = %v, want exactly %d bytes of UTF-8 é", len(got), err, maxExternalClipboardBytes)
	}

	got, err = decodeX11SelectionString(latin1 + "a")
	if got != "" || !errors.Is(err, executil.ErrOutputLimit) {
		t.Fatalf("over-limit result length = %d, error = %v, want an output limit error and no text", len(got), err)
	}
}
