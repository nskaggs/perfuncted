//go:build ignore

// Command workflow_cleanup releases a completed benchmark workflow reservation.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/sessionregistry"
)

func main() {
	if len(os.Args) != 2 || !strings.HasPrefix(os.Args[1], "pf-bench-") || !sessionregistry.ValidName(os.Args[1]) {
		fmt.Fprintln(os.Stderr, "provide one benchmark workflow ID")
		os.Exit(2)
	}
	if err := recoverWorkflow(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func recoverWorkflow(id string) error {
	root, err := sessionregistry.WorkflowRegistry()
	if err != nil {
		return err
	}
	defer root.Close()
	if err := sessionregistry.Recover(root, id); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
