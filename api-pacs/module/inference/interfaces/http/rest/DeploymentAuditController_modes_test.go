package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/internal/deploymentaudit"
)

type modeHistoryStub struct {
	a5     deploymentaudit.HistoryPage
	medlog deploymentaudit.HistoryPage
	active bool
}

func (s *modeHistoryStub) ListByTenant(_ context.Context, tenantID, _ string, _ int) (deploymentaudit.HistoryPage, error) {
	if tenantID != "tenant-a" {
		return deploymentaudit.HistoryPage{Events: nil}, nil
	}
	if s.active {
		return s.medlog, nil
	}
	return s.a5, nil
}

func TestListDeploymentAuditBothModesAndTenantIsolation(t *testing.T) {
	history := &modeHistoryStub{
		a5: deploymentaudit.HistoryPage{Events: []deploymentaudit.Document{{
			EventID: "11111111-1111-4111-8111-111111111111", TenantID: "tenant-a",
			OperationID: "a5-op", Kind: deploymentaudit.KindTransition,
			OccurredAt: time.Unix(1700000000, 0).UTC(),
			Attribution: deploymentaudit.Attribution{Origin: deploymentaudit.OriginAuthenticated},
		}}},
		medlog: deploymentaudit.HistoryPage{Events: []deploymentaudit.Document{{
			EventID: "22222222-2222-4222-8222-222222222222", TenantID: "tenant-a",
			OperationID: "med-op", Kind: deploymentaudit.KindTransition,
			OccurredAt: time.Unix(1700000100, 0).UTC(),
			Attribution: deploymentaudit.Attribution{Origin: deploymentaudit.OriginAuthenticated},
		}}},
	}
	controller := &DeploymentAuditController{History: history}

	req := httptest.NewRequest(http.MethodGet, "/model/deployment-audit", nil)
	req = req.WithContext(context.WithValue(req.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	rec := httptest.NewRecorder()
	controller.ListDeploymentAudit(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	data := body["data"].(map[string]any)
	events := data["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events=%v", events)
	}
	if events[0].(map[string]any)["operationId"] != "a5-op" {
		t.Fatalf("expected a5 mode, got %#v", events[0])
	}

	history.active = true
	req = httptest.NewRequest(http.MethodGet, "/model/deployment-audit", nil)
	req = req.WithContext(context.WithValue(req.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	rec = httptest.NewRecorder()
	controller.ListDeploymentAudit(rec, req)
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	events = body["data"].(map[string]any)["events"].([]any)
	if events[0].(map[string]any)["operationId"] != "med-op" {
		t.Fatalf("expected medlog mode, got %#v", events[0])
	}

	req = httptest.NewRequest(http.MethodGet, "/model/deployment-audit", nil)
	req = req.WithContext(context.WithValue(req.Context(), iamTypes.TenantIDCtx, "tenant-b"))
	rec = httptest.NewRecorder()
	controller.ListDeploymentAudit(rec, req)
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	rawEvents := body["data"].(map[string]any)["events"]
	if rawEvents == nil {
		return
	}
	events = rawEvents.([]any)
	if len(events) != 0 {
		t.Fatalf("wrong-tenant leak: %#v", events)
	}
}

func TestListDeploymentAuditUnavailableWithoutHistory(t *testing.T) {
	controller := &DeploymentAuditController{}
	req := httptest.NewRequest(http.MethodGet, "/model/deployment-audit", nil)
	req = req.WithContext(context.WithValue(req.Context(), iamTypes.TenantIDCtx, "tenant-a"))
	rec := httptest.NewRecorder()
	controller.ListDeploymentAudit(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d", rec.Code)
	}
}
