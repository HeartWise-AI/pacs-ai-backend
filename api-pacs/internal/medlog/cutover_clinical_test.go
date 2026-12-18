package medlog

import (
	"strings"
	"testing"
)

func TestClinicalCountsExcludeDeploymentAfterCutoverHelpers(t *testing.T) {
	if ClinicalOutboxSincePredicate != `tenant_id = $1 AND event_type <> 'deployment'` {
		t.Fatalf("clinical since predicate changed: %s", ClinicalOutboxSincePredicate)
	}
	if IsClinicalEventType(Deployment) {
		t.Fatal("deployment must not count as clinical")
	}
	for _, clinical := range ClinicalEventTypes() {
		if clinical == Deployment {
			t.Fatal("ClinicalEventTypes must omit deployment")
		}
	}
	// History projection must never treat clinical envelopes as audit events.
	if _, err := DocumentToAuditHistory([]byte(`{"event_type":"human-output"}`)); err == nil {
		t.Fatal("expected rejection")
	}
	if !strings.Contains(sqlDeploymentHistoryByTenant, "event_type = 'deployment'") {
		t.Fatal("history query must filter deployment rows only")
	}
	if !strings.Contains(sqlDeploymentHistoryByTenant, "SELECT MIN(pending.seq)") {
		t.Fatal("history query must cap visibility below earliest pending seq")
	}
}
