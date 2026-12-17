package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/internal/deploymentaudit"
)

type capturingAuditHistory struct {
	tenant string
	limit  int
	page   deploymentaudit.HistoryPage
	err    error
}

func (stub *capturingAuditHistory) ListByTenant(_ context.Context, tenantID, _ string, limit int) (deploymentaudit.HistoryPage, error) {
	stub.tenant = tenantID
	stub.limit = limit
	return stub.page, stub.err
}

func TestListDeploymentAuditUsesAuthenticatedTenant(t *testing.T) {
	history := &capturingAuditHistory{page: deploymentaudit.HistoryPage{
		Events: []deploymentaudit.Document{{
			EventID: "11111111-1111-4111-8111-111111111111", TenantID: "tenant-a",
			OperationID: "operation-1", Kind: deploymentaudit.KindTransition,
			OccurredAt:  time.Unix(1700000000, 0).UTC(),
			Attribution: deploymentaudit.Attribution{Origin: deploymentaudit.OriginAuthenticated},
		}},
		NextCursor: "1",
	}}
	controller := &DeploymentAuditController{History: history}
	request := httptest.NewRequest(http.MethodGet, "/model/deployment-audit?limit=10", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.ListDeploymentAudit(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if history.tenant != "tenant-a" {
		t.Fatalf("tenant = %s", history.tenant)
	}
	if history.limit != 10 {
		t.Fatalf("limit = %d", history.limit)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	data, _ := body["data"].(map[string]any)
	if data["nextCursor"] != "1" {
		t.Fatalf("body = %#v", body)
	}
}

func TestListDeploymentAuditBoundsLimit(t *testing.T) {
	history := &capturingAuditHistory{}
	controller := &DeploymentAuditController{History: history}
	request := httptest.NewRequest(http.MethodGet, "/model/deployment-audit?limit=9999", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.ListDeploymentAudit(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if history.limit != 200 {
		t.Fatalf("limit = %d", history.limit)
	}
}

func TestListDeploymentAuditBadCursorIsBadRequest(t *testing.T) {
	history := &capturingAuditHistory{err: deploymentaudit.ErrInvalidCursor}
	controller := &DeploymentAuditController{History: history}
	request := httptest.NewRequest(http.MethodGet, "/model/deployment-audit?cursor=bad", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.ListDeploymentAudit(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestListDeploymentAuditStoreErrorIsUnavailable(t *testing.T) {
	history := &capturingAuditHistory{err: errors.New("database down")}
	controller := &DeploymentAuditController{History: history}
	request := httptest.NewRequest(http.MethodGet, "/model/deployment-audit", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	recorder := httptest.NewRecorder()
	controller.ListDeploymentAudit(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", recorder.Code)
	}
}
