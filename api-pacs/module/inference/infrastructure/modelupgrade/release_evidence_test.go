package modelupgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type staticReleaseEvidenceVerifier struct {
	err error
}

func (verifier staticReleaseEvidenceVerifier) VerifyBeforeUse(
	context.Context,
	ReleaseEvidenceVerificationRequest,
) error {
	return verifier.err
}

func TestVerifyReleaseEvidenceBeforeUseLegacyPathUnchanged(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		nil,
		false,
		ReleaseEvidenceVerificationRequest{},
	)
	if err != nil {
		t.Fatalf("legacy unsigned path must remain open when verification is disabled: %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseFailsClosedWhenUnavailable(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		nil,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "sha256:" + strings.Repeat("a", 64),
			BundlePresent:  true,
			VerifierReady:  false,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceVerifierUnavailable) {
		t.Fatalf("expected verifier unavailable, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseRejectsTagOnly(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		staticReleaseEvidenceVerifier{},
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "",
			AllowTagOnly:   true,
			BundlePresent:  true,
			VerifierReady:  true,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for tag-only reference, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseRejectsMissingBundle(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		staticReleaseEvidenceVerifier{},
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "sha256:" + strings.Repeat("b", 64),
			BundlePresent:  false,
			VerifierReady:  true,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for missing bundle, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseRejectsUntrustedSigner(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		staticReleaseEvidenceVerifier{err: errors.New("unexpected signer")},
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "sha256:" + strings.Repeat("c", 64),
			BundlePresent:  true,
			VerifierReady:  true,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for untrusted signer, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseAcceptsTrustedBundle(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		staticReleaseEvidenceVerifier{},
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "sha256:" + strings.Repeat("d", 64),
			BundlePresent:  true,
			VerifierReady:  true,
		},
	)
	if err != nil {
		t.Fatalf("trusted bundle must verify: %v", err)
	}
}
