package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/opencontainers/go-digest"
)

var (
	// ErrReleaseEvidenceVerifierUnavailable is returned when verification is
	// required but the verifier, policy, or trust root cannot be consulted.
	ErrReleaseEvidenceVerifierUnavailable = errors.New("release evidence verifier is unavailable")
	// ErrReleaseEvidenceRejected is returned when signed evidence fails policy.
	ErrReleaseEvidenceRejected = errors.New("release evidence verification rejected")
)

// ReleaseEvidenceVerifyMode identifies the caller. A4 uses SiteCandidate before
// creating containers. Registration and recovery share the same fail-closed contract.
type ReleaseEvidenceVerifyMode string

const (
	ReleaseEvidenceModeRegistration    ReleaseEvidenceVerifyMode = "registration"
	ReleaseEvidenceModeSiteCandidate   ReleaseEvidenceVerifyMode = "site_candidate"
	ReleaseEvidenceModeCatalogRecovery ReleaseEvidenceVerifyMode = "catalog_recovery"
	ReleaseEvidenceModeMirror          ReleaseEvidenceVerifyMode = "mirror"
	ReleaseEvidenceModeOfflineBundle   ReleaseEvidenceVerifyMode = "offline_bundle"
)

// ReleaseEvidenceVerificationRequest is the A4 / registration verification contract.
// ImageReference alone is never sufficient; RegistryDigest must be a sha256 digest.
type ReleaseEvidenceVerificationRequest struct {
	Mode            ReleaseEvidenceVerifyMode
	ImageReference  string
	RegistryDigest  string
	SourceRevision  string
	Platform        string
	PackagedWeights string
	AllowTagOnly    bool
	BundlePresent   bool
	VerifierReady   bool
}

// ReleaseEvidenceVerifier checks signed release evidence before an image is used.
// Implementations must fail closed on missing policy, trust root, or signer mismatch.
type ReleaseEvidenceVerifier interface {
	VerifyBeforeUse(context.Context, ReleaseEvidenceVerificationRequest) error
}

// VerifyReleaseEvidenceBeforeUse applies the B3 fail-closed gate.
//
// When requireVerification is false and verifier is nil, existing workloads continue
// (legacy unsigned catalog entries). When verification is required, a nil or unreadiness
// verifier denies use. Tag-only references are always rejected once verification runs.
func VerifyReleaseEvidenceBeforeUse(
	ctx context.Context,
	verifier ReleaseEvidenceVerifier,
	requireVerification bool,
	request ReleaseEvidenceVerificationRequest,
) error {
	if !requireVerification && verifier == nil {
		return nil
	}
	if verifier == nil || !request.VerifierReady {
		return fmt.Errorf("%w: refusing image use", ErrReleaseEvidenceVerifierUnavailable)
	}
	if strings.TrimSpace(string(request.Mode)) == "" {
		return fmt.Errorf("%w: verification mode is required", ErrReleaseEvidenceRejected)
	}
	if request.AllowTagOnly || strings.TrimSpace(request.RegistryDigest) == "" {
		return fmt.Errorf("%w: tag-only image references are rejected", ErrReleaseEvidenceRejected)
	}
	parsed, err := digest.Parse(strings.TrimSpace(request.RegistryDigest))
	if err != nil || parsed.Algorithm() != digest.SHA256 {
		return fmt.Errorf("%w: registry digest must be sha256", ErrReleaseEvidenceRejected)
	}
	if !request.BundlePresent {
		return fmt.Errorf("%w: signed release evidence bundle is missing", ErrReleaseEvidenceRejected)
	}
	if strings.TrimSpace(request.ImageReference) == "" {
		return fmt.Errorf("%w: image reference is required", ErrReleaseEvidenceRejected)
	}
	if err := verifier.VerifyBeforeUse(ctx, request); err != nil {
		return fmt.Errorf("%w: %v", ErrReleaseEvidenceRejected, err)
	}
	return nil
}
