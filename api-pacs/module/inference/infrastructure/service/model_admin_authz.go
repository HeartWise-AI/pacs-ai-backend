package service

import (
	"context"
	"errors"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
)

// authorizeModelAction enforces the A3 matrix at the service boundary.
// When a principal is present it is authoritative for tenant, site and scopes.
// Missing principals keep compatibility for direct unit tests that call the
// service without HTTP middleware; production routes always bind one.
func authorizeModelAction(ctx context.Context, action identity.Action, tenantID, registrationID, requesterID string) error {
	principal, ok := identity.FromContext(ctx)
	if !ok {
		return nil
	}
	return identity.Authorize(principal, identity.Request{
		Action:         action,
		TenantID:       tenantID,
		SiteID:         identity.SiteID(),
		RegistrationID: registrationID,
		RequesterID:    requesterID,
		Now:            time.Now().UTC(),
	})
}

// rejectForgedActor rejects a caller-supplied actor that disagrees with the
// trusted principal. Empty request actors are replaced by the principal.
func rejectForgedActor(ctx context.Context, actorUserID string) (string, error) {
	principal, ok := identity.FromContext(ctx)
	if !ok {
		return strings.TrimSpace(actorUserID), nil
	}
	trusted := principal.EffectiveActor()
	if trusted == "" {
		return "", errors.New(apiError.UnauthorizedAccess)
	}
	if supplied := strings.TrimSpace(actorUserID); supplied != "" && supplied != trusted {
		return "", errors.New(apiError.ForbiddenAccess)
	}
	return trusted, nil
}
