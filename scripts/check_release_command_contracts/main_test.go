package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGateRejectsMissingSkippedFailedAndMalformedEvidence(t *testing.T) {
	const pass = "{\"Action\":\"pass\",\"Test\":\"TestRequired\"}\n"
	for _, tc := range []struct {
		name, events string
		wantError    bool
	}{
		{"pass", pass, false},
		{"missing", "{\"Action\":\"pass\",\"Test\":\"TestUnrelated\"}\n", true},
		{"skipped", "{\"Action\":\"skip\",\"Test\":\"TestRequired\"}\n", true},
		{"skipped subtest", pass + "{\"Action\":\"skip\",\"Test\":\"TestRequired/subtest\"}\n", true},
		{"failed", pass + "{\"Action\":\"fail\",\"Test\":\"TestRequired/subtest\"}\n", true},
		{"malformed", pass + "not JSON\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyEvents(strings.NewReader(tc.events), io.Discard, map[string]bool{"TestRequired": false})
			if (err != nil) != tc.wantError {
				t.Fatalf("verification error=%v wantError=%t", err, tc.wantError)
			}
		})
	}
}
func TestRequiredContractsDeduplicatesAndIgnoresLiveLanes(t *testing.T) {
	required, err := requiredContracts("a\tcontract:TestA/TestB\nb\tcontract:TestA\nc\tmatrix:TestLive")
	if err != nil || len(required) != 2 {
		t.Fatalf("required=%v err=%v", required, err)
	}
	if _, err := requiredContracts("a\tmatrix:TestLive"); err == nil {
		t.Fatal("empty contract lane accepted")
	}
}

func TestGateReapsChildWhenEventExceedsFrameLimit(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nexec \"$PF_CONTRACT_TEST_BINARY\" -test.run '^TestOversizedEventChild$'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PF_CONTRACT_TEST_BINARY", os.Args[0])
	err := executeRequired(map[string]bool{"TestRequired": false}, nil)
	if err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("expected the oversized event error, got %v", err)
	}
}

func TestOversizedEventChild(t *testing.T) {
	if os.Getenv("PF_CONTRACT_TEST_BINARY") == "" {
		return
	}
	// Prevent the reproducer from leaving a blocked child if the checker
	// stops reading and then waits for the writer to exit.
	watchdog := time.AfterFunc(time.Second, func() { os.Exit(42) })
	defer watchdog.Stop()
	chunk := strings.Repeat("x", 1<<20)
	for range 6 {
		if _, err := io.WriteString(os.Stdout, chunk); err != nil {
			return
		}
	}
}
