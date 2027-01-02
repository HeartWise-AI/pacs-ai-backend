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
	"os"
	"strings"
	"sync"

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
	// PartialExam: a run on an exam that is not complete (partial_exam.go).
	PartialExam *types.PartialExamDispatch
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
	if result, known := service.declarablePhases(ctx, tenantID, studyInstanceUID, request); known {
		return result, nil
	}
	// The phases could not be confirmed (a failure, a study-service without
	// the route): never "no phases". The run itself is what refuses a model
	// with phases that declares none (requireRunPhase).
	return none, errors.New(apiError.InferenceModelUnavailable)
}

// declarablePhases asks study-service which phases a run of the model can be
// declared with. known is false when it could not say and no list of the
// model was read before.
//
// The phases of a model do not depend on the exam: the last list read (per
// workspace, model and modality, a bounded set) is what the user is asked
// when study-service cannot answer. Only the hint is lost. An empty list is
// never kept: a model can gain phases, and "video selection off" is a setting
// of the moment.
func (service *InferenceQueryService) declarablePhases(
	ctx context.Context,
	tenantID, studyInstanceUID string,
	request types.StudyServicePhaseSuggestionRequest,
) (types.ViewerRunPhaseSuggestion, bool) {
	if service.RunPhaseSuggestions == nil {
		return types.ViewerRunPhaseSuggestion{}, false
	}
	memory := tenantID + "\x00" + request.Modality + "\x00" + request.ModelName
	answer, found, err := service.RunPhaseSuggestions.SuggestRunPhase(ctx, tenantID, studyInstanceUID, request)
	if err == nil && found && !types.WellFormedPhaseSuggestion(answer) {
		// An answer that is not one (no list, a phase without a valid name) says
		// nothing of the model's phases.
		err, found = errors.New("malformed phase advice"), false
	}
	if err == nil && found {
		result := types.ViewerRunPhaseSuggestionOf(answer)
		if len(result.Phases) > 0 {
			runPhaseMemory.Store(memory, append([]types.ViewerRunPhaseOption{}, result.Phases...))
		}
		return result, true
	}
	if err != nil {
		log.Printf("[Viewer run phase] study-service phase suggestion failed tenant_id=%s err=%v", tenantID, err)
	}
	if known, ok := runPhaseMemory.Load(memory); ok {
		phases := known.([]types.ViewerRunPhaseOption)
		return types.ViewerRunPhaseSuggestion{Phases: append([]types.ViewerRunPhaseOption{}, phases...)}, true
	}
	return types.ViewerRunPhaseSuggestion{}, false
}

// workspace + modality + model name -> the non-empty list of phases
// study-service last gave for it. One for the process: the advice and the run
// rule read the same.
var runPhaseMemory sync.Map

const (
	// RunPhaseRequiredEnv switches the rule on ("true", "1", "on", "yes"). Off
	// by default: it is turned on per deployment together with the viewer's
	// phases.enabled, since a viewer that does not ask the phase could start
	// no run on hand-picked series of a model with phases.
	RunPhaseRequiredEnv = "PACS_AI_RUN_PHASE_REQUIRED"
	// RunPhaseModelsEnv lists, separated by commas, the models that have
	// procedure phases when study-service cannot say.
	RunPhaseModelsEnv = "PACS_AI_RUN_PHASE_MODELS"
)

var defaultRunPhaseModels = []string{"DeepCORO-JEPA"}

// RunPhaseRequired reads the switch on each call: off unless set on.
func RunPhaseRequired() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(RunPhaseRequiredEnv))) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

// hasRunPhasesByConfig tells whether a model is listed as having phases.
func hasRunPhasesByConfig(modelName string) bool {
	models := defaultRunPhaseModels
	if raw, set := os.LookupEnv(RunPhaseModelsEnv); set {
		models = strings.Split(raw, ",")
	}
	for _, name := range models {
		if name = strings.TrimSpace(name); name != "" && strings.EqualFold(name, strings.TrimSpace(modelName)) {
			return true
		}
	}
	return false
}

// RequireRunPhase is the rule of a run on hand-picked series that declares no
// phase: refused (PHASE_REQUIRED, with the phases to choose from) for a model
// that has procedure phases; PHASES_UNAVAILABLE when it is listed as having
// phases and they cannot be read. Whether it has is study-service's to
// say; when it cannot, the configured list decides, so a listed model is
// never stored as diagnostic by default and any other model still runs.
func (service *InferenceQueryService) RequireRunPhase(
	ctx context.Context,
	tenantID, studyInstanceUID, modelName, modality string,
	seriesInstanceUIDs []string,
) error {
	if !RunPhaseRequired() {
		return nil
	}
	advice, known := service.declarablePhases(ctx, tenantID, studyInstanceUID, types.StudyServicePhaseSuggestionRequest{
		ModelName: modelName, Modality: modality, SeriesInstanceUIDs: seriesInstanceUIDs,
	})
	// Fewer than two phases: nothing to declare, as in the series picker.
	if known && len(advice.Phases) > 1 {
		return &types.RunPhaseRequiredError{Phases: advice.Phases}
	}
	if !known && hasRunPhasesByConfig(modelName) {
		// The phase is required but there is no list to choose from: said as
		// such, never as PHASE_REQUIRED with nothing to choose.
		return errors.New(apiError.PhasesUnavailable)
	}
	return nil
}
