package selfupdate

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The trusted verifier is embedded in official release binaries and only
// extracted on an actual update, avoiding Sigstore initialization on the CLI
// hot path. It is never downloaded from the release being verified.
func verifyProvenance(ctx context.Context, path, tag, source, asset string, digest []byte) error {
	return verifyWith(ctx, embeddedVerifier, "", path, tag, source, asset, digest)
}

// emulator is only supplied by release acceptance tests for the other CPU.
func verifyWith(ctx context.Context, verifier, emulator, path, tag, source, asset string, digest []byte) error {
	if verifier == "" {
		return errors.New("this build does not contain the standalone release verifier")
	}
	reader, err := gzip.NewReader(strings.NewReader(verifier))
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
	name := helper.Name()
	args := []string{path, tag, source, asset, hex.EncodeToString(digest)}
	if emulator != "" {
		args = append([]string{name}, args...)
		name = emulator
	}
	if _, runErr := runProbe(ctx, name, args...); runErr != nil {
		return fmt.Errorf("embedded verifier: %w", runErr)
	}
	return nil
}
