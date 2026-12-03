package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

type fakeModalityChanger struct {
	err     error
	called  bool
	viewAll bool
	study   string
	value   string
}

func (fake *fakeModalityChanger) ChangeModality(_ context.Context, _, _ string, viewAll bool, study, modality string) error {
	fake.called, fake.viewAll, fake.study, fake.value = true, viewAll, study, modality
	return fake.err
}

func modalityRequest(body string, access accessEntity.Access) *http.Request {
	request := httptest.NewRequest(http.MethodPut, "/v1/uploads/1.2.3/modality", strings.NewReader(body))
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("studyInstanceUID", "1.2.3")
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	ctx = context.WithValue(ctx, iamTypes.TenantIDCtx, "tenant-a")
	ctx = context.WithValue(ctx, iamTypes.UserIDCtx, "user-1")
	return request.WithContext(accessctx.WithAccess(ctx, access))
}

func TestChangeUploadModality(t *testing.T) {
	admin := accessEntity.ForRole(iamEntity.AdminRole, nil)
	user := accessEntity.ForRole(iamEntity.UserRole, nil)
	cases := []struct {
		name       string
		access     accessEntity.Access
		body       string
		err        error
		wantStatus int
		wantCalled bool
	}{
		{name: "changed", access: admin, body: `{"modality":"US"}`, wantStatus: http.StatusOK, wantCalled: true},
		{name: "no upload permission", access: user, body: `{"modality":"US"}`, wantStatus: http.StatusForbidden},
		{name: "bad body", access: admin, body: `{`, wantStatus: http.StatusBadRequest},
		{name: "unknown type", access: admin, body: `{"modality":"PT"}`, err: orthancService.ErrUploadModalityInvalid, wantStatus: http.StatusBadRequest, wantCalled: true},
		{name: "not the caller's upload", access: admin, body: `{"modality":"US"}`, err: orthancService.ErrUploadNotFound, wantStatus: http.StatusNotFound, wantCalled: true},
		{name: "study holds more", access: admin, body: `{"modality":"US"}`, err: orthancService.ErrUploadNotChangeable, wantStatus: http.StatusConflict, wantCalled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changer := &fakeModalityChanger{err: tc.err}
			controller := OrthancUploadController{Modality: changer}
			recorder := httptest.NewRecorder()
			controller.ChangeUploadModality(recorder, modalityRequest(tc.body, tc.access))
			require.Equal(t, tc.wantStatus, recorder.Code)
			require.Equal(t, tc.wantCalled, changer.called)
			if tc.wantCalled {
				require.Equal(t, "1.2.3", changer.study)
				require.True(t, changer.viewAll, "admins see every upload")
			}
			var body map[string]interface{}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		})
	}
}
