package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const repoURL = "https://github.com/nskaggs/perfuncted"

var errTrustUnavailable = errors.New("trusted signing material unavailable")

func verifyProvenance(ctx context.Context, path, tag, source, asset string, digest []byte) error {
	// TUF starts from Sigstore's embedded trust anchor, rather than trusting
	// keys or unsigned checksums downloaded from the release.
	client, err := tuf.New(tuf.DefaultOptions().WithContext(ctx))
	if err != nil {
		return fmt.Errorf("%w: %w", errTrustUnavailable, err)
	}
	material, err := root.GetTrustedRoot(client)
	if err != nil {
		return fmt.Errorf("%w: %w", errTrustUnavailable, err)
	}
	verifier, err := verify.NewVerifier(material, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return fmt.Errorf("%w: %w", errTrustUnavailable, err)
	}
	b, err := bundle.LoadJSONFromPath(path)
	if err != nil {
		return err
	}
	ref := "refs/tags/" + tag
	id, err := verify.NewShortCertificateIdentity("https://token.actions.githubusercontent.com", "", repoURL+"/.github/workflows/release.yml@"+ref, "")
	if err != nil {
		return err
	}
	result, err := verifier.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha256", digest), verify.WithCertificateIdentity(id)))
	if err != nil {
		return err
	}
	return checkPolicy(result, ref, source, asset, digest)
}

// The caller must first cryptographically verify the signature and identity.
func checkPolicy(result *verify.VerificationResult, ref, source, asset string, digest []byte) error {
	if result == nil || result.Signature == nil || result.Signature.Certificate == nil {
		return errors.New("missing verified signing certificate")
	}
	cert := result.Signature.Certificate
	if cert.RunnerEnvironment != "github-hosted" || cert.SourceRepositoryURI != repoURL || cert.SourceRepositoryRef != ref || cert.SourceRepositoryIdentifier != "1170275346" || cert.SourceRepositoryDigest != source {
		return errors.New("attestation does not match the official tag, source commit and GitHub-hosted runner")
	}
	if result.Statement == nil || result.Statement.GetPredicateType() != "https://slsa.dev/provenance/v1" {
		return errors.New("missing SLSA build provenance")
	}
	for _, subject := range result.Statement.GetSubject() {
		if subject.GetName() == asset && subject.GetDigest()["sha256"] == fmt.Sprintf("%x", digest) {
			return nil
		}
	}
	return errors.New("attestation does not name the expected release artifact")
}

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "expected bundle, tag, source commit, asset and digest")
		os.Exit(2)
	}
	source, sourceErr := hex.DecodeString(os.Args[3])
	if sourceErr != nil || len(source) != 20 {
		fmt.Fprintln(os.Stderr, "invalid source commit digest")
		os.Exit(2)
	}
	digest, err := hex.DecodeString(os.Args[5])
	if err != nil || len(digest) != 32 {
		fmt.Fprintln(os.Stderr, "invalid SHA-256 digest")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err = verifyProvenance(ctx, os.Args[1], os.Args[2], os.Args[3], os.Args[4], digest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errTrustUnavailable) || ctx.Err() != nil {
			os.Exit(3)
		}
		os.Exit(1)
	}
}
