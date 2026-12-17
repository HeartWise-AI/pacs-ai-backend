package modelupgrade

import (
	"context"
	"strings"

	"api-pacs/internal/deploymentaudit"
	"api-pacs/module/access/identity"
)

// AttributionFromPrincipal copies audit attribution from a trusted principal.
// Request-supplied actor fields are never used.
func AttributionFromPrincipal(principal identity.Principal, automatic bool) DeploymentAuditAttribution {
	attr := DeploymentAuditAttribution{
		EffectivePrincipal: principal.EffectiveActor(),
	}
	switch strings.TrimSpace(principal.Kind) {
	case identity.KindDelegated:
		attr.DelegatedHuman = strings.TrimSpace(principal.OnBehalfOf)
		attr.RequestingHuman = attr.DelegatedHuman
		attr.AgentID = firstNonEmpty(principal.ServiceID, principal.Subject)
		attr.Origin = deploymentaudit.OriginAgent
	case identity.KindMachine:
		attr.AgentID = firstNonEmpty(principal.ServiceID, principal.Subject)
		attr.Origin = deploymentaudit.OriginAgent
	case identity.KindSystem:
		attr.Origin = deploymentaudit.OriginAutomatic
	case identity.KindUser:
		attr.RequestingHuman = strings.TrimSpace(principal.Subject)
		attr.Origin = deploymentaudit.OriginAuthenticated
	default:
		if actor := principal.EffectiveActor(); actor != "" {
			attr.RequestingHuman = actor
			attr.Origin = deploymentaudit.OriginAuthenticated
		} else {
			attr.Origin = deploymentaudit.OriginUnknown
		}
	}
	if automatic {
		attr.Origin = deploymentaudit.OriginAutomatic
	}
	return attr
}

// AttributionFromContext prefers the trusted principal; automatic runs use
// OriginAutomatic. Request Attribution is never consulted.
func AttributionFromContext(ctx context.Context, actorUserID string, automatic bool) DeploymentAuditAttribution {
	if automatic {
		attr := DeploymentAuditAttribution{Origin: deploymentaudit.OriginAutomatic}
		if principal, ok := identity.FromContext(ctx); ok {
			attr.EffectivePrincipal = principal.EffectiveActor()
			attr.AgentID = firstNonEmpty(principal.ServiceID, principal.Subject)
		}
		return attr
	}
	if principal, ok := identity.FromContext(ctx); ok {
		return AttributionFromPrincipal(principal, false)
	}
	actorUserID = strings.TrimSpace(actorUserID)
	if actorUserID == "" {
		return DeploymentAuditAttribution{Origin: deploymentaudit.OriginUnknown}
	}
	return DeploymentAuditAttribution{
		RequestingHuman:    actorUserID,
		EffectivePrincipal: actorUserID,
		Origin:             deploymentaudit.OriginAuthenticated,
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
