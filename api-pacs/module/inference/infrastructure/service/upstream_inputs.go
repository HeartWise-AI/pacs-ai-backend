package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/service/types"
)

// Upstream model inputs (docs/upstream-model-inputs.md): a model may read the
// stored results of other models of the same study. The client only names the
// runs (additionalMetadata.upstreamRuns = {role: studyServiceJobId}); api-pacs
// resolves them here, so a client can never hand a model a result of its own.

const (
	// UpstreamRunsMetadataKey is the additionalMetadata key the viewer sends.
	UpstreamRunsMetadataKey = "upstreamRuns"
	// UpstreamResultsMetadataKey is the key api-pacs sets for the model.
	UpstreamResultsMetadataKey = "upstreamResults"
	maxUpstreamRoles           = 8
	maxUpstreamJobIDLength     = 128
	deriveInputsTimeout        = 30 * time.Second
	deriveInputsMaxBytes       = 256 * 1024
)

// UpstreamResultResolver resolves the runs a predict request names.
type UpstreamResultResolver interface {
	ResolveUpstreamResults(ctx context.Context, tenantID, studyInstanceUID string, inputs *dockerInferenceTypes.UpstreamInputs, runs map[string]string, allowModel func(string) bool) map[string]dockerInferenceTypes.UpstreamResult
}

const (
	upstreamRefusalNotFound     = "not_found"
	upstreamRefusalNotCompleted = "not_completed"
	upstreamRefusalNotAllowed   = "not_allowed"
	upstreamRefusalUnavailable  = "unavailable"
	// upstreamRefusalWrongPhase: the run is not of the diagnostic phase, or
	// was made on a part of its exam (a provisional result). The
	// model never gets this code: the request is refused (UpstreamPhaseRefused).
	upstreamRefusalWrongPhase = "wrong_phase"
	upstreamModelInfoTimeout  = 5 * time.Second
)

// upstreamRefusal is the code the model receives for a run api-pacs refused.
func upstreamRefusal(err error) string {
	switch err.Error() {
	case apiError.MissingRecord, apiError.InvalidPayload:
		return upstreamRefusalNotFound
	case apiError.InferenceExecutionResultNotAvailable:
		return upstreamRefusalNotCompleted
	case apiError.ForbiddenAccess:
		return upstreamRefusalNotAllowed
	default:
		return upstreamRefusalUnavailable
	}
}

// UpstreamPhaseRefused names the first role, in order, whose run was refused
// for its procedure phase. Upstream inputs are diagnostic readings: a model
// must never compute from a post-PCI run, nor silently without the run the
// user picked, so callers refuse the whole request with a 400: derive-inputs
// as InvalidPayload, predict as InferenceInputInvalid.
func UpstreamPhaseRefused(results map[string]dockerInferenceTypes.UpstreamResult) (string, bool) {
	roles := make([]string, 0, len(results))
	for role, result := range results {
		if result.Error == upstreamRefusalWrongPhase {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		return "", false
	}
	sort.Strings(roles)
	return roles[0], true
}

// UpstreamRunsFromMetadata reads additionalMetadata.upstreamRuns: role -> job id
// strings only; anything else is dropped.
func UpstreamRunsFromMetadata(metadata map[string]interface{}) map[string]string {
	raw, ok := metadata[UpstreamRunsMetadataKey].(map[string]interface{})
	if !ok {
		return nil
	}
	roles := make([]string, 0, len(raw))
	for role := range raw {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	runs := map[string]string{}
	for _, role := range roles {
		jobID, ok := raw[role].(string)
		jobID = strings.TrimSpace(jobID)
		name := strings.TrimSpace(role)
		if !ok || name == "" || jobID == "" || len(jobID) > maxUpstreamJobIDLength || len(runs) >= maxUpstreamRoles {
			continue
		}
		if _, seen := runs[name]; seen {
			continue
		}
		runs[name] = jobID
	}
	return runs
}

// ResolveUpstreamResults returns, per declared role, the stored result of the
// named job when every check holds: same tenant and study, completed, valid
// result JSON, readable by the caller, of the diagnostic phase, and its model
// on the role's whitelist.
// A refused role is logged and passed with only an error code, so the model
// reports it and scores its fields as missing; a run of another procedure
// phase is the exception: callers refuse the request (UpstreamPhaseRefused).
func (service *InferenceQueryService) ResolveUpstreamResults(
	ctx context.Context,
	tenantID, studyInstanceUID string,
	inputs *dockerInferenceTypes.UpstreamInputs,
	runs map[string]string,
	allowModel func(string) bool,
) map[string]dockerInferenceTypes.UpstreamResult {
	resolved := map[string]dockerInferenceTypes.UpstreamResult{}
	if inputs == nil || len(runs) == 0 {
		return resolved
	}
	roles := make([]string, 0, len(runs))
	for role := range runs {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	var directory *viewerModelDirectory
	for _, roleName := range roles {
		role := inputs.Role(roleName)
		if role == nil {
			log.Printf("[Upstream inputs] tenant_id=%s role=%q not declared, ignored", tenantID, roleName)
			continue
		}
		job, err := service.GetStudyJobResult(ctx, types.GetStudyJobResult{
			TenantID:          tenantID,
			StudyInstanceUID:  studyInstanceUID,
			StudyServiceJobID: runs[roleName],
			AllowModel:        allowModel,
		})
		if err != nil {
			log.Printf("[Upstream inputs] tenant_id=%s role=%s job_id=%s refused: %v", tenantID, roleName, runs[roleName], err)
			resolved[roleName] = dockerInferenceTypes.UpstreamResult{JobID: runs[roleName], Error: upstreamRefusal(err)}
			continue
		}
		if !job.Diagnostic {
			// Only the diagnostic run of an exam is an upstream input: the
			// stored result of another phase (post-PCI) is never passed on.
			log.Printf("[Upstream inputs] tenant_id=%s role=%s job_id=%s not a diagnostic run, refused", tenantID, roleName, job.StudyServiceJobID)
			resolved[roleName] = dockerInferenceTypes.UpstreamResult{JobID: job.StudyServiceJobID, Error: upstreamRefusalWrongPhase}
			continue
		}
		if job.ExamCoverage.IsProvisional() {
			// Nor is a reading made on a part of the exam: a model must not
			// compute from a provisional result. Refused as a run of
			// another phase is: the whole request, never silently.
			log.Printf("[Upstream inputs] tenant_id=%s role=%s job_id=%s made on a partial exam, refused", tenantID, roleName, job.StudyServiceJobID)
			resolved[roleName] = dockerInferenceTypes.UpstreamResult{JobID: job.StudyServiceJobID, Error: upstreamRefusalWrongPhase}
			continue
		}
		if directory == nil {
			loaded := service.loadViewerModelDirectory(ctx, tenantID)
			directory = &loaded
		}
		version := ""
		if job.ModelVersion != nil {
			version = *job.ModelVersion
		}
		modelID := ""
		if entry := directory.match(job.ModelName, version); entry != nil {
			modelID = strings.TrimSpace(entry.artifactModelID())
		}
		if !role.Accepts(modelID) {
			log.Printf("[Upstream inputs] tenant_id=%s role=%s job_id=%s model %q (%s) not accepted", tenantID, roleName, job.StudyServiceJobID, modelID, job.ModelName)
			resolved[roleName] = dockerInferenceTypes.UpstreamResult{JobID: job.StudyServiceJobID, Error: upstreamRefusalNotAllowed}
			continue
		}
		completedAt := ""
		if job.CompletedAt != nil {
			completedAt = job.CompletedAt.Format(time.RFC3339)
		}
		resolved[roleName] = dockerInferenceTypes.UpstreamResult{
			ModelID:      modelID,
			ModelVersion: version,
			JobID:        job.StudyServiceJobID,
			CompletedAt:  completedAt,
			Result:       job.Result,
		}
	}
	return resolved
}

// DeriveUpstreamInputs is the form preview: the values the model would compute
// from the named runs. modelRef is the target model's registration id,
// container id or model-info modelId in the tenant.
func (service *InferenceQueryService) DeriveUpstreamInputs(ctx context.Context, data types.DeriveUpstreamInputs) (json.RawMessage, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	modelRef := strings.TrimSpace(data.ModelRef)
	if tenantID == "" || studyInstanceUID == "" || modelRef == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength {
		return nil, errors.New(apiError.InvalidPayload)
	}
	if service.UpstreamInputsDeriver == nil || service.DockerSDKInterface == nil || service.DockerInferenceAPIInterface == nil {
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	if err := service.requireStudyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return nil, err
	}
	// The preview never starts a container: a sleeping model is woken through
	// the wake route (GPU admission, rate limit, auto-sleep, deployment lock).
	var target *viewerModelEntry
	directory := service.loadViewerModelDirectory(ctx, tenantID)
	for index := range directory.entries {
		entry := &directory.entries[index]
		if !entry.running {
			continue
		}
		if strings.TrimSpace(entry.model.ID) == modelRef || strings.TrimSpace(entry.model.ContainerID) == modelRef ||
			strings.TrimSpace(entry.artifactModelID()) == modelRef {
			target = entry
			break
		}
	}
	if target == nil {
		for index := range directory.entries {
			entry := &directory.entries[index]
			if strings.TrimSpace(entry.model.ID) == modelRef || strings.TrimSpace(entry.model.ContainerID) == modelRef ||
				strings.TrimSpace(entry.artifactModelID()) == modelRef {
				// known but not running
				return nil, errors.New(apiError.InferenceModelUnavailable)
			}
		}
		return nil, errors.New(apiError.MissingRecord)
	}
	endUse, ok := service.beginModelUse(strings.TrimSpace(target.model.ContainerID))
	defer endUse()
	if !ok {
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	containerName, info, err := runningModelInfo(ctx, service.DockerSDKInterface, service.DockerInferenceAPIInterface,
		strings.TrimSpace(target.model.ContainerID))
	if err != nil {
		log.Printf("[Upstream inputs] container not ready tenant_id=%s model_id=%s err=%v", tenantID, target.model.ID, err)
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	if data.AllowModel != nil && !data.AllowModel(strings.TrimSpace(info.ModelID)) {
		return nil, errors.New(apiError.ForbiddenAccess)
	}
	if info.UpstreamInputs == nil {
		return nil, errors.New(apiError.InvalidPayload)
	}
	results := service.ResolveUpstreamResults(ctx, tenantID, studyInstanceUID, info.UpstreamInputs, data.UpstreamRuns, data.AllowModel)
	if _, refused := UpstreamPhaseRefused(results); refused {
		return nil, errors.New(apiError.InvalidPayload)
	}
	deriveCtx, cancel := context.WithTimeout(ctx, deriveInputsTimeout)
	defer cancel()
	response, err := service.UpstreamInputsDeriver.DeriveInputs(deriveCtx, containerName, dockerInferenceTypes.DeriveInputsRequest{
		UpstreamResults: results,
	}, deriveInputsMaxBytes)
	if err != nil {
		log.Printf("[Upstream inputs] derive-inputs failed tenant_id=%s model_id=%s err=%v", tenantID, target.model.ID, err)
		if errors.Is(err, dockerInferenceTypes.ErrDeriveInputsUnsupported) {
			return nil, errors.New(apiError.InvalidPayload)
		}
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	if !json.Valid(response.Data) {
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	return response.Data, nil
}

// ModelIDResolver loads the tenant's viewer model directory once and returns
// a resolver from a model name and version to its model-info modelId (the
// same match the upstream inputs use), "" when the model is unknown. Used by
// the AI Predictions JSON Lines export.
func (service *InferenceQueryService) ModelIDResolver(ctx context.Context, tenantID string) func(modelName, modelVersion string) string {
	directory := service.loadViewerModelDirectory(ctx, tenantID)
	return func(modelName, modelVersion string) string {
		if entry := directory.match(modelName, modelVersion); entry != nil {
			return strings.TrimSpace(entry.artifactModelID())
		}
		return ""
	}
}

// runningModelInfo reads the model info of a container that is already
// running; it never starts one.
func runningModelInfo(ctx context.Context, docker dockerTypes.DockerSDKInterface, api dockerInferenceTypes.DockerInferenceAPIInterface, containerID string) (string, dockerInferenceTypes.ModelInfo, error) {
	container, err := docker.GetContainerInfo(ctx, containerID)
	if err != nil {
		return "", dockerInferenceTypes.ModelInfo{}, err
	}
	if container.Lifecycle != dockerTypes.LifecycleRunning {
		return "", dockerInferenceTypes.ModelInfo{}, fmt.Errorf("inference container %s is not running", containerID)
	}
	name := strings.TrimPrefix(strings.TrimSpace(container.Name), "/")
	if name == "" {
		return "", dockerInferenceTypes.ModelInfo{}, fmt.Errorf("inference container %s has no resolvable name", containerID)
	}
	infoCtx, cancel := context.WithTimeout(ctx, upstreamModelInfoTimeout)
	defer cancel()
	response, err := api.GetModelInfo(infoCtx, name)
	if err != nil {
		return "", dockerInferenceTypes.ModelInfo{}, err
	}
	if !response.Success {
		return "", dockerInferenceTypes.ModelInfo{}, fmt.Errorf("inference container %s model-info failed", containerID)
	}
	return name, response.Data, nil
}
