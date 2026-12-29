package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	"api-pacs/module/inference/infrastructure/service/types"
)

// dispatchSelection is what the user chose for a run started by hand: the
// series, and the procedure phase declared for them. Zero: study-service
// selects the series and decides the phase.
type dispatchSelection struct {
	SeriesInstanceUIDs []string
	RunPhase           string
}

// selectionOf is the selection of a dispatch, the zero one when none is given.
func selectionOf(selection []dispatchSelection) dispatchSelection {
	if len(selection) == 0 {
		return dispatchSelection{}
	}
	return selection[0]
}

const studyServicePhaseSuggestionMaxBytes = 64 << 10

// SuggestRunPhase asks study-service for the phases of a model and the one
// the series look like. X-Tenant-ID is always sent; the operator token is
// used, never a user credential.
func (service *StudyServiceDispatcher) SuggestRunPhase(
	ctx context.Context,
	tenantID, studyInstanceUID string,
	request types.StudyServicePhaseSuggestionRequest,
) (types.StudyServicePhaseSuggestion, bool, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(service.StudyServiceBaseURL), "/")
	if baseURL == "" {
		return types.StudyServicePhaseSuggestion{}, false, errStudyServiceBaseURLMissing
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return types.StudyServicePhaseSuggestion{}, false, errors.New("tenant is required for study-service phase suggestion")
	}
	if request.SeriesInstanceUIDs == nil {
		request.SeriesInstanceUIDs = []string{}
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(request); err != nil {
		return types.StudyServicePhaseSuggestion{}, false, err
	}
	endpoint := baseURL + fmt.Sprintf(types.StudyServicePhaseSuggestionPath, url.PathEscape(strings.TrimSpace(studyInstanceUID)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return types.StudyServicePhaseSuggestion{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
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
		return types.StudyServicePhaseSuggestion{}, false, err
	}
	defer resp.Body.Close()

	// 404: study-service does not know the study for this workspace (nothing
	// of it was ever processed), or the model. 405: it predates the route.
	// Neither says which phases the model has.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return types.StudyServicePhaseSuggestion{}, false, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return types.StudyServicePhaseSuggestion{}, false, &StudyServiceLookupHTTPError{StatusCode: resp.StatusCode}
	}
	var answer types.StudyServicePhaseSuggestion
	if err := json.NewDecoder(io.LimitReader(resp.Body, studyServicePhaseSuggestionMaxBytes)).Decode(&answer); err != nil {
		return types.StudyServicePhaseSuggestion{}, false, err
	}
	return answer, true, nil
}

// SuggestViewerRunPhase answers the series picker: the phases a run of the
// model can be declared with, and the one the picked series look like. A
// model without phases has none, and the picker asks nothing.
func (service *InferenceQueryService) SuggestViewerRunPhase(ctx context.Context, data types.SuggestViewerRunPhase) (types.ViewerRunPhaseSuggestion, error) {
	none := types.ViewerRunPhaseSuggestion{Phases: []types.ViewerRunPhaseOption{}}
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	modelRef := strings.TrimSpace(data.ModelRef)
	// The advice is about picked series: without one there is nothing to ask.
	if tenantID == "" || studyInstanceUID == "" || modelRef == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength ||
		len(data.SeriesInstanceUIDs) == 0 || len(data.SeriesInstanceUIDs) > maximumViewerSeriesInstanceUIDs {
		return none, errors.New(apiError.InvalidPayload)
	}
	series := make([]string, 0, len(data.SeriesInstanceUIDs))
	seen := make(map[string]struct{}, len(data.SeriesInstanceUIDs))
	for _, uid := range data.SeriesInstanceUIDs {
		trimmed := strings.TrimSpace(uid)
		if _, duplicate := seen[trimmed]; duplicate || !inputlimits.ValidDICOMUID(trimmed) {
			return none, errors.New(apiError.InvalidPayload)
		}
		seen[trimmed] = struct{}{}
		series = append(series, trimmed)
	}
	if service.RunPhaseSuggestions == nil {
		return none, errors.New(apiError.InferenceModelUnavailable)
	}
	if err := service.requireStudyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return none, err
	}
	// As for the run itself: the study must be one of the workspace's, or an
	// upload of the caller. Another workspace's study, or none, is not found.
	if service.TenantStudies != nil {
		studies, err := service.TenantStudies.SelectTenantStudies(ctx, tenantID, []string{studyInstanceUID})
		if err != nil {
			return none, errors.New(apiError.DatabaseError)
		}
		if len(studies) == 0 {
			return none, errors.New(apiError.MissingRecord)
		}
	}
	// The model is named by the server, from the tenant's own registrations:
	// the name a caller gives is never sent to study-service.
	// A registration ID names one model; a container or model-info ID that
	// two registrations share names none, as for the run.
	var target *viewerModelEntry
	matches := 0
	directory := service.loadViewerModelDirectory(ctx, tenantID)
	for index := range directory.entries {
		entry := &directory.entries[index]
		if strings.TrimSpace(entry.model.ID) == modelRef {
			target, matches = entry, 1
			break
		}
		if strings.TrimSpace(entry.model.ContainerID) == modelRef || strings.TrimSpace(entry.artifactModelID()) == modelRef {
			target = entry
			matches++
		}
	}
	if target == nil {
		return none, errors.New(apiError.MissingRecord)
	}
	if matches > 1 {
		return none, errors.New(apiError.InvalidPayload)
	}
	if !target.running || target.info == nil || strings.TrimSpace(target.info.ModelName) == "" {
		// Not running: it cannot be started by hand either.
		return none, errors.New(apiError.InferenceModelUnavailable)
	}
	if data.AllowModel != nil && !data.AllowModel(strings.TrimSpace(target.artifactModelID())) {
		return none, errors.New(apiError.ForbiddenAccess)
	}
	// One of the model's own modalities, as for the run: nothing else is sent
	// to study-service or kept.
	dicomModality, err := viewerJobModality(target.info.SupportedDicomModalities, data.Modality)
	if err != nil {
		return none, err
	}
	request := types.StudyServicePhaseSuggestionRequest{
		ModelName:          strings.TrimSpace(target.info.ModelName),
		Modality:           canonicalStudyServiceModality(dicomModality),
		SeriesInstanceUIDs: series,
	}
	// The phases of a model do not depend on the exam: the last list read is
	// what the user is asked when study-service cannot answer for this one
	// (unreachable, or no run of the model on the exam yet). Only the hint is
	// lost; the question is still asked.
	// Per workspace, model and modality of the model: a bounded set.
	memory := tenantID + "\x00" + request.Modality + "\x00" + request.ModelName
	answer, found, err := service.RunPhaseSuggestions.SuggestRunPhase(ctx, tenantID, studyInstanceUID, request)
	if err == nil && found && !types.WellFormedPhaseSuggestion(answer) {
		// An answer that is not one (no list, a phase without a valid name) says
		// nothing of the model's phases: never "no phases", never remembered.
		err, found = errors.New("malformed phase advice"), false
	}
	if err == nil && found {
		result := types.ViewerRunPhaseSuggestionOf(answer)
		// "Video selection off" is a setting of the moment, not what the model has.
		if result.Reason != types.RunPhaseReasonVideoSelectionOff {
			service.runPhaseMemory.Store(memory, append([]types.ViewerRunPhaseOption{}, result.Phases...))
		}
		return result, nil
	}
	if err != nil {
		log.Printf("[Viewer run phase] study-service phase suggestion failed tenant_id=%s model_id=%s err=%v", tenantID, target.model.ID, err)
	}
	if known, ok := service.runPhaseMemory.Load(memory); ok {
		phases := known.([]types.ViewerRunPhaseOption)
		return types.ViewerRunPhaseSuggestion{Phases: append([]types.ViewerRunPhaseOption{}, phases...)}, nil
	}
	// The phases could not be confirmed (a failure, a study study-service has
	// not seen, a study-service without the route): never "no phases", which
	// would let a run on chosen series start without its phase.
	return none, errors.New(apiError.InferenceModelUnavailable)
}
