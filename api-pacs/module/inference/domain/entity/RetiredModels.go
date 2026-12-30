package entity

import (
	"log"
	"os"
	"strings"
	"sync/atomic"
)

// RetiredModelsVariable is the site setting of the models it retired: a
// comma-separated list of model names (model-info modelName), each with its
// replacement when it has one, and ":hidden" when its stored results are not
// to be shown either:
//
//	RETIRED_MODELS=CardioSyntax=DeepCORO-SYNTAX:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA
//
// Empty, the default, retires nothing. study-service and the chat read the
// same setting by the same rule: names are compared as they are written,
// whatever their case; the first entry of a name counts; an entry with no
// name, more than one "=" or ":", or another suffix than "hidden" is ignored.
const RetiredModelsVariable = "RETIRED_MODELS"

const hiddenModelSuffix = "hidden"

// RetiredModel is one entry of the setting.
type RetiredModel struct {
	Name string
	// Replacement is the model to use instead; empty when none is set.
	Replacement string
	// Hidden: the results the model gave are shown nowhere. They stay stored.
	Hidden bool
}

type retiredModelsRead struct {
	setting string
	models  []RetiredModel
}

var lastRetiredModelsRead atomic.Pointer[retiredModelsRead]

// RetiredModels reads the setting. It is read on every call and parsed when
// it changed.
func RetiredModels() []RetiredModel {
	setting := os.Getenv(RetiredModelsVariable)
	if last := lastRetiredModelsRead.Load(); last != nil && last.setting == setting {
		return last.models
	}
	models := parseRetiredModels(setting)
	lastRetiredModelsRead.Store(&retiredModelsRead{setting: setting, models: models})
	return models
}

func parseRetiredModels(setting string) []RetiredModel {
	var models []RetiredModel
	for _, item := range strings.Split(setting, ",") {
		if strings.TrimSpace(item) == "" {
			continue
		}
		named, suffix, suffixed := strings.Cut(item, ":")
		name, replacement, _ := strings.Cut(named, "=")
		name, replacement = strings.TrimSpace(name), strings.TrimSpace(replacement)
		if name == "" || strings.Contains(replacement, "=") ||
			suffixed && !strings.EqualFold(strings.TrimSpace(suffix), hiddenModelSuffix) {
			log.Printf("[Retired models] entry ignored, not name[=replacement][:hidden]: %q", item)
			continue
		}
		models = append(models, RetiredModel{Name: name, Replacement: replacement, Hidden: suffixed})
	}
	return models
}

// FindRetiredModel returns the entry of a retired model, nil for any other.
func FindRetiredModel(modelName string) *RetiredModel {
	modelName = strings.TrimSpace(modelName)
	for _, model := range RetiredModels() {
		if strings.EqualFold(model.Name, modelName) {
			return &model
		}
	}
	return nil
}

// ModelIsHidden says whether the results of the model are shown nowhere.
func ModelIsHidden(modelName string) bool {
	retired := FindRetiredModel(modelName)
	return retired != nil && retired.Hidden
}

// HiddenModelNames lists the hidden models in lower case.
func HiddenModelNames() []string {
	var names []string
	for _, model := range RetiredModels() {
		if ModelIsHidden(model.Name) {
			names = append(names, strings.ToLower(model.Name))
		}
	}
	return names
}

// WithoutHiddenModels is a run as it is shown: without the executions of
// hidden models, its phase and outcome those of the executions left. It is
// not shown at all (false) when it was made of hidden models only.
func WithoutHiddenModels(run InferenceIngestionProcessingRun, executions []InferenceIngestionProcessingJob) (InferenceIngestionProcessingRun, []InferenceIngestionProcessingJob, bool) {
	if len(HiddenModelNames()) == 0 {
		return run, executions, true
	}
	shown := make([]InferenceIngestionProcessingJob, 0, len(executions))
	for _, execution := range executions {
		if !ModelIsHidden(execution.ModelName) {
			shown = append(shown, execution)
		}
	}
	if len(shown) == len(executions) {
		return run, executions, true
	}
	if len(shown) == 0 {
		return run, nil, false
	}
	aggregate := AggregateInferenceIngestionProcessingRun(InferenceIngestionProcessingRunAggregationInput{Run: run, Executions: shown})
	run.Phase, run.Outcome = aggregate.Phase, aggregate.Outcome
	run.DropAttentionResolvedByCancellation(shown)
	return run, shown, true
}

// ShownProcessingRunState is the phase and the outcome of a run known by the
// counts of the executions shown.
func ShownProcessingRunState(counts InferenceIngestionProcessingRunExecutionCounts, userCancelled bool) (InferenceIngestionProcessingRunPhase, *InferenceIngestionProcessingRunOutcome) {
	switch {
	case counts.Running > 0:
		return InferenceIngestionProcessingRunPhaseProcessing, nil
	case counts.Pending+counts.Queued > 0:
		return InferenceIngestionProcessingRunPhaseQueued, nil
	}
	outcome := aggregateProcessingRunOutcome(counts, userCancelled && counts.Cancelled > 0 && counts.Completed == 0)
	return InferenceIngestionProcessingRunPhaseTerminal, &outcome
}
