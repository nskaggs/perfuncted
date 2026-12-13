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

func verifyProvenance(ctx context.Context, path, tag, asset string, digest []byte) error {
	// TUF starts from Sigstore's embedded trust anchor, rather than trusting
	// keys or unsigned checksums downloaded from the release.
	client, err := tuf.New(tuf.DefaultOptions().WithContext(ctx))
	if err != nil {
		return err
	}
	material, err := root.GetTrustedRoot(client)
	if err != nil {
		return err
	}
	verifier, err := verify.NewVerifier(material, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return err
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
	if result.Signature == nil || result.Signature.Certificate == nil {
		return errors.New("missing verified signing certificate")
	}
	cert := result.Signature.Certificate
	if cert.RunnerEnvironment != "github-hosted" || cert.SourceRepositoryURI != repoURL || cert.SourceRepositoryRef != ref || cert.SourceRepositoryIdentifier != "1170275346" {
		return errors.New("attestation was not produced by the official tag on a GitHub-hosted runner")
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
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "expected bundle, tag, asset and digest")
		os.Exit(2)
	}
	digest, err := hex.DecodeString(os.Args[4])
	if err != nil || len(digest) != 32 {
		fmt.Fprintln(os.Stderr, "invalid SHA-256 digest")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err = verifyProvenance(ctx, os.Args[1], os.Args[2], os.Args[3], digest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
