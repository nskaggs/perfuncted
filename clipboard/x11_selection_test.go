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

func TestEncodeX11SelectionString(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
		valid bool
	}{
		{"latin-1", "Café\tniño\n", "Caf\xe9\tni\xf1o\n", true},
		{"ascii", "plain text", "plain text", true},
		{"empty", "", "", true},
		{"outside latin-1", "Café 🌍", "", false},
		{"ascii control", "a\rb", "", false},
		{"latin-1 control", "a\u0085b", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeX11SelectionString([]byte(tc.input))
			if (got != nil) != tc.valid || string(got) != tc.want {
				t.Fatalf("encoded bytes = %x, offered = %t, want %x, offered = %t", got, got != nil, tc.want, tc.valid)
			}
		})
	}
}
