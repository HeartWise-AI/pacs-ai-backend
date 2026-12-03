package repository

import (
	"context"

	"api-pacs/module/access/domain/entity"
)

// TenantAccessSettingsRepositoryInterface stores the workspace access
// switches. Get answers the defaults for a workspace that never set them.
type TenantAccessSettingsRepositoryInterface interface {
	GetTenantAccessSettings(ctx context.Context, tenantID string) (entity.TenantAccessSettings, error)
	// SetTenantAccessSettings fails with MissingRecord for an unknown tenant.
	SetTenantAccessSettings(ctx context.Context, tenantID string, settings entity.TenantAccessSettings) error
}
