package rest

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
)

// DeploymentAuditHistory lists sealed deployment audit documents for one tenant.
type DeploymentAuditHistory interface {
	ListByTenant(ctx context.Context, tenantID, cursor string, limit int) (deploymentaudit.HistoryPage, error)
}

// DeploymentAuditController serves tenant-authorized deployment audit history.
type DeploymentAuditController struct {
	History DeploymentAuditHistory
}

// ListDeploymentAudit returns a paged history for the authenticated tenant.
func (controller *DeploymentAuditController) ListDeploymentAudit(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	if tenantID == "" || controller.History == nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Deployment audit history is unavailable.", ErrorCode: apiError.InferenceDeploymentAuditUnavailable,
		}
		response.JSON(w)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = deploymentaudit.BoundHistoryLimit(limit)
	page, err := controller.History.ListByTenant(r.Context(), tenantID, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		if errors.Is(err, deploymentaudit.ErrInvalidCursor) {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusBadRequest, Success: false,
				Message: "Invalid deployment audit history cursor.", ErrorCode: apiError.InvalidPayload,
			}
			response.JSON(w)
			return
		}
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Deployment audit history is temporarily unavailable.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
		return
	}
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusOK, Success: true, Message: "Successfully retrieved deployment audit history.",
		Data: map[string]any{
			"events":     page.Events,
			"nextCursor": page.NextCursor,
		},
	}
	response.JSON(w)
}
