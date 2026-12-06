//go:build ignore

// Command named_recovery_fixture creates and cleans up stale benchmark reservations.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nskaggs/perfuncted/v2/internal/sessionregistry"
)

func main() {
	if len(os.Args) != 3 || !strings.HasPrefix(os.Args[2], "pf-bench-") || !sessionregistry.ValidName(os.Args[2]) {
		fmt.Fprintln(os.Stderr, "provide create or clean and a benchmark reservation name")
		os.Exit(2)
	}
	if err := reservation(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func reservation(operation, name string) error {
	switch operation {
	case "create":
		root, err := sessionregistry.Registry()
		if err != nil {
			return err
		}
		defer root.Close()
		owner, err := sessionregistry.ReserveIn(root, name)
		if err != nil {
			return err
		}
		if err := owner.Publish(); err != nil {
			owner.Close()
			return err
		}
		// Process exit closes the socket and releases the lock. Leave the
		// published record and socket inode for the real recover command.
		fmt.Println(filepath.Join(root.Name(), name))
		return nil
	case "clean":
		root, err := sessionregistry.Registry()
		if err != nil {
			return err
		}
		defer root.Close()
		if err := sessionregistry.Recover(root, name); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown fixture operation %q", operation)
	}
}
