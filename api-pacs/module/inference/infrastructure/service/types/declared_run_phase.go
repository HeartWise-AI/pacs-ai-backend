package types

import (
	"encoding/json"
	"regexp"
	"strings"

	apiError "api-pacs/internal/errors"
)

// The procedure phase a user declares for a run started by hand with
// hand-picked series, and the phases a model can be declared with.
//
// Every study-service name for it is in this file: the field of the ingest
// request (DeclaredRunPhase), the suggestion route and its request and
// response. Nothing else in api-pacs spells them.

// DeclaredRunPhase is the part of POST /ingest/study that carries the phase
// the user declared. Empty: the field is not sent and study-service decides,
// as before.
type DeclaredRunPhase struct {
	RunPhase string `json:"run_phase,omitempty"`
}

// StudyServicePhaseSuggestionPath is the study-service route that lists the
// phases of a model and suggests one for a list of series; %s is the study.
const StudyServicePhaseSuggestionPath = "/jobs/by-study/%s/phase-advice"

// StudyServicePhaseSuggestionRequest is the body of that route. Modality is
// study-service's own name ("angiogram"); the list has at least one series.
type StudyServicePhaseSuggestionRequest struct {
	ModelName          string   `json:"model_name"`
	Modality           string   `json:"modality,omitempty"`
	SeriesInstanceUIDs []string `json:"series_instance_uids"`
}

// StudyServicePhaseSuggestion is its answer.
type StudyServicePhaseSuggestion struct {
	Phases         []StudyServicePhaseOption `json:"phases"`
	SuggestedPhase *string                   `json:"suggested_phase"`
	// Reason says why: after_pci_on_treated_side, before_and_after_pci,
	// before_pci, untreated_side_only, no_pci_seen, unknown_order,
	// no_classification, no_phase_registry, video_selection_off.
	Reason string `json:"reason"`
}

// StudyServicePhaseOption is one phase a run of the model can be declared
// with; Label is study-service's {"fr": ..., "en": ...}, unchanged.
type StudyServicePhaseOption struct {
	Phase string          `json:"id"`
	Label json.RawMessage `json:"label,omitempty"`
	// Warning is study-service's code for what the user must know of a run
	// of this phase ("model_not_validated_after_stenting"); nil without one.
	Warning *string `json:"warning,omitempty"`
}

// UnmarshalJSON reads the phase from "id", or from "phase" when a
// study-service names it so.
func (option *StudyServicePhaseOption) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID      string          `json:"id"`
		Phase   string          `json:"phase"`
		Label   json.RawMessage `json:"label"`
		Warning *string         `json:"warning"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	option.Phase, option.Label, option.Warning = raw.ID, raw.Label, raw.Warning
	if strings.TrimSpace(option.Phase) == "" {
		option.Phase = raw.Phase
	}
	return nil
}

// SuggestViewerRunPhase asks which phases a model's run can be declared with
// and which one the picked series look like.
type SuggestViewerRunPhase struct {
	TenantID           string
	StudyInstanceUID   string
	ModelRef           string
	Modality           string
	SeriesInstanceUIDs []string
	AllowModel         func(modelID string) bool
}

// ViewerRunPhaseSuggestion is the viewer's answer. Phases is empty only for a
// model study-service says has no phases: the viewer then asks nothing. When
// the phases cannot be confirmed the answer is an error, never an empty list. SuggestedPhase is null without a suggestion.
type ViewerRunPhaseSuggestion struct {
	Phases         []ViewerRunPhaseOption `json:"phases"`
	SuggestedPhase *string                `json:"suggestedPhase"`
	// Reason is study-service's code for the suggestion, a short identifier.
	Reason string `json:"reason,omitempty"`
}

// ViewerRunPhaseOption is one phase the user can declare.
type ViewerRunPhaseOption struct {
	Phase string          `json:"phase"`
	Label json.RawMessage `json:"label,omitempty"`
	// Warning is study-service's warning code for a run of this phase.
	Warning string `json:"warning,omitempty"`
}

var (
	runPhaseToken   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	runPhaseCodeMax = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ValidRunPhaseToken tells whether a declared phase is a short identifier.
// Whether the model has that phase is study-service's to say.
func ValidRunPhaseToken(phase string) bool {
	return phase != AllRunPhases && runPhaseToken.MatchString(phase)
}

// validRunPhaseCode tells whether a reason or a warning is a code of
// study-service (longer than a phase name).
func validRunPhaseCode(code string) bool {
	return runPhaseCodeMax.MatchString(code)
}

// RunPhaseRequiredError refuses a run on hand-picked series of a model with
// procedure phases that does not declare its phase. Phases is the list to
// choose from, nil when study-service could not give it.
type RunPhaseRequiredError struct {
	Phases []ViewerRunPhaseOption
}

func (*RunPhaseRequiredError) Error() string { return apiError.PhaseRequired }

// WellFormedPhaseSuggestion tells whether study-service's answer lists the
// model's phases: a list (possibly empty) whose every entry has a valid name.
func WellFormedPhaseSuggestion(answer StudyServicePhaseSuggestion) bool {
	if answer.Phases == nil {
		return false
	}
	for _, option := range answer.Phases {
		if !ValidRunPhaseToken(strings.TrimSpace(option.Phase)) {
			return false
		}
	}
	return true
}

// ViewerRunPhaseSuggestionOf keeps what the viewer shows of study-service's
// answer: the phases with a valid name, and the suggestion when it is one of
// them.
func ViewerRunPhaseSuggestionOf(answer StudyServicePhaseSuggestion) ViewerRunPhaseSuggestion {
	result := ViewerRunPhaseSuggestion{Phases: []ViewerRunPhaseOption{}}
	known := map[string]bool{}
	for _, option := range answer.Phases {
		phase := strings.TrimSpace(option.Phase)
		if !ValidRunPhaseToken(phase) || known[phase] {
			continue
		}
		known[phase] = true
		label := option.Label
		if !json.Valid(label) {
			label = nil
		}
		warning := ""
		if option.Warning != nil && validRunPhaseCode(strings.TrimSpace(*option.Warning)) {
			warning = strings.TrimSpace(*option.Warning)
		}
		result.Phases = append(result.Phases, ViewerRunPhaseOption{Phase: phase, Label: label, Warning: warning})
	}
	if reason := strings.TrimSpace(answer.Reason); validRunPhaseCode(reason) {
		result.Reason = reason
	}
	if answer.SuggestedPhase != nil {
		if suggested := strings.TrimSpace(*answer.SuggestedPhase); known[suggested] {
			result.SuggestedPhase = &suggested
		}
	}
	return result
}
