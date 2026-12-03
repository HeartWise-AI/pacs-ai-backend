package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	accessEntity "api-pacs/module/access/domain/entity"
)

type stubSettings struct {
	value accessEntity.TenantAccessSettings
	set   *accessEntity.TenantAccessSettings
}

func (settings *stubSettings) GetTenantAccessSettings(context.Context, string) (accessEntity.TenantAccessSettings, error) {
	return settings.value, nil
}

func (settings *stubSettings) UpdateTenantAccessSettings(_ context.Context, _ string, value accessEntity.TenantAccessSettings) (accessEntity.TenantAccessSettings, error) {
	settings.set = &value
	return value, nil
}

func TestAccessSettingsAreListedWithRolesAndCanBeChanged(t *testing.T) {
	settings := &stubSettings{value: accessEntity.TenantAccessSettings{UsersCanUpload: true}}
	controller := AccessController{Roles: &stubRoles{}, Settings: settings}

	recorder := httptest.NewRecorder()
	controller.ListRoles(recorder, signedIn(httptest.NewRequest(http.MethodGet, "/v1/user/roles", nil), nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	var listed struct {
		Data RoleListResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &listed))
	require.NotNil(t, listed.Data.Settings)
	require.True(t, listed.Data.Settings.UsersCanUpload)

	recorder = httptest.NewRecorder()
	controller.UpdateAccessSettings(recorder, signedIn(httptest.NewRequest(http.MethodPut, "/v1/user/access-settings", strings.NewReader(`{"usersCanUpload":false}`)), nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.NotNil(t, settings.set)
	require.False(t, settings.set.UsersCanUpload)

	recorder = httptest.NewRecorder()
	controller.UpdateAccessSettings(recorder, signedIn(httptest.NewRequest(http.MethodPut, "/v1/user/access-settings", strings.NewReader(`{}`)), nil))
	require.Equal(t, http.StatusBadRequest, recorder.Code, "the switch must be given")
}
