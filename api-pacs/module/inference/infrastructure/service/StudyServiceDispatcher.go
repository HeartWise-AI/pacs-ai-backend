package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

var (
	errStudyServiceBaseURLMissing   = errors.New("study-service base URL is not configured")
	errLocalOrthancStudyNotFound    = errors.New("study not found in local Orthanc")
	errDispatchModalityUndetermined = errors.New("cannot determine dispatch modality for ingestion candidate")
)

// DispatchStudyHTTPError represents a non-2xx response from study-service ingest.
type DispatchStudyHTTPError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

// StudyServiceLookupHTTPError describes an operator lookup failure without
// retaining the upstream response body, which may contain sensitive data.
type StudyServiceLookupHTTPError struct {
	StatusCode int
}

func (err *StudyServiceLookupHTTPError) Error() string {
	return fmt.Sprintf("study-service lookup failed with status %d", err.StatusCode)
}

func (err *DispatchStudyHTTPError) Error() string {
	body := strings.TrimSpace(err.Body)
	if body == "" {
		return fmt.Sprintf("study-service dispatch failed with status %d", err.StatusCode)
	}

	return fmt.Sprintf("study-service dispatch failed with status %d: %s", err.StatusCode, body)
}

// StudyServiceDispatcher builds and emits explicit study-service ingest requests.
type StudyServiceDispatcher struct {
	DeploymentResolver interface {
		ResolveDispatchDeployment(context.Context, entity.InferenceIngestionJob) (*entity.ActiveDeployment, error)
	}
	StudyServiceBaseURL       string
	StudyServiceIngestToken   string
	StudyServiceOperatorToken string
	StudyServiceClient        *http.Client
	orthancAPITypes.OrthancAPIInterface
}

// BuildDispatchStudyRequest resolves the explicit study-service ingest payload for one candidate/job pair.
func (service *StudyServiceDispatcher) BuildDispatchStudyRequest(ctx context.Context, data serviceTypes.BuildStudyServiceDispatchRequestInput) (serviceTypes.DispatchStudyRequest, error) {
	orthancStudyID := trimmedPointerValue(data.OrthancStudyID)
	if orthancStudyID == "" {
		var err error
		orthancStudyID, err = service.resolveLocalOrthancStudyID(ctx, data.Candidate.StudyInstanceUID)
		if err != nil {
			return serviceTypes.DispatchStudyRequest{}, err
		}
	}

	modality, err := resolveDispatchModality(data.IngestionJob, data.Candidate)
	if err != nil {
		return serviceTypes.DispatchStudyRequest{}, err
	}

	requestID := trimmedPointerValue(data.RequestID)
	if requestID == "" {
		requestID = strings.TrimSpace(data.Candidate.ID)
	}
	if requestID == "" {
		requestID = generateID()
	}

	tenantID := nonEmptyStringPointer(
		strings.TrimSpace(data.Candidate.TenantID),
		strings.TrimSpace(data.IngestionJob.TenantID),
	)
	ingestionJobID := nonEmptyStringPointer(
		strings.TrimSpace(data.Candidate.IngestionJobID),
		strings.TrimSpace(data.IngestionJob.ID),
	)

	var deployment *entity.ActiveDeployment
	if service.DeploymentResolver != nil {
		deployment, err = service.DeploymentResolver.ResolveDispatchDeployment(ctx, data.IngestionJob)
		if err != nil {
			return serviceTypes.DispatchStudyRequest{}, err
		}
	}
	return serviceTypes.DispatchStudyRequest{
		Deployment:            deployment,
		XRequestID:            requestID,
		TenantID:              tenantID,
		IngestionJobID:        ingestionJobID,
		CandidateID:           nonEmptyStringPointer(strings.TrimSpace(data.Candidate.ID)),
		RetrievalAttemptID:    trimmedPointer(data.RetrievalAttemptID),
		ProcessingRunID:       trimmedPointer(data.ProcessingRunID),
		ProcessingExecutionID: trimmedPointer(data.ProcessingExecutionID),
		DispatchIntent:        data.DispatchIntent,
		StudyInstanceUID:      strings.TrimSpace(data.Candidate.StudyInstanceUID),
		OrthancStudyID:        orthancStudyID,
		Modality:              modality,
		ModelName:             strings.TrimSpace(data.IngestionJob.ModelName),
		ModelVersion:          strings.TrimSpace(data.IngestionJob.ModelVersion),
		SeriesInstanceUIDs:    append([]string(nil), data.SeriesInstanceUIDs...),
		DeclaredRunPhase:      serviceTypes.DeclaredRunPhase{RunPhase: strings.TrimSpace(data.RunPhase)},
		PartialExam:           data.PartialExam,
		ExamCoverage:          examCoverageWire(data.ExamCoverage),
	}, nil
}

// DispatchStudy sends a POST /ingest/study request to study-service.
func (service *StudyServiceDispatcher) DispatchStudy(ctx context.Context, data serviceTypes.DispatchStudyRequest) (serviceTypes.DispatchStudyResponse, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return serviceTypes.DispatchStudyResponse{}, errStudyServiceBaseURLMissing
	}

	var requestBuffer bytes.Buffer
	if err := json.NewEncoder(&requestBuffer).Encode(data); err != nil {
		return serviceTypes.DispatchStudyResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/ingest/study", baseURL), &requestBuffer)
	if err != nil {
		return serviceTypes.DispatchStudyResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", data.XRequestID)
	service.applyBearerToken(req, service.StudyServiceIngestToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return serviceTypes.DispatchStudyResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return serviceTypes.DispatchStudyResponse{}, readErr
		}
		return serviceTypes.DispatchStudyResponse{}, &DispatchStudyHTTPError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After")),
		}
	}

	var response serviceTypes.DispatchStudyResponse
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return serviceTypes.DispatchStudyResponse{}, err
	}
	response.StatusCode = resp.StatusCode

	return response, nil
}

// GetJobByID fetches one exact tenant-scoped job. A missing job is an expected
// reconciliation result rather than a transport failure.
func (service *StudyServiceDispatcher) GetJobByID(
	ctx context.Context,
	tenantID, jobID string,
) (serviceTypes.StudyServiceJob, bool, error) {
	return getStudyServiceJobByID[serviceTypes.StudyServiceJob](service, ctx, tenantID, jobID)
}

// GetJobResultByID fetches one exact job including result_json only for the
// explicit lazy result flow.
func (service *StudyServiceDispatcher) GetJobResultByID(
	ctx context.Context,
	tenantID, jobID string,
) (serviceTypes.StudyServiceJobResult, bool, error) {
	return getStudyServiceJobByID[serviceTypes.StudyServiceJobResult](service, ctx, tenantID, jobID)
}

func getStudyServiceJobByID[T any](
	service *StudyServiceDispatcher,
	ctx context.Context,
	tenantID, jobID string,
) (T, bool, error) {
	var empty T
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return empty, false, errStudyServiceBaseURLMissing
	}

	requestID := generateID()
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		fmt.Sprintf("%s/jobs/%s", baseURL, url.PathEscape(strings.TrimSpace(jobID))),
		nil,
	)
	if err != nil {
		return empty, false, err
	}
	req.Header.Set("X-Request-ID", requestID)
	req.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return empty, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return empty, false, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return empty, false, &StudyServiceLookupHTTPError{StatusCode: resp.StatusCode}
	}

	var job T
	if err := json.NewDecoder(io.LimitReader(resp.Body, studyServiceJobMaxBytes)).Decode(&job); err != nil {
		return empty, false, err
	}
	return job, true, nil
}

// GetLatestStudyResults fetches the latest completed job per (model, modality)
// for one study, and per procedure phase with phase "all". X-Tenant-ID is always sent: without it study-service returns
// only tenant-less jobs. The operator token is used, never a user credential.
// A non-empty phase is sent as ?phase=; a study-service that predates
// procedure phases ignores it and answers as it always did.
func (service *StudyServiceDispatcher) GetLatestStudyResults(
	ctx context.Context,
	tenantID, studyInstanceUID, modality, label, phase string,
) (serviceTypes.StudyServiceLatestResults, bool, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return serviceTypes.StudyServiceLatestResults{}, false, errStudyServiceBaseURLMissing
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return serviceTypes.StudyServiceLatestResults{}, false, errors.New("tenant is required for study-service result lookup")
	}

	endpoint := fmt.Sprintf("%s/jobs/by-study/%s/latest-results", baseURL, url.PathEscape(strings.TrimSpace(studyInstanceUID)))
	query := url.Values{}
	if modality = strings.TrimSpace(modality); modality != "" {
		query.Set("modality", modality)
	}
	if label = strings.TrimSpace(label); label != "" {
		query.Set("label", label)
	}
	if phase = strings.TrimSpace(phase); phase != "" {
		query.Set("phase", phase)
	}
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return serviceTypes.StudyServiceLatestResults{}, false, err
	}
	req.Header.Set("X-Request-ID", generateID())
	req.Header.Set("X-Tenant-ID", tenantID)
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		// A transport error names the URL, and the URL the study: keep the cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return serviceTypes.StudyServiceLatestResults{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return serviceTypes.StudyServiceLatestResults{}, false, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return serviceTypes.StudyServiceLatestResults{}, false, &StudyServiceLookupHTTPError{StatusCode: resp.StatusCode}
	}

	var response serviceTypes.StudyServiceLatestResults
	if err := json.NewDecoder(io.LimitReader(resp.Body, studyServiceLatestResultsMaxBytes)).Decode(&response); err != nil {
		return serviceTypes.StudyServiceLatestResults{}, false, err
	}
	return response, true, nil
}

// studyServiceLatestResultsMaxBytes bounds the metadata-only latest-results body.
const studyServiceLatestResultsMaxBytes = 8 << 20

// studyServiceJobMaxBytes caps one job read from study-service (a result with
// explainability images included).
const studyServiceJobMaxBytes = 32 << 20

// GetJobsByProcessingRun fetches all tenant-scoped jobs correlated to one Go
// run. A 404 is treated as endpoint/data absence so mixed-version deployments
// can continue with candidate fallback.
func (service *StudyServiceDispatcher) GetJobsByProcessingRun(
	ctx context.Context,
	tenantID, processingRunID string,
) ([]serviceTypes.StudyServiceJob, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return nil, errStudyServiceBaseURLMissing
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		fmt.Sprintf("%s/jobs/by-processing-run/%s?page=1&page_size=250", baseURL, url.PathEscape(strings.TrimSpace(processingRunID))),
		nil,
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Request-ID", generateID())
	req.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []serviceTypes.StudyServiceJob{}, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return nil, readErr
		}
		return nil, fmt.Errorf(
			"study-service processing-run lookup failed with status %d: %s",
			resp.StatusCode,
			strings.TrimSpace(string(body)),
		)
	}

	var response serviceTypes.StudyServiceJobsResponse
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return response.Jobs, nil
}

// GetJobsByCandidate fetches tenant-scoped operator-visible jobs for one candidate.
func (service *StudyServiceDispatcher) GetJobsByCandidate(ctx context.Context, tenantID, candidateID string) ([]serviceTypes.StudyServiceJob, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return nil, errStudyServiceBaseURLMissing
	}

	requestID := generateID()
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		fmt.Sprintf("%s/jobs/by-candidate/%s?page=1&page_size=250", baseURL, candidateID),
		nil,
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Request-ID", requestID)
	req.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return nil, readErr
		}
		return nil, fmt.Errorf("study-service job lookup failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var response serviceTypes.StudyServiceJobsResponse
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}

	return response.Jobs, nil
}

// GetCallbackDeadLetters returns callbacks whose delivery retries were
// exhausted. A 404 remains compatible with study-service versions that do not
// expose the operator endpoint yet.
func (service *StudyServiceDispatcher) GetCallbackDeadLetters(
	ctx context.Context,
	tenantID string,
) ([]serviceTypes.StudyServiceCallbackDeadLetter, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return nil, errStudyServiceBaseURLMissing
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		baseURL+"/jobs/callbacks/dead-letters?limit=250",
		nil,
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Request-ID", generateID())
	req.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []serviceTypes.StudyServiceCallbackDeadLetter{}, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return nil, readErr
		}
		return nil, fmt.Errorf(
			"study-service callback dead-letter lookup failed with status %d: %s",
			resp.StatusCode,
			strings.TrimSpace(string(body)),
		)
	}

	var response serviceTypes.StudyServiceCallbackDeadLettersResponse
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return nil, err
	}
	return response.DeadLetters, nil
}

func (service *StudyServiceDispatcher) applyBearerToken(req *http.Request, token string) {
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", trimmed))
	}
}

func (service *StudyServiceDispatcher) resolveLocalOrthancStudyID(ctx context.Context, studyInstanceUID string) (string, error) {
	localResources, err := service.OrthancAPIInterface.FindLocalResources(ctx, orthancAPITypes.QueryLocalResourceRequest{
		Level: "Study",
		Query: orthancAPITypes.QueryLocalResource{
			StudyInstanceUID: studyInstanceUID,
		},
		Expand: true,
	})
	if err != nil {
		return "", err
	}
	if len(localResources) == 0 {
		return "", errLocalOrthancStudyNotFound
	}

	return strings.TrimSpace(localResources[0].ID), nil
}

func resolveDispatchModality(job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (string, error) {
	jobModalities := normalizeDispatchModalities([]string(job.Modalities))
	if len(jobModalities) == 0 {
		return "", errDispatchModalityUndetermined
	}

	candidateModalities := parseCandidateModalities(candidate.ModalitiesInStudy)
	if len(candidateModalities) == 0 {
		if len(jobModalities) == 1 {
			return canonicalStudyServiceModality(jobModalities[0]), nil
		}
		return "", errDispatchModalityUndetermined
	}

	jobModalitySet := make(map[string]struct{}, len(jobModalities))
	for _, modality := range jobModalities {
		jobModalitySet[modality] = struct{}{}
	}

	for _, modality := range candidateModalities {
		if _, ok := jobModalitySet[modality]; ok {
			return canonicalStudyServiceModality(modality), nil
		}
	}

	if len(jobModalities) == 1 {
		return canonicalStudyServiceModality(jobModalities[0]), nil
	}

	return "", errDispatchModalityUndetermined
}

func normalizeDispatchModalities(modalities []string) []string {
	normalized := make([]string, 0, len(modalities))
	seen := make(map[string]struct{}, len(modalities))
	for _, modality := range modalities {
		trimmed := strings.ToUpper(strings.TrimSpace(modality))
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}

	return normalized
}

func parseCandidateModalities(modalitiesInStudy *string) []string {
	if modalitiesInStudy == nil {
		return nil
	}

	parts := strings.Split(strings.TrimSpace(*modalitiesInStudy), `\`)
	return normalizeDispatchModalities(parts)
}

func nonEmptyStringPointer(values ...string) *string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		return &trimmed
	}

	return nil
}

func trimmedPointer(value *string) *string {
	if value == nil {
		return nil
	}

	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}

	return &trimmed
}

func trimmedPointerValue(value *string) string {
	if value == nil {
		return ""
	}

	return strings.TrimSpace(*value)
}

func parseRetryAfterHeader(value string) time.Duration {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}

	if seconds, err := strconv.Atoi(trimmed); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}

	retryAt, err := http.ParseTime(trimmed)
	if err != nil {
		return 0
	}

	delay := time.Until(retryAt)
	if delay < 0 {
		return 0
	}

	return delay
}
