package service

import (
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

// sameModel reports whether two recorded names are the same model: equal
// names, a known former name, or two names whose registrations have the same
// modelId (a rename that formerModelNames does not list yet). Names that
// cannot be resolved are different models.
func (directory viewerModelDirectory) sameModel(left, right, modelVersion string) bool {
	left, right = currentModelName(left), currentModelName(right)
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	leftEntry, rightEntry := directory.match(left, modelVersion), directory.match(right, modelVersion)
	if leftEntry == nil || rightEntry == nil {
		return false
	}
	modelID := leftEntry.artifactModelID()
	return modelID != "" && modelID == rightEntry.artifactModelID()
}

// sameRenamedModel accepts a study-service job whose model name differs from
// the execution's only when both carry the same known version and the names are
// the same model. Callers have already matched the job ID.
func (directory viewerModelDirectory) sameRenamedModel(executionName string, executionVersion *string, jobName string, jobVersion *string) bool {
	version := trimmedPointerValue(executionVersion)
	return version != "" && version == trimmedPointerValue(jobVersion) && directory.sameModel(executionName, jobName, version)
}
