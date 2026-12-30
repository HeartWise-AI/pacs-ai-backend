package entity

import (
	"fmt"
	"strings"
	"time"
)

type InferenceIngestionProcessingJobStatus string
type InferenceIngestionProcessingJobSkipReasonCode string

const (
	InferenceIngestionProcessingJobStatusPending   InferenceIngestionProcessingJobStatus = "pending"
	InferenceIngestionProcessingJobStatusQueued    InferenceIngestionProcessingJobStatus = "queued"
	InferenceIngestionProcessingJobStatusRunning   InferenceIngestionProcessingJobStatus = "running"
	InferenceIngestionProcessingJobStatusCompleted InferenceIngestionProcessingJobStatus = "completed"
	InferenceIngestionProcessingJobStatusFailed    InferenceIngestionProcessingJobStatus = "failed"
	InferenceIngestionProcessingJobStatusSkipped   InferenceIngestionProcessingJobStatus = "skipped"
	InferenceIngestionProcessingJobStatusCancelled InferenceIngestionProcessingJobStatus = "cancelled"
)

// IsValid reports whether the status is part of the processing-execution contract.
func (status InferenceIngestionProcessingJobStatus) IsValid() bool {
	switch status {
	case InferenceIngestionProcessingJobStatusPending,
		InferenceIngestionProcessingJobStatusQueued,
		InferenceIngestionProcessingJobStatusRunning,
		InferenceIngestionProcessingJobStatusCompleted,
		InferenceIngestionProcessingJobStatusFailed,
		InferenceIngestionProcessingJobStatusSkipped,
		InferenceIngestionProcessingJobStatusCancelled:
		return true
	default:
		return false
	}
}

// ParseInferenceIngestionProcessingJobStatus normalizes an external status and validates it.
func ParseInferenceIngestionProcessingJobStatus(value string) (InferenceIngestionProcessingJobStatus, bool) {
	status := InferenceIngestionProcessingJobStatus(strings.ToLower(strings.TrimSpace(value)))
	return status, status.IsValid()
}

// IsTerminal reports whether no later non-replayed transition is allowed.
func (status InferenceIngestionProcessingJobStatus) IsTerminal() bool {
	switch status {
	case InferenceIngestionProcessingJobStatusCompleted,
		InferenceIngestionProcessingJobStatusFailed,
		InferenceIngestionProcessingJobStatusSkipped,
		InferenceIngestionProcessingJobStatusCancelled:
		return true
	default:
		return false
	}
}

// CanTransitionTo applies the authoritative execution-state machine.
// Equal valid statuses are accepted as idempotent replays.
func (status InferenceIngestionProcessingJobStatus) CanTransitionTo(next InferenceIngestionProcessingJobStatus) bool {
	if !status.IsValid() || !next.IsValid() {
		return false
	}
	if status == next {
		return true
	}

	// Terminal callbacks are authoritative and may arrive without the optional
	// running event. A running callback may arrive before the gateway has
	// recorded that the dispatch was accepted, or when it never could.
	switch status {
	case InferenceIngestionProcessingJobStatusPending:
		return next == InferenceIngestionProcessingJobStatusQueued ||
			next == InferenceIngestionProcessingJobStatusRunning ||
			next == InferenceIngestionProcessingJobStatusCompleted ||
			next == InferenceIngestionProcessingJobStatusSkipped ||
			next == InferenceIngestionProcessingJobStatusFailed ||
			next == InferenceIngestionProcessingJobStatusCancelled
	case InferenceIngestionProcessingJobStatusQueued:
		return next == InferenceIngestionProcessingJobStatusRunning ||
			next == InferenceIngestionProcessingJobStatusCompleted ||
			next == InferenceIngestionProcessingJobStatusFailed ||
			next == InferenceIngestionProcessingJobStatusCancelled ||
			next == InferenceIngestionProcessingJobStatusSkipped
	case InferenceIngestionProcessingJobStatusRunning:
		return next == InferenceIngestionProcessingJobStatusCompleted ||
			next == InferenceIngestionProcessingJobStatusFailed ||
			next == InferenceIngestionProcessingJobStatusCancelled ||
			next == InferenceIngestionProcessingJobStatusSkipped
	default:
		return false
	}
}

const (
	InferenceIngestionProcessingJobSkipReasonNoUsableDICOM         InferenceIngestionProcessingJobSkipReasonCode = "NO_USABLE_DICOM"
	InferenceIngestionProcessingJobSkipReasonUnsupportedModality   InferenceIngestionProcessingJobSkipReasonCode = "UNSUPPORTED_MODALITY"
	InferenceIngestionProcessingJobSkipReasonRequiredSeriesMissing InferenceIngestionProcessingJobSkipReasonCode = "REQUIRED_SERIES_MISSING"
	InferenceIngestionProcessingJobSkipReasonModelNotApplicable    InferenceIngestionProcessingJobSkipReasonCode = "MODEL_NOT_APPLICABLE"
	InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet    InferenceIngestionProcessingJobSkipReasonCode = "PREREQUISITE_NOT_MET"
	InferenceIngestionProcessingJobSkipReasonModelDisabled         InferenceIngestionProcessingJobSkipReasonCode = "MODEL_DISABLED"
	InferenceIngestionProcessingJobSkipReasonInputQCFailed         InferenceIngestionProcessingJobSkipReasonCode = "INPUT_QC_FAILED"
	// InferenceIngestionProcessingJobSkipReasonExpiredNeverRan is set by the
	// gateway, not by study-service: an automatic execution that was still
	// pending or queued when the expiry of automatic runs closed it.
	InferenceIngestionProcessingJobSkipReasonExpiredNeverRan InferenceIngestionProcessingJobSkipReasonCode = "EXPIRED_NEVER_RAN"
)

// InferenceIngestionProcessingJobSkipReason describes why an expected model did not run.
type InferenceIngestionProcessingJobSkipReason struct {
	Code    InferenceIngestionProcessingJobSkipReasonCode `json:"code"`
	Message *string                                       `json:"message,omitempty"`
}

// IsValid reports whether the code is part of the supported skip-reason contract.
func (code InferenceIngestionProcessingJobSkipReasonCode) IsValid() bool {
	switch code {
	case InferenceIngestionProcessingJobSkipReasonNoUsableDICOM,
		InferenceIngestionProcessingJobSkipReasonUnsupportedModality,
		InferenceIngestionProcessingJobSkipReasonRequiredSeriesMissing,
		InferenceIngestionProcessingJobSkipReasonModelNotApplicable,
		InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet,
		InferenceIngestionProcessingJobSkipReasonModelDisabled,
		InferenceIngestionProcessingJobSkipReasonInputQCFailed,
		InferenceIngestionProcessingJobSkipReasonExpiredNeverRan:
		return true
	default:
		return false
	}
}

// ParseInferenceIngestionProcessingJobSkipReasonCode normalizes an external code and validates it.
func ParseInferenceIngestionProcessingJobSkipReasonCode(value string) (InferenceIngestionProcessingJobSkipReasonCode, bool) {
	code := InferenceIngestionProcessingJobSkipReasonCode(strings.ToUpper(strings.TrimSpace(value)))
	return code, code.IsValid()
}

// NewInferenceIngestionProcessingJobSkipReason creates a validated structured skip reason.
func NewInferenceIngestionProcessingJobSkipReason(codeValue string, message *string) (InferenceIngestionProcessingJobSkipReason, error) {
	code, ok := ParseInferenceIngestionProcessingJobSkipReasonCode(codeValue)
	if !ok {
		return InferenceIngestionProcessingJobSkipReason{}, fmt.Errorf("invalid processing job skip reason code %q", strings.TrimSpace(codeValue))
	}

	var normalizedMessage *string
	if message != nil {
		trimmed := strings.TrimSpace(*message)
		if trimmed != "" {
			normalizedMessage = &trimmed
		}
	}
	return InferenceIngestionProcessingJobSkipReason{Code: code, Message: normalizedMessage}, nil
}

// InferenceIngestionProcessingJob holds per-model processing state for an ingestion candidate.
type InferenceIngestionProcessingJob struct {
	ID              string
	ProcessingRunID *string `db:"processing_run_id"`
	CandidateID     string  `db:"candidate_id"`
	TenantID        string  `db:"tenant_id"`
	ModelName       string  `db:"model_name"`
	ModelVersion    *string `db:"model_version"`
	Modality        *string `db:"modality"`
	// ProcedurePhase is the procedure phase of the execution ("diagnostic",
	// "post_pci"); empty reads as diagnostic. Set when the execution is
	// created: a viewer run on chosen series is of the phase the user declared.
	ProcedurePhase string `db:"procedure_phase"`
	// ExamCoverage says what of its exam the run was sent (ExamCoverage):
	// the result of the execution is final only if it says "whole". Nil:
	// the execution was made while runs on a partial exam were off.
	ExamCoverage      *ExamCoverage `db:"exam_coverage"`
	Status            InferenceIngestionProcessingJobStatus
	StudyServiceJobID *string                                        `db:"study_service_job_id"`
	ErrorMessage      *string                                        `db:"error_message"`
	SkipReasonCode    *InferenceIngestionProcessingJobSkipReasonCode `db:"skip_reason_code"`
	SkipReasonMessage *string                                        `db:"skip_reason_message"`
	LastEventID       *string                                        `db:"last_event_id"`
	LastEventSequence *int64                                         `db:"last_event_sequence"`
	StartedAt         *time.Time                                     `db:"started_at"`
	CompletedAt       *time.Time                                     `db:"completed_at"`
	CreatedAt         time.Time                                      `db:"created_at"`
	UpdatedAt         time.Time                                      `db:"updated_at"`
}

// DiagnosticProcedurePhase is the phase of an execution that names none.
const DiagnosticProcedurePhase = "diagnostic"

// Diagnostic reports whether the execution is of the diagnostic phase: the
// only one whose result stands as the model's result for the exam.
func (entity *InferenceIngestionProcessingJob) Diagnostic() bool {
	phase := strings.TrimSpace(entity.ProcedurePhase)
	return phase == "" || phase == DiagnosticProcedurePhase
}

// HasStudyServiceJob reports whether the execution was handed to study-service.
func (entity *InferenceIngestionProcessingJob) HasStudyServiceJob() bool {
	return entity.StudyServiceJobID != nil && strings.TrimSpace(*entity.StudyServiceJobID) != ""
}

// IsExpiredNeverRan reports whether the expiry of automatic runs closed the execution.
func (entity *InferenceIngestionProcessingJob) IsExpiredNeverRan() bool {
	return entity.Status == InferenceIngestionProcessingJobStatusSkipped && entity.SkipReasonCode != nil &&
		*entity.SkipReasonCode == InferenceIngestionProcessingJobSkipReasonExpiredNeverRan
}

// IsCancellableBeforeCompute reports whether a user cancellation may end the
// execution: it must not have started computing. A pending execution, or a
// queued one that was never handed to study-service, qualifies. There is no
// way to withdraw a job study-service has accepted, so a dispatched execution
// is left to finish and record its result; the exception is a dispatched
// queued execution study-service no longer knows (studyServiceJobMissing),
// which would otherwise wait forever.
func (entity *InferenceIngestionProcessingJob) IsCancellableBeforeCompute(studyServiceJobMissing bool) bool {
	switch entity.Status {
	case InferenceIngestionProcessingJobStatusPending:
		return true
	case InferenceIngestionProcessingJobStatusQueued:
		return !entity.HasStudyServiceJob() || studyServiceJobMissing
	default:
		return false
	}
}

// GetSkipReason returns the job's structured skip reason when a valid code is present.
func (entity *InferenceIngestionProcessingJob) GetSkipReason() *InferenceIngestionProcessingJobSkipReason {
	if entity.SkipReasonCode == nil || !entity.SkipReasonCode.IsValid() {
		return nil
	}
	return &InferenceIngestionProcessingJobSkipReason{
		Code:    *entity.SkipReasonCode,
		Message: entity.SkipReasonMessage,
	}
}

// GetModelName returns the model name of inference ingestion processing job entity that can be used for naming schemas.
func (entity *InferenceIngestionProcessingJob) GetModelName() string {
	return "ingestion_processing_jobs"
}
