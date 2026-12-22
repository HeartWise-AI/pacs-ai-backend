package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/user/application"
	serviceTypes "api-pacs/module/user/infrastructure/service/types"
)

type refusingResend struct {
	application.UserCommandServiceInterface
	code string
}

func (service refusingResend) ResendTenantUserEmailInvite(context.Context, serviceTypes.ResendTenantUserEmailInvite) error {
	return errors.New(service.code)
}

func TestResendToAMemberAnswersConflict(t *testing.T) {
	controller := UserCommandController{UserCommandServiceInterface: refusingResend{code: apiError.DuplicateRecord}}
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"id": "invite"}`))
	recorder := httptest.NewRecorder()
	controller.ResendTenantEmailInvite(recorder, request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a")))
	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), apiError.DuplicateRecord)
}
