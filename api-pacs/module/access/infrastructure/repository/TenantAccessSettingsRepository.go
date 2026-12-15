package repository

import (
	"context"
	"errors"
	"log"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/domain/entity"
)

const (
	tenantsCollection   = "tenants"
	usersCanUploadField = "users_can_upload"
)

// GetTenantAccessSettings reads tenants/{id}.users_can_upload (missing: on).
func (repository *RoleRepository) GetTenantAccessSettings(ctx context.Context, tenantID string) (entity.TenantAccessSettings, error) {
	settings := entity.DefaultTenantAccessSettings()
	if tenantID == "" {
		return settings, errors.New(apiError.MissingRecord)
	}
	client, err := repository.client(ctx)
	if err != nil {
		return settings, err
	}
	snapshot, err := client.Collection(tenantsCollection).Doc(tenantID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return settings, nil
		}
		log.Println(err)
		return settings, errors.New(apiError.FirestoreError)
	}
	if value, err := snapshot.DataAt(usersCanUploadField); err == nil {
		if on, ok := value.(bool); ok {
			settings.UsersCanUpload = on
		}
	}
	return settings, nil
}

// SetTenantAccessSettings writes the switches on an existing tenant document.
func (repository *RoleRepository) SetTenantAccessSettings(ctx context.Context, tenantID string, settings entity.TenantAccessSettings) error {
	if tenantID == "" {
		return errors.New(apiError.MissingRecord)
	}
	client, err := repository.client(ctx)
	if err != nil {
		return err
	}
	_, err = client.Collection(tenantsCollection).Doc(tenantID).Update(ctx, []firestore.Update{
		{Path: usersCanUploadField, Value: settings.UsersCanUpload},
		{Path: "updated_at", Value: int(time.Now().Unix())},
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return errors.New(apiError.MissingRecord)
		}
		log.Println(err)
		return errors.New(apiError.FirestoreError)
	}
	return nil
}
