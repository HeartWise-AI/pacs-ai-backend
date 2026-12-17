package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

// UserAccessResolver resolves a human session actor's current access record.
type UserAccessResolver interface {
	Resolve(ctx context.Context, tenantID, userID, role string) (accessEntity.Access, error)
}

// MachineActorLookup returns the current principal for a machine or delegated
// subject. When nil, AuthorizeQueuedActor uses the snapshot persisted on the
// operation (expiry is treated as revocation).
type MachineActorLookup func(ctx context.Context, tenantID, subject string) (identity.Principal, error)

// AuthorizeQueuedActor re-checks deploy/move/rollback permission before
// irreversible execution. Machine and delegated actors use scopes (and optional
// live lookup); human actors resolve the user assignment. Internal system
// automatic actors (system:*) are allowed for automatic moves without a user
// document.
func AuthorizeQueuedActor(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	users UserAccessResolver,
	machines MachineActorLookup,
	now time.Time,
) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	action, permission := queuedOperationAction(operation)
	actor := strings.TrimSpace(operation.ActorUserID)
	if operation.Automatic && strings.HasPrefix(actor, "system:") {
		return nil
	}
	switch strings.TrimSpace(operation.ActorKind) {
	case identity.KindMachine, identity.KindDelegated:
		principal, err := machinePrincipalForReauth(ctx, operation, machines, now)
		if err != nil {
			return err
		}
		return identity.Authorize(principal, identity.Request{
			Action:         action,
			TenantID:       operation.TenantID,
			SiteID:         identity.SiteID(),
			RegistrationID: operation.ModelID,
			Now:            now,
		})
	default:
		if users == nil {
			return errors.New(apiError.AccessUnavailable)
		}
		access, err := users.Resolve(ctx, operation.TenantID, actor, "")
		if err != nil {
			return err
		}
		if !access.Has(permission) {
			return fmt.Errorf("%s", apiError.ForbiddenAccess)
		}
		return nil
	}
}

func queuedOperationAction(operation entity.InferenceModelDeploymentOperation) (identity.Action, string) {
	switch strings.TrimSpace(operation.AuthorizedAction) {
	case string(identity.ActionMove):
		return identity.ActionMove, accessEntity.PermModelsMove
	case string(identity.ActionRollback):
		return identity.ActionRollback, accessEntity.PermModelsRollback
	case string(identity.ActionDeploy):
		return identity.ActionDeploy, accessEntity.PermModelsDeploy
	}
	if operation.KeepRunningImage && strings.TrimSpace(operation.TargetGPUUUID) != "" {
		return identity.ActionMove, accessEntity.PermModelsMove
	}
	return identity.ActionDeploy, accessEntity.PermModelsDeploy
}

func machinePrincipalForReauth(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	machines MachineActorLookup,
	now time.Time,
) (identity.Principal, error) {
	subject := strings.TrimSpace(operation.ActorSubject)
	if subject == "" {
		subject = strings.TrimSpace(operation.ActorUserID)
	}
	if machines != nil {
		principal, err := machines(ctx, operation.TenantID, subject)
		if err != nil {
			return identity.Principal{}, err
		}
		return principal, nil
	}
	principal := identity.Principal{
		Subject:         subject,
		Kind:            strings.TrimSpace(operation.ActorKind),
		TenantID:        strings.TrimSpace(operation.TenantID),
		SiteID:          strings.TrimSpace(operation.ActorSiteID),
		Scopes:          append([]string(nil), operation.ActorScopes...),
		ServiceID:       strings.TrimSpace(operation.ActorServiceID),
		OnBehalfOf:      strings.TrimSpace(operation.ActorOnBehalfOf),
		RegistrationIDs: append([]string(nil), operation.ActorRegistrationIDs...),
		Audience:        identity.DefaultAudience(),
	}
	if operation.ActorExpiresAt > 0 {
		principal.ExpiresAt = time.Unix(operation.ActorExpiresAt, 0).UTC()
	}
	if principal.Expired(now) {
		return identity.Principal{}, errors.New(apiError.UnauthorizedAccess)
	}
	if len(principal.Scopes) == 0 {
		return identity.Principal{}, errors.New(apiError.ForbiddenAccess)
	}
	return principal, nil
}
