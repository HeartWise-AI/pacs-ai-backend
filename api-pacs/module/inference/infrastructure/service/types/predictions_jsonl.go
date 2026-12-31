package types

import (
	"encoding/json"
	"time"

	"api-pacs/module/inference/domain/entity"
)

// PredictionsJSONLFormat names the line format of the JSON Lines export.
const PredictionsJSONLFormat = "pacs-ai-predictions-jsonl/1"

// PredictionsJSONLOptions are the options of the JSON Lines export.
type PredictionsJSONLOptions struct {
	// IncludeResults adds the stored result of each completed execution.
	IncludeResults bool
}

// PredictionJSONLLine is one model execution in the JSON Lines export. It
// carries no MRN, name, birth date, raw Study Instance UID or accession
// number: patient, study, accession, run and execution are pseudonyms
// (HMAC-SHA256 keyed by PACS_AI_EXPORT_PSEUDONYM_KEY and the tenant).
type PredictionJSONLLine struct {
	Record             string  `json:"record"`
	PatientPseudonym   *string `json:"patient_pseudonym"`
	StudyPseudonym     string  `json:"study_pseudonym"`
	AccessionPseudonym *string `json:"accession_pseudonym"`
	RunPseudonym       string  `json:"run_pseudonym"`
	ExecutionPseudonym string  `json:"execution_pseudonym"`
	Modality           *string `json:"modality"`
	// ExamDate is the study date only (YYYY-MM-DD).
	ExamDate     *string `json:"exam_date"`
	ModelName    string  `json:"model_name"`
	ModelVersion *string `json:"model_version"`
	// ModelID is the model-info modelId, null when it cannot be resolved.
	ModelID *string `json:"model_id"`
	// RunLabels are the canonical label codes the platform set on the run
	// (e.g. DIAGNOSTIC); free-text user labels are never exported. Null when
	// the labels could not be read.
	RunLabels []string `json:"run_labels"`
	// RunPhase is the procedure phase the execution was dispatched for (the
	// export holds diagnostic ones only). EffectiveRunPhase is the one its
	// result counts as: a person's label wins. Null when study-service did
	// not say it.
	RunPhase          string  `json:"run_phase"`
	EffectiveRunPhase *string `json:"effective_run_phase"`
	Status            string  `json:"status"`
	// RunOutcome is the stored outcome of the run, null while it is active.
	RunOutcome *entity.InferenceIngestionProcessingRunOutcome `json:"run_outcome"`
	// Trigger is auto or manual; TriggerDetail is the stored run trigger.
	Trigger         string     `json:"trigger"`
	TriggerDetail   string     `json:"trigger_detail"`
	RunNumber       int        `json:"run_number"`
	SkipReasonCode  *string    `json:"skip_reason_code"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at"`
	CompletedAt     *time.Time `json:"completed_at"`
	DurationSeconds *float64   `json:"duration_seconds"`
	// Result holds the predictions and diagnosis of the stored result of a
	// completed execution; ResultStatus says why it is null otherwise.
	Result       json.RawMessage `json:"result"`
	ResultStatus string          `json:"result_status"`
}

// Result statuses of a JSON Lines line.
const (
	PredictionResultIncluded     = "included"
	PredictionResultNotRequested = "not_requested"
	PredictionResultNotCompleted = "not_completed"
	PredictionResultUnavailable  = "unavailable"
	PredictionResultUnrecognized = "unrecognized"
	// PredictionResultOtherPhase: the run is not a diagnostic reading
	// (effective_run_phase): its predictions are not exported as one.
	PredictionResultOtherPhase = "other_phase"
)

// PredictionsJSONLSummary is the last line of a complete JSON Lines export.
// A file without it was cut short (connection lost or server error).
type PredictionsJSONLSummary struct {
	Record      string    `json:"record"`
	Format      string    `json:"format"`
	Rows        int       `json:"rows"`
	Exams       int       `json:"exams"`
	Truncated   bool      `json:"truncated"`
	MaxExams    int       `json:"max_exams"`
	MaxRows     int       `json:"max_rows"`
	GeneratedAt time.Time `json:"generated_at"`
	// CohortID, CohortVersion and CohortFrozenAt are set by the export of a
	// research cohort only: version 0 is the live definition, N > 0 the
	// frozen membership N (frozen at CohortFrozenAt).
	CohortID       *string    `json:"cohort_id,omitempty"`
	CohortVersion  *int       `json:"cohort_version,omitempty"`
	CohortFrozenAt *time.Time `json:"cohort_frozen_at,omitempty"`
}
