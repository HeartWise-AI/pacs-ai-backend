package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/domain/entity"
	domainRepository "api-pacs/module/access/domain/repository"
	iamEntity "api-pacs/module/iam/domain/entity"
)

type fakeSettings struct {
	values map[string]entity.TenantAccessSettings
	fail   bool
	reads  int
}

func (settings *fakeSettings) GetTenantAccessSettings(_ context.Context, tenantID string) (entity.TenantAccessSettings, error) {
	settings.reads++
	if settings.fail {
		return entity.TenantAccessSettings{}, errors.New(apiError.FirestoreError)
	}
	if value, ok := settings.values[tenantID]; ok {
		return value, nil
	}
	return entity.DefaultTenantAccessSettings(), nil
}

func (settings *fakeSettings) SetTenantAccessSettings(_ context.Context, tenantID string, value entity.TenantAccessSettings) error {
	if tenantID == "missing" {
		return errors.New(apiError.MissingRecord)
	}
	settings.values[tenantID] = value
	return nil
}

func TestUsersCanUploadByDefaultAndTheWorkspaceCanTurnItOff(t *testing.T) {
	repository := newFakeRepository()
	repository.users["u1"] = domainRepository.UserRoleAssignment{UserID: "u1", TenantID: "t1", Role: iamEntity.UserRole}
	settings := &fakeSettings{values: map[string]entity.TenantAccessSettings{}}
	service := &AccessService{Repository: repository, Settings: settings}
	ctx := context.Background()

	access, err := service.Resolve(ctx, "t1", "u1", iamEntity.UserRole)
	require.NoError(t, err)
	require.True(t, access.Has(entity.PermStudiesUpload), "a workspace that never set it lets users upload")
	require.False(t, access.Has(entity.PermUploadsViewAll), "users still see only their own uploads")

	updated, err := service.UpdateTenantAccessSettings(ctx, "t1", entity.TenantAccessSettings{UsersCanUpload: false})
	require.NoError(t, err)
	require.False(t, updated.UsersCanUpload)
	access, err = service.Resolve(ctx, "t1", "u1", iamEntity.UserRole)
	require.NoError(t, err)
	require.False(t, access.Has(entity.PermStudiesUpload), "the change applies at once (cache dropped)")

	_, err = service.UpdateTenantAccessSettings(ctx, "missing", entity.TenantAccessSettings{UsersCanUpload: true})
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestUploadSettingNeverNarrowsACustomRoleAndFailsClosed(t *testing.T) {
	repository := newFakeRepository()
	repository.roles["r1"] = entity.CustomRole{ID: "r1", TenantID: "t1", Name: "Uploader", Permissions: []string{entity.PermStudiesUpload}, AllModels: true}
	repository.users["u1"] = domainRepository.UserRoleAssignment{UserID: "u1", TenantID: "t1", Role: iamEntity.UserRole, CustomRoleID: "r1"}
	settings := &fakeSettings{values: map[string]entity.TenantAccessSettings{"t1": {UsersCanUpload: false}}}
	service := &AccessService{Repository: repository, Settings: settings}

	access, err := service.Resolve(context.Background(), "t1", "u1", iamEntity.UserRole)
	require.NoError(t, err)
	require.True(t, access.Has(entity.PermStudiesUpload), "the Uploader role keeps uploading when the workspace switch is off")

	settings.fail = true
	service.InvalidateTenant("t1")
	_, err = service.Resolve(context.Background(), "t1", "u1", iamEntity.UserRole)
	require.EqualError(t, err, apiError.AccessUnavailable)
}
