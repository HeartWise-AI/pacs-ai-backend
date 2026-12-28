package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestStudyServiceDispatcherDispatchStudyDecodesAcceptedResponses(t *testing.T) {
	testCases := []struct {
		name           string
		statusCode     int
		alreadyPresent bool
	}{
		{name: "new job", statusCode: http.StatusAccepted, alreadyPresent: false},
		{name: "idempotent duplicate", statusCode: http.StatusOK, alreadyPresent: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			processingRunID := "run-123"
			processingExecutionID := "execution-123"
			var (
				request      serviceTypes.DispatchStudyRequest
				requestErr   error
				responseErr  error
				gotMethod    string
				gotPath      string
				gotAuth      string
				gotRequestID string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				gotRequestID = r.Header.Get("X-Request-ID")
				requestErr = json.NewDecoder(r.Body).Decode(&request)
				w.WriteHeader(testCase.statusCode)
				responseErr = json.NewEncoder(w).Encode(map[string]any{
					"job_id":                  "study-job-123",
					"already_present":         testCase.alreadyPresent,
					"processing_run_id":       processingRunID,
					"processing_execution_id": processingExecutionID,
					"rerun_of":                "study-job-source",
				})
			}))
			defer server.Close()

			dispatcher := &StudyServiceDispatcher{
				StudyServiceBaseURL:     server.URL,
				StudyServiceIngestToken: "ingest-token",
				StudyServiceClient:      server.Client(),
			}

			response, err := dispatcher.DispatchStudy(context.Background(), serviceTypes.DispatchStudyRequest{
				XRequestID:            "request-123",
				ProcessingRunID:       &processingRunID,
				ProcessingExecutionID: &processingExecutionID,
				DispatchIntent:        serviceTypes.DispatchStudyIntentManualReprocess,
				StudyInstanceUID:      "study-123",
				OrthancStudyID:        "orthanc-study-123",
				Modality:              "US",
				ModelName:             "model-one",
			})

			if err != nil {
				t.Fatalf("DispatchStudy returned error: %v", err)
			}
			if requestErr != nil {
				t.Fatalf("decode request: %v", requestErr)
			}
			if responseErr != nil {
				t.Fatalf("encode response: %v", responseErr)
			}
			if gotMethod != http.MethodPost || gotPath != "/ingest/study" {
				t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
			}
			if gotAuth != "Bearer ingest-token" || gotRequestID != "request-123" {
				t.Fatalf("unexpected headers: authorization=%q request_id=%q", gotAuth, gotRequestID)
			}
			if request.ProcessingRunID == nil || *request.ProcessingRunID != processingRunID {
				t.Fatalf("unexpected processing run ID: %#v", request.ProcessingRunID)
			}
			if request.ProcessingExecutionID == nil || *request.ProcessingExecutionID != processingExecutionID {
				t.Fatalf("unexpected processing execution ID: %#v", request.ProcessingExecutionID)
			}
			if request.DispatchIntent != serviceTypes.DispatchStudyIntentManualReprocess {
				t.Fatalf("unexpected dispatch intent: %q", request.DispatchIntent)
			}
			if response.JobID != "study-job-123" || response.AlreadyPresent != testCase.alreadyPresent {
				t.Fatalf("unexpected dispatch response: %#v", response)
			}
			if response.ProcessingRunID == nil || *response.ProcessingRunID != processingRunID {
				t.Fatalf("unexpected response processing run ID: %#v", response.ProcessingRunID)
			}
			if response.ProcessingExecutionID == nil || *response.ProcessingExecutionID != processingExecutionID {
				t.Fatalf("unexpected response processing execution ID: %#v", response.ProcessingExecutionID)
			}
			if response.RerunOf == nil || *response.RerunOf != "study-job-source" {
				t.Fatalf("unexpected response rerun source: %#v", response.RerunOf)
			}
			if response.StatusCode != testCase.statusCode {
				t.Fatalf("unexpected status code: %d", response.StatusCode)
			}
		})
	}
}

func TestStudyServiceDispatcherDispatchStudyOmitsManualFieldsForLegacyAutomaticRequest(t *testing.T) {
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"job_id": "study-job-123", "already_present": false,
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	_, err := dispatcher.DispatchStudy(context.Background(), serviceTypes.DispatchStudyRequest{
		XRequestID: "request-123", StudyInstanceUID: "study-123", OrthancStudyID: "orthanc-study-123",
		Modality: "US", ModelName: "model-one",
	})
	if err != nil {
		t.Fatalf("DispatchStudy returned error: %v", err)
	}
	if _, exists := payload["dispatch_intent"]; exists {
		t.Fatalf("legacy automatic payload unexpectedly included dispatch_intent: %#v", payload)
	}
	if _, exists := payload["processing_execution_id"]; exists {
		t.Fatalf("legacy automatic payload unexpectedly included processing_execution_id: %#v", payload)
	}
}

func TestStudyServiceDispatcherDispatchStudyReturnsTypedRetryableError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	_, err := dispatcher.DispatchStudy(context.Background(), serviceTypes.DispatchStudyRequest{})

	var httpErr *DispatchStudyHTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected DispatchStudyHTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status code: %d", httpErr.StatusCode)
	}
	if httpErr.RetryAfter != 7*time.Second {
		t.Fatalf("unexpected retry delay: %s", httpErr.RetryAfter)
	}
	if !shouldRetryStudyServiceDispatchHTTPError(*httpErr) {
		t.Fatal("expected service-unavailable response to be retryable")
	}
}

func TestStudyServiceDispatcherDispatchStudyReturnsTypedPermanentError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid model", http.StatusBadRequest)
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	_, err := dispatcher.DispatchStudy(context.Background(), serviceTypes.DispatchStudyRequest{})

	var httpErr *DispatchStudyHTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected DispatchStudyHTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("unexpected status code: %d", httpErr.StatusCode)
	}
	if shouldRetryStudyServiceDispatchHTTPError(*httpErr) {
		t.Fatal("expected bad-request response to be permanent")
	}
}

func TestBuildDispatchStudyRequestIncludesProcessingRunID(t *testing.T) {
	orthancStudyID := "orthanc-study-1"
	processingRunID := " run-123 "
	processingExecutionID := " execution-123 "
	dispatcher := &StudyServiceDispatcher{}

	request, err := dispatcher.BuildDispatchStudyRequest(context.Background(), serviceTypes.BuildStudyServiceDispatchRequestInput{
		IngestionJob: entity.InferenceIngestionJob{
			ID: "ingestion-1", TenantID: "tenant-a", ModelName: "model-one", ModelVersion: "1.0", Modalities: []string{"US"},
		},
		Candidate: entity.InferenceIngestionCandidate{
			ID: "candidate-1", TenantID: "tenant-a", IngestionJobID: "ingestion-1", StudyInstanceUID: "study-1",
		},
		OrthancStudyID:        &orthancStudyID,
		ProcessingRunID:       &processingRunID,
		ProcessingExecutionID: &processingExecutionID,
		DispatchIntent:        serviceTypes.DispatchStudyIntentManualReprocess,
	})

	if err != nil {
		t.Fatalf("BuildDispatchStudyRequest returned error: %v", err)
	}
	if request.ProcessingRunID == nil || *request.ProcessingRunID != "run-123" {
		t.Fatalf("unexpected processing run id: %#v", request.ProcessingRunID)
	}
	if request.ProcessingExecutionID == nil || *request.ProcessingExecutionID != "execution-123" {
		t.Fatalf("unexpected processing execution id: %#v", request.ProcessingExecutionID)
	}
	if request.DispatchIntent != serviceTypes.DispatchStudyIntentManualReprocess {
		t.Fatalf("unexpected dispatch intent: %q", request.DispatchIntent)
	}
	if request.Modality != "echocardiogram" {
		t.Fatalf("unexpected canonical modality: %q", request.Modality)
	}
}

func TestDispatchStudyBodyCarriesSelectedSeriesOnlyWhenProvided(t *testing.T) {
	orthancStudyID := "orthanc-study-1"
	for _, testCase := range []struct {
		name     string
		selected []string
	}{
		{name: "viewer selection", selected: []string{"1.2.3.20", "1.2.3.10"}},
		{name: "no selection"},
		{name: "empty selection", selected: []string{}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var payload map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request: %v", err)
				}
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": "study-job-123", "already_present": false})
			}))
			defer server.Close()
			dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}

			request, err := dispatcher.BuildDispatchStudyRequest(context.Background(), serviceTypes.BuildStudyServiceDispatchRequestInput{
				IngestionJob: entity.InferenceIngestionJob{
					ID: "ingestion-1", TenantID: "tenant-a", ModelName: "model-one", ModelVersion: "1.0", Modalities: []string{"XA"},
				},
				Candidate: entity.InferenceIngestionCandidate{
					ID: "candidate-1", TenantID: "tenant-a", IngestionJobID: "ingestion-1", StudyInstanceUID: "study-1",
				},
				OrthancStudyID:     &orthancStudyID,
				SeriesInstanceUIDs: testCase.selected,
			})
			if err != nil {
				t.Fatalf("BuildDispatchStudyRequest returned error: %v", err)
			}
			if _, err := dispatcher.DispatchStudy(context.Background(), request); err != nil {
				t.Fatalf("DispatchStudy returned error: %v", err)
			}

			got, exists := payload["series_instance_uids"]
			if len(testCase.selected) == 0 {
				if exists {
					t.Fatalf("dispatch without a selection included series_instance_uids: %#v", payload)
				}
				return
			}
			want := []any{"1.2.3.20", "1.2.3.10"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected series_instance_uids: got %#v want %#v", got, want)
			}
		})
	}
}

func TestResolveDispatchModalityReturnsCanonicalStudyServiceValue(t *testing.T) {
	modalitiesInStudy := "XA\\SR"
	modality, err := resolveDispatchModality(
		entity.InferenceIngestionJob{Modalities: []string{"XA"}},
		entity.InferenceIngestionCandidate{ModalitiesInStudy: &modalitiesInStudy},
	)

	if err != nil {
		t.Fatalf("resolveDispatchModality returned error: %v", err)
	}
	if modality != "angiogram" {
		t.Fatalf("unexpected canonical modality: %q", modality)
	}
}

func TestStudyServiceDispatcherGetJobsByCandidate(t *testing.T) {
	t.Helper()

	var (
		gotAuthorization string
		gotTenantID      string
		gotRequestID     string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		gotTenantID = r.Header.Get("X-Tenant-ID")
		gotRequestID = r.Header.Get("X-Request-ID")

		if r.URL.Path != "/jobs/by-candidate/candidate-123" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}

		if err := json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{
				{
					"job_id":             "job-123",
					"study_instance_uid": "1.2.3.4",
					"tenant_id":          "tenant-123",
					"candidate_id":       "candidate-123",
					"processing_run_id":  "run-123",
					"modality":           "echocardiogram",
					"model_name":         "PanEcho",
					"model_version":      "1.0.0",
					"status":             "completed",
				},
			},
			"page":      1,
			"page_size": 250,
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{
		StudyServiceBaseURL:       server.URL,
		StudyServiceOperatorToken: "operator-token",
		StudyServiceClient:        server.Client(),
	}

	jobs, err := dispatcher.GetJobsByCandidate(context.Background(), "tenant-123", "candidate-123")
	if err != nil {
		t.Fatalf("GetJobsByCandidate returned error: %v", err)
	}

	if gotAuthorization != "Bearer operator-token" {
		t.Fatalf("unexpected authorization header: %q", gotAuthorization)
	}
	if gotTenantID != "tenant-123" {
		t.Fatalf("unexpected tenant header: %q", gotTenantID)
	}
	if gotRequestID == "" {
		t.Fatalf("expected X-Request-ID header to be set")
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}
	if jobs[0].JobID != "job-123" {
		t.Fatalf("unexpected job id: %q", jobs[0].JobID)
	}
	if jobs[0].Status != "completed" {
		t.Fatalf("unexpected job status: %q", jobs[0].Status)
	}
	if jobs[0].ProcessingRunID == nil || *jobs[0].ProcessingRunID != "run-123" {
		t.Fatalf("unexpected processing run id: %#v", jobs[0].ProcessingRunID)
	}
}

func TestStudyServiceDispatcherGetJobByID(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		if r.URL.Path != "/jobs/python-job-123" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"job_id":             "python-job-123",
			"study_instance_uid": "1.2.3",
			"tenant_id":          "tenant-a",
			"candidate_id":       "candidate-1",
			"processing_run_id":  "run-1",
			"model_name":         "EchoPrime",
			"status":             "running",
			"result_json":        map[string]any{"must_be_discarded": true},
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{
		StudyServiceBaseURL:       server.URL,
		StudyServiceOperatorToken: "operator-token",
		StudyServiceClient:        server.Client(),
	}
	job, found, err := dispatcher.GetJobByID(context.Background(), "tenant-a", "python-job-123")

	if err != nil {
		t.Fatalf("GetJobByID returned error: %v", err)
	}
	if !found {
		t.Fatal("expected job to be found")
	}
	if job.JobID != "python-job-123" || job.ProcessingRunID == nil || *job.ProcessingRunID != "run-1" {
		t.Fatalf("unexpected job: %#v", job)
	}
	if gotHeaders.Get("Authorization") != "Bearer operator-token" {
		t.Fatalf("unexpected authorization header: %q", gotHeaders.Get("Authorization"))
	}
	if gotHeaders.Get("X-Tenant-ID") != "tenant-a" {
		t.Fatalf("unexpected tenant header: %q", gotHeaders.Get("X-Tenant-ID"))
	}
	if gotHeaders.Get("X-Request-ID") == "" {
		t.Fatal("expected X-Request-ID header")
	}
}

func TestStudyServiceDispatcherGetJobResultByIDDecodesOpaqueResultOnlyOnDemand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id":             "python-job-123",
			"study_instance_uid": "1.2.3",
			"status":             "completed",
			"result_json":        map[string]any{"score": 24.5},
		})
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	job, found, err := dispatcher.GetJobResultByID(context.Background(), "tenant-a", "python-job-123")

	if err != nil || !found {
		t.Fatalf("GetJobResultByID returned found=%t error=%v", found, err)
	}
	if string(job.ResultJSON) != `{"score":24.5}` {
		t.Fatalf("unexpected opaque result JSON: %s", job.ResultJSON)
	}
}

func TestStudyServiceDispatcherGetJobByIDDoesNotRetainUpstreamErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"detail":"patient-sensitive upstream failure"}`))
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{
		StudyServiceBaseURL: server.URL,
		StudyServiceClient:  server.Client(),
	}
	_, _, err := dispatcher.GetJobResultByID(context.Background(), "tenant-a", "python-job-123")

	var lookupError *StudyServiceLookupHTTPError
	if !errors.As(err, &lookupError) {
		t.Fatalf("expected safe lookup error, got %T: %v", err, err)
	}
	if lookupError.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status: %d", lookupError.StatusCode)
	}
	if strings.Contains(err.Error(), "patient-sensitive") {
		t.Fatalf("upstream response body leaked into error: %v", err)
	}
}

func TestStudyServiceDispatcherGetJobByIDTreatsNotFoundAsExpected(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{
		StudyServiceBaseURL: server.URL,
		StudyServiceClient:  server.Client(),
	}
	job, found, err := dispatcher.GetJobByID(context.Background(), "tenant-a", "missing-job")

	if err != nil {
		t.Fatalf("GetJobByID returned error: %v", err)
	}
	if found {
		t.Fatalf("expected missing job, got %#v", job)
	}
}

func TestStudyServiceDispatcherGetJobsByProcessingRun(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jobs/by-processing-run/run-123" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("X-Tenant-ID") != "tenant-a" {
			t.Fatalf("unexpected tenant: %q", r.Header.Get("X-Tenant-ID"))
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{{
				"job_id": "job-1", "processing_run_id": "run-123", "candidate_id": "candidate-1",
				"processing_execution_id": "execution-123", "model_name": "EchoPrime", "status": "running",
			}},
			"page": 1, "page_size": 250,
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	jobs, err := dispatcher.GetJobsByProcessingRun(context.Background(), "tenant-a", "run-123")

	if err != nil {
		t.Fatalf("GetJobsByProcessingRun returned error: %v", err)
	}
	if len(jobs) != 1 || jobs[0].JobID != "job-1" {
		t.Fatalf("unexpected jobs: %#v", jobs)
	}
	if jobs[0].ProcessingExecutionID == nil || *jobs[0].ProcessingExecutionID != "execution-123" {
		t.Fatalf("unexpected processing execution ID: %#v", jobs[0].ProcessingExecutionID)
	}
}

func TestStudyServiceDispatcherGetJobsByProcessingRunTreatsNotFoundAsFallback(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}

	jobs, err := dispatcher.GetJobsByProcessingRun(context.Background(), "tenant-a", "run-123")

	if err != nil {
		t.Fatalf("GetJobsByProcessingRun returned error: %v", err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected empty fallback result, got %#v", jobs)
	}
}

func TestStudyServiceDispatcherGetCallbackDeadLetters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jobs/callbacks/dead-letters" || r.URL.Query().Get("limit") != "250" {
			t.Fatalf("unexpected URL: %s", r.URL.String())
		}
		if r.Header.Get("X-Tenant-ID") != "tenant-a" {
			t.Fatalf("unexpected tenant: %q", r.Header.Get("X-Tenant-ID"))
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"dead_letters": []map[string]any{{
				"dead_letter_id": "dead-letter-1",
				"job_id":         "job-1",
				"candidate_id":   "candidate-1",
				"job_status":     "running",
				"payload_json": map[string]any{
					"candidate_id": "candidate-1", "processing_run_id": "run-1", "model_name": "EchoPrime",
				},
				"attempts": 3, "last_error": "connection refused",
			}},
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	deadLetters, err := dispatcher.GetCallbackDeadLetters(context.Background(), "tenant-a")

	if err != nil {
		t.Fatalf("GetCallbackDeadLetters returned error: %v", err)
	}
	if len(deadLetters) != 1 || deadLetters[0].Payload.ProcessingRunID != "run-1" {
		t.Fatalf("unexpected dead letters: %#v", deadLetters)
	}
}

func TestStudyServiceDispatcherGetCallbackDeadLettersTreatsNotFoundAsFallback(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}

	deadLetters, err := dispatcher.GetCallbackDeadLetters(context.Background(), "tenant-a")

	if err != nil {
		t.Fatalf("GetCallbackDeadLetters returned error: %v", err)
	}
	if len(deadLetters) != 0 {
		t.Fatalf("expected empty fallback result, got %#v", deadLetters)
	}
}

func TestStudyServiceDispatcherGetLatestStudyResultsSendsTenantAndOperatorToken(t *testing.T) {
	var gotPath, gotQuery, gotTenant, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.EscapedPath(), r.URL.RawQuery
		gotTenant, gotAuth = r.Header.Get("X-Tenant-ID"), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"studyInstanceUID":"1.2.3","results":[{"jobId":"job-1","modelName":"DeepCORO-JEPA","modelVersion":"1.2.0","modality":"angiogram","status":"completed","completedAt":"2026-11-13T10:00:00Z","processingRunId":null,"processingExecutionId":null,"selectedViews":[{"sopInstanceUID":"1","seriesInstanceUID":null}],"dispatchSeriesInstanceUIDs":["1.2.3.4"]},{"jobId":"job-2","modelName":"CathEF","modality":"angiogram","status":"completed","dispatchSeriesInstanceUIDs":null},{"jobId":"job-3","modelName":"Old","modality":"angiogram","status":"completed"}]}`))
	}))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceOperatorToken: "operator", StudyServiceClient: server.Client()}

	results, found, err := dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "angiogram", "", "")

	if err != nil || !found {
		t.Fatalf("unexpected err=%v found=%t", err, found)
	}
	if gotPath != "/jobs/by-study/1.2.3/latest-results" || gotQuery != "modality=angiogram" || gotTenant != "tenant-a" || gotAuth != "Bearer operator" {
		t.Fatalf("unexpected request path=%q query=%q tenant=%q auth=%q", gotPath, gotQuery, gotTenant, gotAuth)
	}
	if len(results.Results) != 3 || results.Results[0].Modality != "angiogram" || !strings.Contains(string(results.Results[0].SelectedViews), `"seriesInstanceUID":null`) {
		t.Fatalf("unexpected results %+v", results)
	}
	// A list, an explicit null and an absent field stay distinguishable.
	if got := []string{
		string(results.Results[0].DispatchSeriesInstanceUIDs),
		string(results.Results[1].DispatchSeriesInstanceUIDs),
		string(results.Results[2].DispatchSeriesInstanceUIDs),
	}; got[0] != `["1.2.3.4"]` || got[1] != "null" || got[2] != "" {
		t.Fatalf("unexpected dispatch series %q", got)
	}
}

func TestStudyServiceDispatcherGetLatestStudyResultsHandlesAbsenceAndFailures(t *testing.T) {
	status := http.StatusNotFound
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}

	if _, found, err := dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "", "", ""); err != nil || found {
		t.Fatalf("404 must mean endpoint absent, got found=%t err=%v", found, err)
	}
	status = http.StatusBadGateway
	if _, _, err := dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "", "", ""); err == nil {
		t.Fatal("upstream failure accepted")
	}
	if _, _, err := dispatcher.GetLatestStudyResults(context.Background(), " ", "1.2.3", "", "", ""); err == nil {
		t.Fatal("missing tenant accepted")
	}
}
