package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReleaseProvenance(t *testing.T) {
	path, tag, proof := os.Getenv("PF_RELEASE_ARTIFACT"), os.Getenv("PF_RELEASE_TAG"), os.Getenv("PF_RELEASE_ATTESTATION")
	if path == "" && tag == "" && proof == "" {
		t.Skip("requires a release artifact and signed attestation")
	}
	if path == "" || !stableVersion(tag) || proof == "" {
		t.Fatal("incomplete provenance fixture")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxBinary {
		t.Fatal("published archive exceeds updater download limit")
	}
	digest := sha256.Sum256(data)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := verifyProvenance(ctx, proof, tag, filepath.Base(path), digest[:]); err != nil {
		t.Fatal(err)
	}
	if err := extractBinary(bytes.NewReader(data), io.Discard); err != nil {
		t.Fatalf("published archive layout: %v", err)
	}
	badDigest := digest
	badDigest[0] ^= 0xff
	if err := verifyProvenance(ctx, proof, tag, filepath.Base(path), badDigest[:]); err == nil {
		t.Fatal("accepted altered archive")
	}
	if err := verifyProvenance(ctx, proof, "v0.0.0", filepath.Base(path), digest[:]); err == nil {
		t.Fatal("accepted wrong release tag")
	}
	if err := verifyProvenance(ctx, proof, tag, "wrong-name", digest[:]); err == nil {
		t.Fatal("accepted wrong archive name")
	}
}
