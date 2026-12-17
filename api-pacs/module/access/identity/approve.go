package identity

import (
	"errors"
	"strings"

	apiError "api-pacs/internal/errors"
)

// ApprovalDecision is the outcome of an independent human approval.
type ApprovalDecision struct {
	PlanID      string
	PlanHash    string
	Approved    bool
	Reason      string
	RequesterID string
}

// AuthorizeApproval checks that the approver may approve and is not the
// requester (directly or through delegation).
func AuthorizeApproval(approver Principal, decision ApprovalDecision) error {
	if strings.TrimSpace(decision.PlanID) == "" || strings.TrimSpace(decision.PlanHash) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if err := Authorize(approver, Request{
		Action:      ActionApprove,
		TenantID:    approver.TenantID,
		SiteID:      approver.SiteID,
		RequesterID: decision.RequesterID,
	}); err != nil {
		return err
	}
	return nil
}
