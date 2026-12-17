package service

import (
	"context"
	"errors"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

// authorizeModelAction enforces the A3 matrix at the service boundary.
// A trusted principal is required; missing principals fail closed.
func authorizeModelAction(ctx context.Context, action identity.Action, tenantID, registrationID, requesterID string) error {
	principal, ok := identity.FromContext(ctx)
	if !ok {
		return errors.New(apiError.UnauthorizedAccess)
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
		return "", errors.New(apiError.UnauthorizedAccess)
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

// filterModelsByRegistrationScope drops registrations outside the principal's
// allowlist. An empty allowlist means every registration in the tenant/site.
func filterModelsByRegistrationScope(ctx context.Context, models []entity.InferenceModel) []entity.InferenceModel {
	principal, ok := identity.FromContext(ctx)
	if !ok || len(principal.RegistrationIDs) == 0 {
		return models
	}
	filtered := make([]entity.InferenceModel, 0, len(models))
	for _, model := range models {
		if principal.AllowsRegistration(model.ID) {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

// authorizeReadRegistration enforces models.read for one registration.
func authorizeReadRegistration(ctx context.Context, tenantID, registrationID string) error {
	return authorizeModelAction(ctx, identity.ActionRead, tenantID, registrationID, "")
}
