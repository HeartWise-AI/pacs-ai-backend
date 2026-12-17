package modelupgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type staticReleaseEvidenceVerifier struct {
	err     error
	calls   int
	lastReq ReleaseEvidenceVerificationRequest
}

func (verifier *staticReleaseEvidenceVerifier) VerifyBeforeUse(
	_ context.Context,
	request ReleaseEvidenceVerificationRequest,
) error {
	verifier.calls++
	verifier.lastReq = request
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

func TestVerifyReleaseEvidenceBeforeUseFailsClosedWhenNilVerifier(t *testing.T) {
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		nil,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:            ReleaseEvidenceModeSiteCandidate,
			ImageReference:  "heartwisehub/model:1.0.0",
			RegistryDigest:  "sha256:" + strings.Repeat("a", 64),
			ModelID:         "model-1",
			ModelVersion:    "1.0.0",
			SourceRevision:  testSourceSHA,
			Platform:        "linux/amd64",
			PackagedWeights: testWeightsSHA,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceVerifierUnavailable) {
		t.Fatalf("expected verifier unavailable, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseRejectsTagOnly(t *testing.T) {
	verifier := &staticReleaseEvidenceVerifier{}
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		verifier,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:            ReleaseEvidenceModeSiteCandidate,
			ImageReference:  "heartwisehub/model:1.0.0",
			RegistryDigest:  "",
			ModelID:         "model-1",
			ModelVersion:    "1.0.0",
			SourceRevision:  testSourceSHA,
			Platform:        "linux/amd64",
			PackagedWeights: testWeightsSHA,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for tag-only reference, got %v", err)
	}
	if verifier.calls != 0 {
		t.Fatalf("verifier must not run for tag-only references")
	}
}

func TestVerifyReleaseEvidenceBeforeUseRequiresSiteCandidateBindings(t *testing.T) {
	verifier := &staticReleaseEvidenceVerifier{}
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		verifier,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:           ReleaseEvidenceModeSiteCandidate,
			ImageReference: "heartwisehub/model:1.0.0",
			RegistryDigest: "sha256:" + strings.Repeat("b", 64),
			ModelID:        "model-1",
			ModelVersion:   "1.0.0",
			SourceRevision: testSourceSHA,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for missing platform/weights, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseRejectsUntrustedSigner(t *testing.T) {
	verifier := &staticReleaseEvidenceVerifier{err: errors.New("unexpected signer")}
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		verifier,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:            ReleaseEvidenceModeSiteCandidate,
			ImageReference:  "heartwisehub/model:1.0.0",
			RegistryDigest:  "sha256:" + strings.Repeat("c", 64),
			ModelID:         "model-1",
			ModelVersion:    "1.0.0",
			SourceRevision:  testSourceSHA,
			Platform:        "linux/amd64",
			PackagedWeights: testWeightsSHA,
		},
	)
	if !errors.Is(err, ErrReleaseEvidenceRejected) {
		t.Fatalf("expected rejection for untrusted signer, got %v", err)
	}
}

func TestVerifyReleaseEvidenceBeforeUseAcceptsTrustedBundle(t *testing.T) {
	verifier := &staticReleaseEvidenceVerifier{}
	err := VerifyReleaseEvidenceBeforeUse(
		context.Background(),
		verifier,
		true,
		ReleaseEvidenceVerificationRequest{
			Mode:            ReleaseEvidenceModeSiteCandidate,
			ImageReference:  "heartwisehub/model:1.0.0",
			RegistryDigest:  "sha256:" + strings.Repeat("d", 64),
			ModelID:         "model-1",
			ModelVersion:    "1.0.0",
			SourceRevision:  testSourceSHA,
			Platform:        "linux/amd64",
			PackagedWeights: testWeightsSHA,
		},
	)
	if err != nil {
		t.Fatalf("trusted bundle must verify: %v", err)
	}
	if verifier.calls != 1 {
		t.Fatalf("verifier calls = %d", verifier.calls)
	}
}

func TestImmutableDigestPullReference(t *testing.T) {
	got, err := ImmutableDigestPullReference("heartwisehub/model:2.0.0", testDigest)
	if err != nil {
		t.Fatal(err)
	}
	want := "heartwisehub/model@" + testDigest
	if got != want {
		t.Fatalf("immutable pull reference = %q, want %q", got, want)
	}
}
