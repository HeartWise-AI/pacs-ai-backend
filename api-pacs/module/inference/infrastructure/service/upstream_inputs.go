package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"strings"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/containerready"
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

// UpstreamRunsFromMetadata reads additionalMetadata.upstreamRuns: role -> job id
// strings only; anything else is dropped.
func UpstreamRunsFromMetadata(metadata map[string]interface{}) map[string]string {
	raw, ok := metadata[UpstreamRunsMetadataKey].(map[string]interface{})
	if !ok {
		return nil
	}
	runs := map[string]string{}
	for role, value := range raw {
		jobID, ok := value.(string)
		jobID = strings.TrimSpace(jobID)
		if !ok || jobID == "" || len(jobID) > maxUpstreamJobIDLength || len(runs) >= maxUpstreamRoles {
			continue
		}
		runs[strings.TrimSpace(role)] = jobID
	}
	return runs
}

// ResolveUpstreamResults returns, per declared role, the stored result of the
// named job when every check holds: same tenant and study, completed, valid
// result JSON, readable by the caller, and its model on the role's whitelist.
// Refused roles are logged and left out; the model then scores them as missing.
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
	var target *viewerModelEntry
	directory := service.loadViewerModelDirectory(ctx, tenantID)
	for index := range directory.entries {
		entry := &directory.entries[index]
		if strings.TrimSpace(entry.model.ID) == modelRef || strings.TrimSpace(entry.model.ContainerID) == modelRef {
			target = entry
			break
		}
	}
	if target == nil {
		// The viewer names the model by its model-info modelId.
		for index := range directory.entries {
			entry := &directory.entries[index]
			if entry.running && strings.TrimSpace(entry.artifactModelID()) == modelRef {
				target = entry
				break
			}
		}
	}
	if target == nil {
		return nil, errors.New(apiError.MissingRecord)
	}
	containerName, info, err := containerready.Ensure(
		ctx, service.DockerSDKInterface, service.DockerInferenceAPIInterface,
		strings.TrimSpace(target.model.ContainerID), reportContainerReadyTimeout, reportContainerReadyPoll,
	)
	if err != nil {
		log.Printf("[Upstream inputs] container not ready tenant_id=%s model_id=%s err=%v", tenantID, target.model.ID, err)
		return nil, errors.New(apiError.InferenceModelUnavailable)
	}
	if info.UpstreamInputs == nil {
		return nil, errors.New(apiError.InvalidPayload)
	}
	results := service.ResolveUpstreamResults(ctx, tenantID, studyInstanceUID, info.UpstreamInputs, data.UpstreamRuns, data.AllowModel)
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
