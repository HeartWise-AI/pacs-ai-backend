package types

import (
	"encoding/json"
	"time"

	"api-pacs/module/inference/domain/entity"
)

// GetStudyLatestModelResults scopes the viewer's latest-results lookup to the
// authenticated tenant.
type GetStudyLatestModelResults struct {
	TenantID         string
	StudyInstanceUID string
	// Modality optionally filters by study-service modality (e.g. "angiogram").
	Modality string
	// Label optionally keeps only runs carrying it (case-insensitive): per
	// model, the best labelled run and the labelled runs.
	Label string
	// Phases is the viewer's ?phases=: only "all" (AllRunPhases) asks for the
	// result of every procedure phase; anything else is the diagnostic phase,
	// with the request and the response of before procedure phases.
	Phases string
}

const (
	// AllRunPhases asks latest results for every procedure phase.
	AllRunPhases = "all"
	// DefaultRunPhase is the phase of a run that names none.
	DefaultRunPhase = "diagnostic"
	// PostPCIRunPhase is the phase of a run on the images from after a PCI.
	PostPCIRunPhase = "post_pci"
)

// StudyLatestModelResult joins one study-service latest result with the
// tenant's model registrations and processing runs.
type StudyLatestModelResult struct {
	// ExamCoverage is what the run was sent of its exam (entity.ExamCoverage),
	// on the result and on every listed run: a result is final only if it
	// says "whole". Absent: made while runs on a partial exam were off.
	ExamCoverage *entity.ExamCoverage `json:"examCoverage,omitempty"`
	ModelName    string               `json:"modelName"`
	ModelVersion *string              `json:"modelVersion"`
	// Modality is study-service's stored value (e.g. "angiogram"), unchanged.
	Modality string `json:"modality"`
	// ModelID is the tenant's Firestore model registration ID when one matches.
	ModelID *string `json:"modelId"`
	// ArtifactModelID is the model-info modelId (what /model/proxy/available returns as ModelID).
	ArtifactModelID   *string                                        `json:"artifactModelId"`
	ContainerID       *string                                        `json:"containerId"`
	RunID             *string                                        `json:"runId"`
	ExecutionID       *string                                        `json:"executionId"`
	StudyServiceJobID string                                         `json:"studyServiceJobId"`
	CompletedAt       *string                                        `json:"completedAt"`
	Trigger           *entity.InferenceIngestionProcessingRunTrigger `json:"trigger"`
	SelectedViews     json.RawMessage                                `json:"selectedViews"`
	ReportAvailable   bool                                           `json:"reportAvailable"`
	// DispatchSeriesInstanceUIDs is study-service's value, unchanged: the
	// series the run was dispatched with, or null when it recorded none (the
	// run used every series of the modality). Omitted when study-service does
	// not report it, so "unknown" stays distinct from "every series".
	DispatchSeriesInstanceUIDs json.RawMessage `json:"dispatchSeriesInstanceUIDs,omitempty"`
	// InputVideoCount and EligibleVideoCount are the videos the run was given
	// and the ones it could use; omitted when the run recorded none.
	InputVideoCount    *int `json:"inputVideoCount,omitempty"`
	EligibleVideoCount *int `json:"eligibleVideoCount,omitempty"`
	// Runs lists the model's completed runs for the study, newest first, the
	// reported one included, so the viewer can show a run other than the
	// default (for example the rerun the user has just requested). Omitted
	// when study-service does not list runs. Listed runs have no Runs.
	Runs []StudyLatestModelResult `json:"runs,omitempty"`
	// BestRun is set on listed runs only: true for the run reported as the
	// result (the one a person chose; else most eligible videos, the newest
	// on a tie or unknown count).
	BestRun *bool `json:"bestRun,omitempty"`
	// Labels are the run's labels as typed, oldest first (PACS-447).
	Labels []string `json:"labels"`
	// SelectedBy says what made the run the model's result: "person" (then
	// Choice says who, when, and whether a newer run exists) or "rule". On a
	// listed run that is not the result, and from an older study-service,
	// both are omitted.
	SelectedBy *string    `json:"selectedBy,omitempty"`
	Choice     *RunChoice `json:"choice,omitempty"`
	// LabelConflict: people's labels name both phases (DIAGNOSTIC and
	// POST-PCI); the run then counts as its own phase says.
	LabelConflict *bool `json:"labelConflict,omitempty"`
	// StoredRunPhase and PhaseSource are sent with RunPhase: the phase of
	// the dispatch, and "label" when a person's label gave RunPhase.
	StoredRunPhase string `json:"storedRunPhase,omitempty"`
	PhaseSource    string `json:"phaseSource,omitempty"`
	// RunPhase and PhasePlan are sent only to a request with ?phases=all, and
	// for the runs of another phase asked for by its label (?label=POST-PCI).
	// RunPhase is the run's procedure phase ("diagnostic" when study-service
	// names none); PhasePlan is study-service's phase plan object, unchanged,
	// omitted when it sent none or names another phase. With every phase a model has one result per
	// phase: a result is identified by its studyServiceJobId, not its model.
	RunPhase  string          `json:"runPhase,omitempty"`
	PhasePlan json.RawMessage `json:"phasePlan,omitempty"`
}

// StudyLatestModelResults is the viewer latest-results response.
type StudyLatestModelResults struct {
	StudyInstanceUID string                   `json:"studyInstanceUID"`
	Results          []StudyLatestModelResult `json:"results"`
	// NotShown lists the models without a result to show, and why. Omitted
	// when there is none, and with a label filter.
	NotShown []StudyNotShownModel `json:"notShown,omitempty"`
	// Label is the label the results were restricted to; omitted without one.
	Label *string `json:"label,omitempty"`
}

// StudyNotShownModel is a StudyServiceNotShown with the tenant's registration
// of its model, named as on a result.
type StudyNotShownModel struct {
	StudyServiceNotShown
	ModelID         *string `json:"modelId"`
	ArtifactModelID *string `json:"artifactModelId"`
	ContainerID     *string `json:"containerId"`
}

// GetProcessingRunExecutionReport scopes a report render to one tenant execution.
type GetProcessingRunExecutionReport struct {
	TenantID    string
	RunID       string
	ExecutionID string
	// Language asks for the report in "en" or "fr"; "" is the model's default.
	Language string
	// AllowModel, when set, must accept the result's model-info modelId
	// (custom-role model access); otherwise the call is ForbiddenAccess.
	AllowModel func(modelID string) bool
}

// GetStudyJobReport scopes a legacy report render (no run/execution IDs) to
// one tenant study and study-service job.
type GetStudyJobReport struct {
	TenantID          string
	StudyInstanceUID  string
	StudyServiceJobID string
	// Language asks for the report in "en" or "fr"; "" is the model's default.
	Language string
	// AllowModel, when set, must accept the result's model-info modelId
	// (custom-role model access); otherwise the call is ForbiddenAccess.
	AllowModel func(modelID string) bool
}

// GetStudyJobResult scopes a stored-result read of one study-service job (no
// run/execution IDs) to one tenant study.
type GetStudyJobResult struct {
	TenantID          string
	StudyInstanceUID  string
	StudyServiceJobID string
	// AllowModel, when set, must accept the result's model-info modelId
	// (custom-role model access); otherwise the call is ForbiddenAccess.
	AllowModel func(modelID string) bool
}

// StudyJobResult is the stored result JSON of one completed study-service job.
type StudyJobResult struct {
	StudyServiceJobID string          `json:"studyServiceJobId"`
	StudyInstanceUID  string          `json:"studyInstanceUID"`
	ModelName         string          `json:"modelName"`
	ModelVersion      *string         `json:"modelVersion"`
	Status            string          `json:"status"`
	CompletedAt       *time.Time      `json:"completedAt"`
	Result            json.RawMessage `json:"result"`
	// Diagnostic is true for a run of the diagnostic phase whose plan names
	// no other (also a job of a study-service that predates phases). Not
	// sent: the route's response is the one of before phases.
	Diagnostic bool `json:"-"`
	// ExamCoverage is what study-service says the job was run on
	// (entity.ExamCoverage): the result is final only if it says "whole",
	// or says nothing (a job of before runs on a partial exam).
	ExamCoverage *entity.ExamCoverage `json:"examCoverage,omitempty"`
}

// ModelReport is a re-rendered HTML report.
type ModelReport struct {
	HTMLBase64   string `json:"htmlBase64"`
	ContentType  string `json:"contentType"`
	ModelVersion string `json:"modelVersion,omitempty"`
}

// CreateViewerModelRun requests one single-model managed run from the viewer.
type CreateViewerModelRun struct {
	TenantID         string
	UserID           string
	StudyInstanceUID string
	// ModelRef is the Firestore registration ID; the container ID or the
	// model-info modelId are accepted as fallbacks.
	ModelRef string
	// SeriesInstanceUIDs is the series the user picked in the viewer. They are
	// sent to study-service as series_instance_uids and the run uses exactly
	// those; empty lets study-service use every series of the modality.
	SeriesInstanceUIDs []string
	// Modality is an optional DICOM modality (e.g. "XA") for multi-modality models.
	Modality string
	// RunPhase is the procedure phase the user declared for the picked series
	// ("post_pci"); empty lets study-service decide, as before. It is refused
	// without picked series.
	RunPhase string
	// Origin is what in the viewer started the run (viewer-request,
	// upload-autorun, wake-run), recorded in the AI usage log.
	Origin string
}

// CreateViewerModelRunResult describes the created run and its single execution.
type CreateViewerModelRunResult struct {
	Run          entity.InferenceIngestionProcessingRun
	Execution    entity.InferenceIngestionProcessingJob
	ModelID      string
	ModelName    string
	ModelVersion string
}

// DeriveUpstreamInputs previews the form values a model computes from the
// stored results of the runs the user picked (docs/upstream-model-inputs.md).
type DeriveUpstreamInputs struct {
	TenantID         string
	StudyInstanceUID string
	ModelRef         string
	UpstreamRuns     map[string]string
	AllowModel       func(modelID string) bool
}
