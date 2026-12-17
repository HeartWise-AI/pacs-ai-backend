package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// DeploymentTransitionReceipt is an immutable per-sequence commit proof written
// atomically with a Firestore operation mutation. It is not a second audit chain.
type DeploymentTransitionReceipt struct {
	OperationID      string `firestore:"operation_id"`
	Sequence         int64  `firestore:"sequence"`
	TenantID         string `firestore:"tenant_id"`
	Status           string `firestore:"status"`
	Stage            string `firestore:"stage"`
	ErrorCode        string `firestore:"error_code,omitempty"`
	TransitionDigest string `firestore:"transition_digest"`
	UpdatedAt        int64  `firestore:"updated_at"`
}

// TransitionDigestFromOperation hashes stable transition identity fields.
// It never includes free-text error messages or patient identifiers.
func TransitionDigestFromOperation(operation InferenceModelDeploymentOperation) string {
	activeDigest := ""
	if operation.Active != nil {
		activeDigest = strings.TrimSpace(operation.Active.ImageDigest)
	}
	material := fmt.Sprintf(
		"%s\x00%s\x00%s\x00%s\x00%s\x00%d",
		strings.TrimSpace(string(operation.Status)),
		strings.TrimSpace(string(operation.Stage)),
		strings.TrimSpace(operation.ErrorCode),
		strings.TrimSpace(operation.RequestedImageDigest),
		activeDigest,
		operation.Sequence,
	)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

// TransitionReceiptSubcollection is the Firestore subcollection under an operation.
const TransitionReceiptSubcollection = "transition_receipts"
