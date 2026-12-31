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
	"strings"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// studyServiceRunLabelsMaxBytes bounds a label response (a few labels per run,
// a catalog of at most 500 entries).
const studyServiceRunLabelsMaxBytes = 1 << 20

// errStudyServiceRunLabelNotFound is study-service's 404 on a label route: the
// job is not the tenant's, or the run does not carry the label.
var errStudyServiceRunLabelNotFound = errors.New("study-service run label not found")

// errStudyServiceRunLabelInvalid is study-service's 422: the label is not valid
// text (empty, longer than 40 characters, control characters) or the run has
// too many labels.
var errStudyServiceRunLabelInvalid = errors.New("study-service run label invalid")

// errStudyServiceRunNotSelectable is study-service's 409: only a completed run
// can be chosen as the best result, or another was chosen at the same moment.
var errStudyServiceRunNotSelectable = errors.New("study-service run cannot be chosen")

// Headers that carry a label change's audit facts to study-service, for its
// MedLog event: the execution api-pacs logged the run under, and the role of
// the user who changed the label.
const (
	runLabelExecutionHeader = "X-PACS-Execution-Id"
	runLabelRaterRoleHeader = "X-PACS-Rater-Role"
)

func (service *StudyServiceDispatcher) runLabelRequest(
	ctx context.Context,
	method, tenantID, path string,
	query url.Values,
	body any,
	out any,
	audit ...serviceTypes.RunLabelAudit,
) (int, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return 0, errStudyServiceBaseURLMissing
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return 0, errors.New("tenant is required for study-service run labels")
	}
	endpoint := baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Request-ID", generateID())
	req.Header.Set("X-Tenant-ID", tenantID)
	for _, facts := range audit {
		if id := strings.TrimSpace(facts.ExecutionID); id != "" {
			req.Header.Set(runLabelExecutionHeader, id)
		}
		if role := strings.TrimSpace(facts.RaterRole); role != "" {
			req.Header.Set(runLabelRaterRoleHeader, role)
		}
	}
	service.applyBearerToken(req, service.StudyServiceOperatorToken)

	resp, err := service.StudyServiceClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, errStudyServiceRunLabelNotFound
	case resp.StatusCode == http.StatusUnprocessableEntity:
		return resp.StatusCode, errStudyServiceRunLabelInvalid
	case resp.StatusCode == http.StatusConflict:
		return resp.StatusCode, errStudyServiceRunNotSelectable
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return resp.StatusCode, &StudyServiceLookupHTTPError{StatusCode: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, studyServiceRunLabelsMaxBytes)).Decode(out); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

func jobLabelsPath(jobID string) string {
	return fmt.Sprintf("/jobs/%s/labels", url.PathEscape(strings.TrimSpace(jobID)))
}

// GetJobLabels reads the labels of one tenant job.
func (service *StudyServiceDispatcher) GetJobLabels(ctx context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJobLabels, bool, error) {
	var labels serviceTypes.StudyServiceJobLabels
	_, err := service.runLabelRequest(ctx, http.MethodGet, tenantID, jobLabelsPath(jobID), nil, nil, &labels)
	if errors.Is(err, errStudyServiceRunLabelNotFound) {
		return serviceTypes.StudyServiceJobLabels{}, false, nil
	}
	if err != nil {
		return serviceTypes.StudyServiceJobLabels{}, false, err
	}
	return labels, true, nil
}

// AddJobLabel puts a label on a tenant job; added is false when the run
// already had it in any case.
func (service *StudyServiceDispatcher) AddJobLabel(ctx context.Context, tenantID, jobID, label, createdBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceJobLabels, bool, error) {
	var labels serviceTypes.StudyServiceJobLabels
	body := map[string]string{"label": label}
	if createdBy = strings.TrimSpace(createdBy); createdBy != "" {
		body["createdBy"] = createdBy
	}
	status, err := service.runLabelRequest(ctx, http.MethodPost, tenantID, jobLabelsPath(jobID), nil, body, &labels, audit)
	if err != nil {
		return serviceTypes.StudyServiceJobLabels{}, false, err
	}
	return labels, status == http.StatusCreated, nil
}

// RemoveJobLabel takes a label off a tenant job (matched without case).
// removedBy (the user) is sent so the AI usage log names who removed it.
func (service *StudyServiceDispatcher) RemoveJobLabel(ctx context.Context, tenantID, jobID, label, removedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceJobLabels, error) {
	var labels serviceTypes.StudyServiceJobLabels
	query := url.Values{"label": []string{label}}
	if removedBy = strings.TrimSpace(removedBy); removedBy != "" {
		query.Set("removedBy", removedBy)
	}
	_, err := service.runLabelRequest(ctx, http.MethodDelete, tenantID, jobLabelsPath(jobID), query, nil, &labels, audit)
	return labels, err
}

// ReplaceJobLabel puts one label in the place of another on a tenant job, in
// one transaction of study-service.
func (service *StudyServiceDispatcher) ReplaceJobLabel(ctx context.Context, tenantID, jobID, label, replaceWith, changedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceJobLabels, error) {
	var labels serviceTypes.StudyServiceJobLabels
	body := map[string]string{"label": label, "replaceWith": replaceWith}
	if changedBy = strings.TrimSpace(changedBy); changedBy != "" {
		body["changedBy"] = changedBy
	}
	_, err := service.runLabelRequest(ctx, http.MethodPut, tenantID, jobLabelsPath(jobID), nil, body, &labels, audit)
	return labels, err
}

func jobBestRunPath(jobID string) string {
	return fmt.Sprintf("/jobs/%s/best-run", url.PathEscape(strings.TrimSpace(jobID)))
}

// ChooseBestRun makes a tenant job the best result of its exam, model and phase.
func (service *StudyServiceDispatcher) ChooseBestRun(ctx context.Context, tenantID, jobID, chosenBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceBestRun, error) {
	var run serviceTypes.StudyServiceBestRun
	body := map[string]string{"chosenBy": strings.TrimSpace(chosenBy)}
	_, err := service.runLabelRequest(ctx, http.MethodPut, tenantID, jobBestRunPath(jobID), nil, body, &run, audit)
	return run, err
}

// UndoBestRun ends the choice of a tenant job.
func (service *StudyServiceDispatcher) UndoBestRun(ctx context.Context, tenantID, jobID, removedBy string, audit serviceTypes.RunLabelAudit) (serviceTypes.StudyServiceBestRun, error) {
	var run serviceTypes.StudyServiceBestRun
	query := url.Values{}
	if removedBy = strings.TrimSpace(removedBy); removedBy != "" {
		query.Set("removedBy", removedBy)
	}
	_, err := service.runLabelRequest(ctx, http.MethodDelete, tenantID, jobBestRunPath(jobID), query, nil, &run, audit)
	return run, err
}

// GetRunLabelCatalog lists the labels the tenant has used.
func (service *StudyServiceDispatcher) GetRunLabelCatalog(ctx context.Context, tenantID string) (serviceTypes.RunLabelCatalog, error) {
	var catalog serviceTypes.RunLabelCatalog
	_, err := service.runLabelRequest(ctx, http.MethodGet, tenantID, "/run-labels", nil, nil, &catalog)
	if catalog.Labels == nil {
		catalog.Labels = []serviceTypes.RunLabelCatalogEntry{}
	}
	return catalog, err
}
