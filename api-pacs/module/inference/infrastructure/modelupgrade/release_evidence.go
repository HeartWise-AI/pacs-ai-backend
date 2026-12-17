package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

var (
	// ErrReleaseEvidenceVerifierUnavailable is returned when verification is
	// required but no verifier is configured.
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
// The verifier implementation loads and verifies the signed bundle itself.
type ReleaseEvidenceVerificationRequest struct {
	Mode            ReleaseEvidenceVerifyMode
	ImageReference  string
	RegistryDigest  string
	ModelID         string
	ModelVersion    string
	SourceRevision  string
	Platform        string
	PackagedWeights string
}

// ReleaseEvidenceVerifier loads the signed bundle for the digest and verifies it.
// Implementations must fail closed on missing policy, trust root, or signer mismatch.
type ReleaseEvidenceVerifier interface {
	VerifyBeforeUse(context.Context, ReleaseEvidenceVerificationRequest) error
}

// ImmutableDigestPullReference returns repository@digest for a versioned or
// digest image reference. Tag-only activation must pull by digest after verify.
func ImmutableDigestPullReference(imageReference, registryDigest string) (string, error) {
	imageReference = strings.TrimSpace(imageReference)
	registryDigest = strings.TrimSpace(registryDigest)
	parsedDigest, err := digest.Parse(registryDigest)
	if err != nil || parsedDigest.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("%w: registry digest must be sha256", ErrReleaseEvidenceRejected)
	}
	named, err := reference.ParseNormalizedNamed(imageReference)
	if err != nil || reference.IsNameOnly(named) {
		return "", fmt.Errorf("%w: a versioned image reference or immutable digest is required", ErrReleaseEvidenceRejected)
	}
	return reference.FamiliarName(reference.TrimNamed(named)) + "@" + parsedDigest.String(), nil
}

// VerifyReleaseEvidenceBeforeUse applies the B3 fail-closed gate.
//
// When requireVerification is false, existing unsigned workloads continue.
// When verification is required, a nil verifier fails closed. The verifier loads
// the bundle; callers must not assert BundlePresent/VerifierReady.
func VerifyReleaseEvidenceBeforeUse(
	ctx context.Context,
	verifier ReleaseEvidenceVerifier,
	requireVerification bool,
	request ReleaseEvidenceVerificationRequest,
) error {
	if !requireVerification {
		return nil
	}
	if verifier == nil {
		return fmt.Errorf("%w: refusing image use", ErrReleaseEvidenceVerifierUnavailable)
	}
	if strings.TrimSpace(string(request.Mode)) == "" {
		return fmt.Errorf("%w: verification mode is required", ErrReleaseEvidenceRejected)
	}
	if strings.TrimSpace(request.RegistryDigest) == "" {
		return fmt.Errorf("%w: tag-only image references are rejected", ErrReleaseEvidenceRejected)
	}
	parsed, err := digest.Parse(strings.TrimSpace(request.RegistryDigest))
	if err != nil || parsed.Algorithm() != digest.SHA256 {
		return fmt.Errorf("%w: registry digest must be sha256", ErrReleaseEvidenceRejected)
	}
	if strings.TrimSpace(request.ImageReference) == "" {
		return fmt.Errorf("%w: image reference is required", ErrReleaseEvidenceRejected)
	}
	if strings.TrimSpace(request.ModelID) == "" || strings.TrimSpace(request.ModelVersion) == "" {
		return fmt.Errorf("%w: model id and version are required", ErrReleaseEvidenceRejected)
	}
	if strings.TrimSpace(request.SourceRevision) == "" {
		return fmt.Errorf("%w: source revision is required", ErrReleaseEvidenceRejected)
	}
	switch request.Mode {
	case ReleaseEvidenceModeSiteCandidate, ReleaseEvidenceModeMirror, ReleaseEvidenceModeOfflineBundle:
		if strings.TrimSpace(request.Platform) == "" || strings.TrimSpace(request.PackagedWeights) == "" {
			return fmt.Errorf("%w: platform and packaged weights are required", ErrReleaseEvidenceRejected)
		}
	}
	if err := verifier.VerifyBeforeUse(ctx, request); err != nil {
		return fmt.Errorf("%w: %v", ErrReleaseEvidenceRejected, err)
	}
	return nil
}
