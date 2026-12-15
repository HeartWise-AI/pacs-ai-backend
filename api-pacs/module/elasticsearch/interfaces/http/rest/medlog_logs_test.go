package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/internal/logredact"
	"api-pacs/internal/medlog"
)

type fakeMedLog struct {
	index string
	body  string
	docs  [][]byte
}

func (f *fakeMedLog) SearchRaw(_ context.Context, index string, body []byte) ([][]byte, error) {
	f.index, f.body = index, string(body)
	return f.docs, nil
}

func TestAdminLogsShowTheCallerTenantAIUsageLog(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	study := logredact.Pseudonym("mhi1-ygu02", logredact.KindStudy, "1.2.3.4.5.6")
	document := medlog.Document{
		Timestamp: "2026-12-08T20:55:38.471828Z", SchemaVersion: medlog.SchemaVersion,
		EventID: "4c0df44e-4a82-4808-892b-7ae9110e3922", EventType: medlog.HumanOutput, RunID: "run-1",
		ParentEventID: "1ca158a6-1230-4047-b2c2-57b75acdac02", EventTime: "2026-12-08T20:55:38.471828Z",
		ReceivedTime: "2026-12-08T20:55:44.196247Z", TenantID: "mhi1-ygu02",
		Actor:   medlog.Actor{Type: medlog.Code{System: medlog.SystemActorType, Code: "system"}},
		Model:   &medlog.Model{Name: "DeepCORO-SCAD", Version: "1.1.0"},
		Target:  &medlog.Target{Type: medlog.TargetStudy, ID: study, StudyID: study},
		Status:  &medlog.Code{System: medlog.SystemJobStatus, Code: "completed"},
		Trigger: &medlog.Code{System: medlog.SystemTrigger, Code: "upload-autorun"},
	}
	raw, _ := medlog.Seal(&document, 16, medlog.GenesisHash)
	fake := &fakeMedLog{docs: [][]byte{raw}}
	controller := &ElasticsearchQueryController{MedLog: fake}

	request := httptest.NewRequest(http.MethodGet, "/v1/ecs/logs?index=medlog_events&query=mhi1-ygu02&startDate=2026-12-08&endDate=2026-12-08", nil)
	request = request.WithContext(context.WithValue(request.Context(), iamTypes.TenantIDCtx, "mhi1-ygu02"))
	recorder := httptest.NewRecorder()
	controller.SearchDocumentLogs(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	if fake.index != "medlog-events-mhi1-ygu02" || !strings.Contains(fake.body, `"tenant_id":"mhi1-ygu02"`) {
		t.Fatalf("searched %s with %s", fake.index, fake.body)
	}
	var response struct {
		Data []medlog.Row `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || len(response.Data) != 1 {
		t.Fatalf("response: %s", recorder.Body.String())
	}
	row := response.Data[0]
	if row.Model != "DeepCORO-SCAD" || row.Status != "completed" || row.ChainSeq != 16 || row.StudyID != study || row.Trigger != "upload-autorun" {
		t.Fatalf("row = %+v", row)
	}

	export := httptest.NewRequest(http.MethodGet, "/v1/ecs/logs?index=medlog_events&query=mhi1-ygu02&startDate=2026-12-08&endDate=2026-12-08&export=true", nil)
	export = export.WithContext(context.WithValue(export.Context(), iamTypes.TenantIDCtx, "mhi1-ygu02"))
	recorder = httptest.NewRecorder()
	controller.SearchDocumentLogs(recorder, export)
	if !strings.HasPrefix(recorder.Body.String(), "timestamp,event_type,model,") || !strings.Contains(recorder.Body.String(), "DeepCORO-SCAD") ||
		!strings.Contains(recorder.Body.String(), "upload-autorun") {
		t.Fatalf("csv export: %s", recorder.Body.String())
	}
}
