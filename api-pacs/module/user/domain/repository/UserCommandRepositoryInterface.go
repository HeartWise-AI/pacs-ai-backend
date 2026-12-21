package repository

import (
	"context"

	"api-pacs/module/user/domain/entity"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
)

type UserCommandRepositoryInterface interface {
	// DeleteTenantUser deletes a tenant user
	DeleteTenantUser(ctx context.Context, tenantID, id string) error
	// DeleteTenantUserEmailInvite deletes a tenant user email invite
	DeleteTenantUserEmailInvite(ctx context.Context, ID string) error
	// InsertTenantUser inserts a tenant user and returns the inserted ID
	InsertTenantUser(ctx context.Context, data repositoryTypes.CreateTenantUser) (string, error)
	// InsertUserPolicyAcceptances creates immutable, idempotent policy acceptance records.
	InsertUserPolicyAcceptances(ctx context.Context, acceptances []entity.UserPolicyAcceptance) error
	// GenerateTenantUserEmailVerificationLink generates a Firebase email verification link
	GenerateTenantUserEmailVerificationLink(ctx context.Context, tenantID, email string) (string, error)
	// InsertTenantUserEmailInvite inserts a tenant user email invite
	InsertTenantUserEmailInvite(ctx context.Context, data repositoryTypes.CreateTenantUserEmailInvite) error
	// UpdateTenantUser updates a tenant user
	UpdateTenantUser(ctx context.Context, data repositoryTypes.UpdateTenantUser) error
	UpdateTenantUserAccessState(ctx context.Context, data repositoryTypes.UpdateTenantUserAccessState) error
	// UpdateTenantUserPassword updates a tenant user password
	UpdateTenantUserPassword(ctx context.Context, data repositoryTypes.UpdateTenantUserPassword) error
	// UpdateTenantUserConsent updates a tenant user consent
	UpdateTenantUserConsent(ctx context.Context, data repositoryTypes.UpdateTenantUserConsent) error
	// ChangeTenantUserEmailInvite reads an invite of the tenant, applies change and writes it back in one
	// transaction. An error of change is returned as is and nothing is written; change may run more than once.
	ChangeTenantUserEmailInvite(ctx context.Context, tenantID, ID string, change func(invite *entity.UserEmailInvite) error) error
	// UpsertUserMetadata upserts user metadata
	UpsertUserMetadata(ctx context.Context, data repositoryTypes.UpsertUserMetadata) error
	// UpdateUserViewerTourCompletedAt sets or clears the viewer tour completion time
	UpdateUserViewerTourCompletedAt(ctx context.Context, data repositoryTypes.UpdateUserViewerTourCompletedAt) error
}
