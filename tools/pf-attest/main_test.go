package main

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	intoto "github.com/in-toto/attestation/go/v1"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

func TestVerifiedIdentityPolicy(t *testing.T) {
	const ref = "refs/tags/v2.3.0"
	const asset = "perfuncted_2.3.0_linux_amd64.tar.gz"
	source := strings.Repeat("a", 40)
	digest := sha256.Sum256([]byte("fixture"))
	for _, tc := range []struct {
		name   string
		mutate func(*verify.VerificationResult)
	}{
		{"valid", nil},
		{"missing signature", func(r *verify.VerificationResult) { r.Signature = nil }},
		{"missing certificate", func(r *verify.VerificationResult) { r.Signature.Certificate = nil }},
		{"runner", func(r *verify.VerificationResult) { r.Signature.Certificate.RunnerEnvironment = "self-hosted" }},
		{"repository", func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryURI = "https://github.com/other/repo"
		}},
		{"tag", func(r *verify.VerificationResult) { r.Signature.Certificate.SourceRepositoryRef = "refs/tags/v2.2.0" }},
		{"repository ID", func(r *verify.VerificationResult) { r.Signature.Certificate.SourceRepositoryIdentifier = "123" }},
		{"source commit", func(r *verify.VerificationResult) {
			r.Signature.Certificate.SourceRepositoryDigest = strings.Repeat("b", 40)
		}},
		{"predicate", func(r *verify.VerificationResult) { r.Statement.PredicateType = "https://example.invalid/other" }},
		{"subject name", func(r *verify.VerificationResult) { r.Statement.Subject[0].Name = "other.tar.gz" }},
		{"subject hash", func(r *verify.VerificationResult) { r.Statement.Subject[0].Digest["sha256"] = strings.Repeat("0", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &verify.VerificationResult{
				Signature: &verify.SignatureVerificationResult{Certificate: &certificate.Summary{Extensions: certificate.Extensions{
					RunnerEnvironment: "github-hosted", SourceRepositoryURI: repoURL, SourceRepositoryRef: ref,
					SourceRepositoryIdentifier: "1170275346", SourceRepositoryDigest: source,
				}}},
				Statement: &intoto.Statement{Type: "https://in-toto.io/Statement/v1", PredicateType: "https://slsa.dev/provenance/v1",
					Subject: []*intoto.ResourceDescriptor{{Name: asset, Digest: map[string]string{"sha256": fmt.Sprintf("%x", digest)}}}},
			}
			if tc.mutate != nil {
				tc.mutate(result)
			}
			err := checkPolicy(result, ref, source, asset, digest[:])
			if (err == nil) != (tc.mutate == nil) {
				t.Fatalf("policy: %v", err)
			}
		})
	}
	if err := checkPolicy(nil, ref, source, asset, digest[:]); err == nil {
		t.Fatal("accepted missing verification result")
	}
}
