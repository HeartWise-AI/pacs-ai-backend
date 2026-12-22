package service

import (
	"context"
	"strings"
)

// formerModelNames maps names a model had before a rename to its current name.
// It mirrors MODEL_NAME_ALIASES of study-service, which renames its stored jobs
// while the executions recorded here keep the name they were created with.
var formerModelNames = map[string]string{
	"EchoAlign (research use only)": "EchoAlign",
}

// currentModelName returns the current name of a formerly named model, or the
// trimmed name itself.
func currentModelName(modelName string) string {
	modelName = strings.TrimSpace(modelName)
	if current, renamed := formerModelNames[modelName]; renamed {
		return current
	}
	return modelName
}

// sameModelName compares two model names, reading a former name as the current one.
func sameModelName(left, right string) bool {
	return strings.EqualFold(currentModelName(left), currentModelName(right))
}

// sameRenamedModel accepts a study-service job whose model name differs from
// the execution's only when both carry the same known version and the names are
// the same model: a listed former name, or two names that resolve to one
// registration or modelId (a rename formerModelNames does not list yet).
// resolve is called only for that last case; without it only listed names
// match. Callers have already matched the job ID.
func sameRenamedModel(executionName string, executionVersion *string, jobName string, jobVersion *string, resolve func() viewerModelDirectory) bool {
	version := trimmedPointerValue(executionVersion)
	if version == "" || version != trimmedPointerValue(jobVersion) {
		return false
	}
	executionName, jobName = currentModelName(executionName), currentModelName(jobName)
	if executionName == "" || jobName == "" {
		return false
	}
	if executionName == jobName {
		return true
	}
	if resolve == nil {
		return false
	}
	directory := resolve()
	left, right := directory.match(executionName, version), directory.match(jobName, version)
	if left == nil || right == nil {
		return false
	}
	if left.model.ID != "" && left.model.ID == right.model.ID {
		return true
	}
	modelID := left.artifactModelID()
	return modelID != "" && modelID == right.artifactModelID()
}

// requestModelDirectory loads the tenant's model directory at most once per
// request, and only when it is needed, so every check of the request sees the
// same models.
type requestModelDirectory struct {
	service  *InferenceQueryService
	tenantID string
	loaded   *viewerModelDirectory
}

func (service *InferenceQueryService) newRequestModelDirectory(tenantID string) *requestModelDirectory {
	return &requestModelDirectory{service: service, tenantID: tenantID}
}

// live returns the directory with the running containers' model info, or the
// one this request already loaded.
func (request *requestModelDirectory) live(ctx context.Context) viewerModelDirectory {
	return request.load(ctx, true)
}

// recorded returns the directory without asking any container: registrations,
// ingestion jobs and the last known model info.
func (request *requestModelDirectory) recorded(ctx context.Context) viewerModelDirectory {
	return request.load(ctx, false)
}

func (request *requestModelDirectory) load(ctx context.Context, probe bool) viewerModelDirectory {
	if request.loaded == nil {
		directory := request.service.loadModelDirectory(ctx, request.tenantID, probe)
		request.loaded = &directory
	}
	return *request.loaded
}
