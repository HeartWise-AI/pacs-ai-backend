package medlog

import (
	"strings"

	"github.com/google/uuid"
)

// Fixed namespace for fact-kind-scoped deployment evidence event IDs. Distinct
// from intent.EventID so uncertain / rejected / committed outbox rows never
// collide on event_id while remaining stable across crash/replay.
var deploymentEvidenceNamespace = uuid.MustParse("a7a72e01-6d10-4f0d-9c3e-2b8f1d4e5a60")

// DeploymentEvidenceEventID returns a deterministic UUIDv5 for one sealed
// outbox fact derived from the durable intent event id and fact kind.
func DeploymentEvidenceEventID(intentEventID, factKind string) string {
	intentEventID = strings.TrimSpace(intentEventID)
	factKind = strings.TrimSpace(factKind)
	if intentEventID == "" || factKind == "" {
		return ""
	}
	return uuid.NewSHA1(
		deploymentEvidenceNamespace,
		[]byte("medlog.deployment.evidence\x00"+intentEventID+"\x00"+factKind),
	).String()
}
