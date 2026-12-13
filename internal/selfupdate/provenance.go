package selfupdate

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The trusted verifier is embedded in official release binaries and only
// extracted on an actual update, avoiding Sigstore initialization on the CLI
// hot path. It is never downloaded from the release being verified.
func verifyProvenance(ctx context.Context, path, tag, asset string, digest []byte) error {
	if embeddedVerifier == "" {
		return errors.New("this build does not contain the standalone release verifier")
	}
	reader, err := gzip.NewReader(strings.NewReader(embeddedVerifier))
	if err != nil {
		return err
	}
	defer reader.Close()
	helper, err := os.CreateTemp(filepath.Dir(path), ".pf-verifier-*")
	if err != nil {
		return err
	}
	defer os.Remove(helper.Name())
	defer helper.Close()
	if _, err = io.Copy(helper, reader); err != nil {
		return err
	}
	if chmodErr := helper.Chmod(0700); chmodErr != nil {
		return chmodErr
	}
	if closeErr := helper.Close(); closeErr != nil {
		return closeErr
	}
	command := exec.CommandContext(ctx, helper.Name(), path, tag, asset, hex.EncodeToString(digest))
	command.WaitDelay = 2 * time.Second
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("embedded verifier: %w: %s", err, output)
	}
	return nil
}
