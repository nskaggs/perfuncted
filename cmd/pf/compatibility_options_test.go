package main

import (
	"context"
	"strings"
	"testing"

	"github.com/nskaggs/perfuncted/v2"
)

func TestCompatibilityOptionsStayOutOfNormalHelp(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		hidden []string
	}{
		{[]string{"paste", "--help"}, []string{"--terminal"}},
		{[]string{"wait", "change", "--help"}, []string{"--capture-initial"}},
		{[]string{"find", "text", "--help"}, []string{"--provider"}},
		{[]string{"window", "move", "--help"}, []string{"--verify-poll"}},
		{[]string{"window", "activate", "--help"}, []string{"--verify-poll"}},
		{[]string{"window", "close", "--help"}, []string{"--verify-poll"}},
		{[]string{"cursor", "--help"}, []string{"--compositor"}},
		{[]string{"wait", "--help"}, []string{"visible-change"}},
		{[]string{"a11y", "--help"}, []string{"\n  text "}},
		{[]string{"session", "start", "--help"}, []string{"wl-paste"}},
		{[]string{"run", "--help"}, []string{"--terminal", "--capture-initial", "--provider"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			stdout, stderr, code := captureRunIO(t, tc.args, func(*cliConfig) sessionOpener {
				return func(context.Context) (*perfuncted.Session, error) {
					t.Fatal("help must not open the desktop")
					return nil, nil
				}
			})
			if code != 0 || stdout == "" || stderr != "" {
				t.Fatalf("help failed: code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			for _, flag := range tc.hidden {
				if strings.Contains(stdout, flag) {
					t.Fatalf("compatibility flag %s appeared in normal help", flag)
				}
			}
		})
	}
}
