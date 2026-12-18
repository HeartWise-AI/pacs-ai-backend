package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// DeploymentTransitionReceipt is an immutable per-sequence commit proof written
// atomically with a Firestore operation mutation. It is not a second audit chain.
//
// Receipts are written for every Firestore create/update, including when
// DEPLOYMENT_AUDIT_WRITER=a5. That is intentional and safe: receipts do not
// alter A5 outbox rows, lock documents, or legacy audit history — they only
// provide transition-specific commit evidence for recovery.
type DeploymentTransitionReceipt struct {
	OperationID      string `firestore:"operation_id"`
	Sequence         int64  `firestore:"sequence"`
	TenantID         string `firestore:"tenant_id"`
	RegistrationID   string `firestore:"registration_id,omitempty"`
	Status           string `firestore:"status"`
	Stage            string `firestore:"stage"`
	ErrorCode        string `firestore:"error_code,omitempty"`
	RequestedDigest  string `firestore:"requested_image_digest,omitempty"`
	ActiveDigest     string `firestore:"active_image_digest,omitempty"`
	TransitionDigest string `firestore:"transition_digest"`
	UpdatedAt        int64  `firestore:"updated_at"`
}

// TransitionDigestFromOperation hashes one canonical transition identity.
// It never includes free-text error messages or patient identifiers.
// Callers must persist this exact digest on the local intent before mutation
// and on the Firestore receipt in the same transaction as the operation write.
func TransitionDigestFromOperation(operation InferenceModelDeploymentOperation) string {
	activeDigest := ""
	if operation.Active != nil {
		activeDigest = strings.TrimSpace(operation.Active.ImageDigest)
	}
	material := fmt.Sprintf(
		"%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		strings.TrimSpace(operation.ID),
		strings.TrimSpace(operation.TenantID),
		operation.Sequence,
		strings.TrimSpace(operation.ModelID),
		strings.TrimSpace(string(operation.Status)),
		strings.TrimSpace(string(operation.Stage)),
		strings.TrimSpace(operation.ErrorCode),
		strings.TrimSpace(operation.RequestedImageDigest),
		activeDigest,
	)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

// TransitionReceiptSubcollection is the Firestore subcollection under an operation.
const TransitionReceiptSubcollection = "transition_receipts"
