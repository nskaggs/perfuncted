package swayipc

import (
	"os"
	"strings"
	"testing"
)

func TestProcessStartTime(t *testing.T) {
	const fieldsBeforeStart = " 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21"
	for _, tt := range []struct {
		name, stat, want string
	}{
		{"command with parentheses and newline", "42 (example )\n worker) S" + fieldsBeforeStart + " 12345678 23", "12345678"},
		{"zombie", "42 (example) Z" + fieldsBeforeStart + " 12345678", ""},
		{"truncated", "42 (example) S" + fieldsBeforeStart, ""},
		{"invalid start", "42 (example) S" + fieldsBeforeStart + " invalid", ""},
		{"zero start", "42 (example) S" + fieldsBeforeStart + " 0", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := processStartTime([]byte(tt.stat)); got != tt.want {
				t.Fatalf("start time = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSessionID(t *testing.T) {
	if bootID() == "" {
		t.Skip("kernel boot ID unavailable")
	}
	id := SessionID(uint32(os.Getpid()))
	if id == "" || !strings.HasPrefix(id, bootID()+"/") || id != SessionID(uint32(os.Getpid())) {
		t.Fatalf("expected stable identity for this process, got %q", id)
	}
}
