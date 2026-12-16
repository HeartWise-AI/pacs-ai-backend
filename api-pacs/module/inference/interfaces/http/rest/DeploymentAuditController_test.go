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

type stubAuditHistory struct {
	tenant string
	page   deploymentaudit.HistoryPage
}

func (stub *stubAuditHistory) ListByTenant(_ context.Context, tenantID, _ string, _ int) (deploymentaudit.HistoryPage, error) {
	stub.tenant = tenantID
	return stub.page, nil
}

func TestListDeploymentAuditUsesAuthenticatedTenant(t *testing.T) {
	history := &stubAuditHistory{page: deploymentaudit.HistoryPage{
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
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	data, _ := body["data"].(map[string]any)
	if data["nextCursor"] != "1" {
		t.Fatalf("body = %#v", body)
	}
}
