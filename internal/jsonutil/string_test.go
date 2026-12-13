package jsonutil

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestAppendString(t *testing.T) {
	for _, s := range []string{
		"", "{12345678-1234-1234-1234-123456789abc}", "Écran 界",
		"\n\x00\t\r\"\\", "<b>&", "\u2028\u2029", "\ufffd\xff",
	} {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		const prefix = "target = "
		got := AppendString([]byte(prefix), s)
		if !bytes.Equal(got, append([]byte(prefix), want...)) {
			t.Errorf("AppendString(%q) = %q, want %s%s", s, got, prefix, want)
		}
	}
}
