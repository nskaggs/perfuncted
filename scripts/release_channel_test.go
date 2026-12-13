package scripts_test

import (
	"os/exec"
	"strings"
	"testing"
)

func TestReleaseChannel(t *testing.T) {
	for _, tc := range []struct{ candidate, published, want string }{
		{"v2.3.0", "", "true"},
		{"v2.3.0", "v2.2.9\nv2.3.0-rc1", "true"},
		{"v2.3.0", "v2.10.0\nv1.0.0", "false"},
		{"v2.3.0", "v2.3.0", "false"},
		{"v10.0.0", "v9.999.9", "true"},
		{"v2.03.0", "", ""},
	} {
		cmd := exec.CommandContext(t.Context(), "bash", "release_channel.sh", tc.candidate)
		cmd.Stdin = strings.NewReader(tc.published)
		out, err := cmd.CombinedOutput()
		if tc.want == "" {
			if err == nil {
				t.Fatal("invalid tag accepted")
			}
			continue
		}
		if err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Fatalf("%s: %q %v", tc.candidate, out, err)
		}
	}
}
