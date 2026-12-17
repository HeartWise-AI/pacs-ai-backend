package identity

import (
	"errors"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
)

// Action is a model-administration decision checked at API and service boundaries.
type Action string

const (
	ActionRead         Action = "read"
	ActionPlan         Action = "plan"
	ActionApprove      Action = "approve"
	ActionDeploy       Action = "deploy"
	ActionRollback     Action = "rollback"
	ActionRegister     Action = "register"
	ActionMove         Action = "move"
	ActionLifecycle    Action = "lifecycle"
	ActionDecommission Action = "decommission"
	ActionPublish      Action = "publish"
	ActionRevoke       Action = "revoke"
)

// PermissionForAction maps an action to its catalog permission.
func PermissionForAction(action Action) string {
	switch action {
	case ActionRead:
		return accessEntity.PermModelsRead
	case ActionPlan:
		return accessEntity.PermModelsPlan
	case ActionApprove:
		return accessEntity.PermModelsApprove
	case ActionDeploy:
		return accessEntity.PermModelsDeploy
	case ActionRollback:
		return accessEntity.PermModelsRollback
	case ActionRegister:
		return accessEntity.PermModelsRegister
	case ActionMove:
		return accessEntity.PermModelsMove
	case ActionLifecycle:
		return accessEntity.PermModelsLifecycle
	case ActionDecommission:
		return accessEntity.PermModelsDecommission
	case ActionPublish:
		return accessEntity.PermModelsPublish
	case ActionRevoke:
		return accessEntity.PermModelsRevoke
	default:
		return ""
	}
}

// Request describes one authorization decision.
type Request struct {
	Action         Action
	TenantID       string
	SiteID         string
	RegistrationID string
	// RequesterID is the identity that created the change being approved.
	// Required for ActionApprove; self-approval is denied.
	RequesterID string
	Now         time.Time
}

// Authorize checks permission, site, tenant, registration scope and
// self-approval. Caller-supplied actor overrides are never consulted; the
// principal must already be derived from trusted claims.
func Authorize(principal Principal, req Request) error {
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if principal.Expired(now) {
		return errors.New(apiError.UnauthorizedAccess)
	}
	permission := PermissionForAction(req.Action)
	if permission == "" {
		return errors.New(apiError.ForbiddenAccess)
	}
	if !principalHolds(principal, permission) {
		return errors.New(apiError.ForbiddenAccess)
	}
	expectedSite := strings.TrimSpace(req.SiteID)
	if expectedSite == "" {
		expectedSite = SiteID()
	}
	switch {
	case principal.Kind == KindMachine || principal.Kind == KindDelegated:
		// Machine credentials always bind a site; refuse when the host has none
		// or the claim disagrees.
		if expectedSite == "" || principal.SiteID == "" || principal.SiteID != expectedSite {
			return errors.New(apiError.ForbiddenAccess)
		}
	case expectedSite != "" && principal.SiteID != "" && principal.SiteID != expectedSite:
		return errors.New(apiError.ForbiddenAccess)
	case expectedSite != "" && principal.SiteID == "":
		return errors.New(apiError.ForbiddenAccess)
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" || principal.TenantID == "" || principal.TenantID != tenantID {
		return errors.New(apiError.ForbiddenAccess)
	}
	if registrationID := strings.TrimSpace(req.RegistrationID); registrationID != "" && !principal.AllowsRegistration(registrationID) {
		// Non-disclosing: treat out-of-scope registrations as missing.
		return errors.New(apiError.MissingRecord)
	}
	if req.Action == ActionApprove {
		if err := DenySelfApproval(principal, req.RequesterID); err != nil {
			return err
		}
	}
	return nil
}

func principalHolds(principal Principal, permission string) bool {
	if principal.HasScope(permission) {
		return true
	}
	return accessEntity.ModelsManageImplies(permission) && principal.HasScope(accessEntity.PermModelsManage)
}

// DenySelfApproval rejects an approval when the approver is the requester
// directly, via on-behalf-of, or through a delegated machine identity.
func DenySelfApproval(approver Principal, requesterID string) error {
	requesterID = strings.TrimSpace(requesterID)
	if requesterID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	candidates := []string{
		approver.Subject,
		approver.EffectiveActor(),
		approver.OnBehalfOf,
		approver.ServiceID,
		approver.DelegationParent,
	}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) != "" && strings.TrimSpace(candidate) == requesterID {
			return errors.New(apiError.ForbiddenAccess)
		}
	}
	return nil
}

// FromAccess builds a user principal from a session-resolved access record.
// Site is taken from trusted configuration; scopes are the held permissions.
// When the access record is model-restricted, RegistrationIDs carries that
// allowlist so service authorization cannot widen to every registration.
func FromAccess(tenantID, userID, siteID string, access accessEntity.Access) Principal {
	if siteID == "" {
		siteID = SiteID()
	}
	return Principal{
		Subject:         strings.TrimSpace(userID),
		Kind:            KindUser,
		TenantID:        strings.TrimSpace(tenantID),
		SiteID:          strings.TrimSpace(siteID),
		Scopes:          append([]string(nil), access.PermissionList()...),
		RegistrationIDs: append([]string(nil), access.ModelIDList()...),
		Audience:        defaultAudience,
		Issuer:          "session",
	}
}

// SystemPrincipal builds a trusted principal for automatic internal actors
// such as GPU auto-placement. It is never issued as an HTTP credential.
func SystemPrincipal(tenantID, subject string, scopes ...string) Principal {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		subject = "system:internal"
	}
	if len(scopes) == 0 {
		scopes = []string{accessEntity.PermModelsMove, accessEntity.PermModelsDeploy, accessEntity.PermModelsRead}
	}
	return Principal{
		Subject:  subject,
		Kind:     KindSystem,
		TenantID: strings.TrimSpace(tenantID),
		SiteID:   SiteID(),
		Scopes:   append([]string(nil), scopes...),
		Audience: defaultAudience,
		Issuer:   "system",
	}
}

// AuthorizeAccess applies the same matrix to session access without a machine token.
func AuthorizeAccess(access accessEntity.Access, principal Principal, req Request) error {
	permission := PermissionForAction(req.Action)
	if permission == "" || !access.Has(permission) {
		return errors.New(apiError.ForbiddenAccess)
	}
	// Bind tenant/site from the principal derived from the session.
	return Authorize(principal, req)
}
