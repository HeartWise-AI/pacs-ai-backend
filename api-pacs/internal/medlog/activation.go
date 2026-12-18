package medlog

import (
	"fmt"
	"strconv"
	"strings"
)

// Clinical activation attribution keys carried in Source.Local / document.X.
// Remote intake rejects these; only trusted internal producers may set them.
const (
	LocalActivationID         = "x-activation_id"
	LocalActivationSeq        = "x-activation_seq"
	LocalActivationProvenance = "x-activation_provenance"
	LocalRegistrationID       = "x-registration_id"
	LocalImageDigest          = "x-image_digest"
	LocalOperationID          = "x-operation_id"
	LocalGeneration           = "x-generation"
	LocalCatalogVersionID     = "x-catalog_version_id"
)

// ActivationProvenanceUnknown marks legacy/unmanaged executions with no
// trustworthy activation evidence (A7.3).
const ActivationProvenanceUnknown = "unknown"

// ActivationProvenanceTrusted marks server-resolved activation evidence.
const ActivationProvenanceTrusted = "trusted"

// ActivationBinding is the immutable snapshot resolved when the backend
// selects the container for an execution.
type ActivationBinding struct {
	ActivationID     string
	ActivationSeq    int64
	RegistrationID   string
	OperationID      string
	Generation       int64
	CatalogVersionID string
	ImageDigest      string
	ModelName        string
	ModelVersion     string
	Provenance       string // trusted | unknown
}

// BindActivationOntoSource copies allowlisted activation fields into source.Local
// without overwriting unrelated local keys. Empty trusted fields yield explicit
// unknown provenance rather than inventing an identity.
func BindActivationOntoSource(source *Source, binding ActivationBinding) {
	if source == nil {
		return
	}
	if source.Local == nil {
		source.Local = map[string]any{}
	}
	provenance := strings.TrimSpace(binding.Provenance)
	activationID := strings.TrimSpace(binding.ActivationID)
	if provenance == "" {
		if activationID == "" {
			provenance = ActivationProvenanceUnknown
		} else {
			provenance = ActivationProvenanceTrusted
		}
	}
	source.Local[LocalActivationProvenance] = provenance
	if provenance == ActivationProvenanceUnknown || activationID == "" {
		source.Local[LocalActivationProvenance] = ActivationProvenanceUnknown
		return
	}
	source.Local[LocalActivationID] = activationID
	if binding.ActivationSeq > 0 {
		source.Local[LocalActivationSeq] = binding.ActivationSeq
	}
	setLocalString(source.Local, LocalRegistrationID, binding.RegistrationID)
	setLocalString(source.Local, LocalImageDigest, binding.ImageDigest)
	setLocalString(source.Local, LocalOperationID, binding.OperationID)
	setLocalString(source.Local, LocalCatalogVersionID, binding.CatalogVersionID)
	if binding.Generation > 0 {
		source.Local[LocalGeneration] = binding.Generation
	}
	if name := strings.TrimSpace(binding.ModelName); name != "" {
		source.ModelName = name
	}
	if version := strings.TrimSpace(binding.ModelVersion); version != "" {
		source.ModelVersion = version
	}
}

func setLocalString(local map[string]any, key, value string) {
	if value = strings.TrimSpace(value); value != "" {
		local[key] = value
	}
}

// ActivationIDFromLocal reads a sealed or in-progress local map.
func ActivationIDFromLocal(local map[string]any) string {
	if local == nil {
		return ""
	}
	return localString(local, LocalActivationID)
}

// ActivationProvenanceFromLocal reads the provenance marker.
func ActivationProvenanceFromLocal(local map[string]any) string {
	if local == nil {
		return ""
	}
	return localString(local, LocalActivationProvenance)
}

func localString(local map[string]any, key string) string {
	value, ok := local[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

// FormatActivationSeq formats an activation sequence for logs without inventing zero.
func FormatActivationSeq(seq int64) string {
	if seq <= 0 {
		return ""
	}
	return strconv.FormatInt(seq, 10)
}
