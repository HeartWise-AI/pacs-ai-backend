package entity

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type InferenceIngestionProcessingRunTrigger string
type InferenceIngestionProcessingRunPhase string
type InferenceIngestionProcessingRunOutcome string

const (
	InferenceIngestionProcessingRunTriggerAuto            InferenceIngestionProcessingRunTrigger = "AUTO"
	InferenceIngestionProcessingRunTriggerManualReprocess InferenceIngestionProcessingRunTrigger = "MANUAL_REPROCESS"
	InferenceIngestionProcessingRunTriggerLegacyImport    InferenceIngestionProcessingRunTrigger = "LEGACY_IMPORT"
	// InferenceIngestionProcessingRunTriggerViewerRequest is a single-model run
	// requested from the image viewer. Unlike study-wide runs it may coexist with
	// other active runs for the same study; uniqueness is per study and model.
	InferenceIngestionProcessingRunTriggerViewerRequest InferenceIngestionProcessingRunTrigger = "VIEWER_REQUEST"
)

// IsUserRequested reports whether the run was explicitly requested by a user
// and therefore uses strict execution correlation and user quota accounting.
func (trigger InferenceIngestionProcessingRunTrigger) IsUserRequested() bool {
	return trigger == InferenceIngestionProcessingRunTriggerManualReprocess ||
		trigger == InferenceIngestionProcessingRunTriggerViewerRequest
}

const (
	InferenceIngestionProcessingRunPhaseQueued     InferenceIngestionProcessingRunPhase = "QUEUED"
	InferenceIngestionProcessingRunPhaseProcessing InferenceIngestionProcessingRunPhase = "PROCESSING"
	InferenceIngestionProcessingRunPhaseTerminal   InferenceIngestionProcessingRunPhase = "TERMINAL"
)

const (
	InferenceIngestionProcessingRunOutcomeSuccess          InferenceIngestionProcessingRunOutcome = "SUCCESS"
	InferenceIngestionProcessingRunOutcomeSuccessWithSkips InferenceIngestionProcessingRunOutcome = "SUCCESS_WITH_SKIPS"
	InferenceIngestionProcessingRunOutcomePartialSuccess   InferenceIngestionProcessingRunOutcome = "PARTIAL_SUCCESS"
	InferenceIngestionProcessingRunOutcomeNoResult         InferenceIngestionProcessingRunOutcome = "NO_RESULT"
	InferenceIngestionProcessingRunOutcomeFailed           InferenceIngestionProcessingRunOutcome = "FAILED"
	InferenceIngestionProcessingRunOutcomeCancelled        InferenceIngestionProcessingRunOutcome = "CANCELLED"
)

// InferenceIngestionProcessingRunAttentionReason describes why a run needs operator attention.
type InferenceIngestionProcessingRunAttentionReason struct {
	Code    string  `json:"code"`
	Message *string `json:"message,omitempty"`
	// StudyServiceJobIDs names, for STUDY_SERVICE_JOB_MISSING, the
	// study-service jobs found missing, so only those executions are treated
	// as lost; other queued executions of the run are still waiting normally.
	StudyServiceJobIDs []string `json:"studyServiceJobIds,omitempty"`
}

// InferenceIngestionProcessingRunAttentionReasons maps the run attention JSONB column.
type InferenceIngestionProcessingRunAttentionReasons []InferenceIngestionProcessingRunAttentionReason

// Scan implements sql.Scanner for PostgreSQL JSONB values.
func (reasons *InferenceIngestionProcessingRunAttentionReasons) Scan(value interface{}) error {
	if value == nil {
		*reasons = InferenceIngestionProcessingRunAttentionReasons{}
		return nil
	}

	var data []byte
	switch typed := value.(type) {
	case []byte:
		data = typed
	case string:
		data = []byte(typed)
	default:
		return fmt.Errorf("unsupported attention reasons value type %T", value)
	}

	if len(data) == 0 {
		*reasons = InferenceIngestionProcessingRunAttentionReasons{}
		return nil
	}

	return json.Unmarshal(data, reasons)
}

// Value implements driver.Valuer for PostgreSQL JSONB values.
func (reasons InferenceIngestionProcessingRunAttentionReasons) Value() (driver.Value, error) {
	if reasons == nil {
		reasons = InferenceIngestionProcessingRunAttentionReasons{}
	}
	return json.Marshal(reasons)
}

// InferenceIngestionProcessingRun represents one distinct study-processing attempt.
type InferenceIngestionProcessingRun struct {
	ID                string
	TenantID          string                                 `db:"tenant_id"`
	StudyInstanceUID  string                                 `db:"study_instance_uid"`
	RunNumber         int                                    `db:"run_number"`
	RunTrigger        InferenceIngestionProcessingRunTrigger `db:"run_trigger"`
	RequestedByUserID *string                                `db:"requested_by_user_id"`
	// CancelledByUserID and CancelledAt record a user cancellation of the
	// executions that had not started computing. They stay set for the life
	// of the run, whatever its final outcome.
	CancelledByUserID          *string                                         `db:"cancelled_by_user_id"`
	CancelledAt                *time.Time                                      `db:"cancelled_at"`
	Phase                      InferenceIngestionProcessingRunPhase            `db:"phase"`
	Outcome                    *InferenceIngestionProcessingRunOutcome         `db:"outcome"`
	AttentionRequired          bool                                            `db:"attention_required"`
	AttentionReasons           InferenceIngestionProcessingRunAttentionReasons `db:"attention_reasons"`
	Version                    int64                                           `db:"version"`
	ReconciliationFailureCount int                                             `db:"reconciliation_failure_count"`
	LastReconciliationAt       *time.Time                                      `db:"last_reconciliation_at"`
	StartedAt                  *time.Time                                      `db:"started_at"`
	CompletedAt                *time.Time                                      `db:"completed_at"`
	CreatedAt                  time.Time                                       `db:"created_at"`
	UpdatedAt                  time.Time                                       `db:"updated_at"`
}

// IsUserCancelled reports whether a user cancelled the run's waiting executions.
func (entity *InferenceIngestionProcessingRun) IsUserCancelled() bool {
	return entity.CancelledAt != nil
}

// skipRetryRunIDPrefix marks the runs opened for a study-service job that runs a
// skipped study again. Migration 000030 leaves them out of the
// one-open-run-per-study index by this prefix.
const skipRetryRunIDPrefix = "skip-retry-"

// SkipRetryRunID is the ID of the run of a study-service job that retries a
// skipped one: one job, one run, however often the job is reported. Run IDs are
// unique across tenants, so the tenant is part of what it derives from: a job ID
// reported for one tenant can never take the run of another.
func SkipRetryRunID(tenantID, studyServiceJobID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tenantID) + "\x1f" + strings.TrimSpace(studyServiceJobID)))
	return skipRetryRunIDPrefix + hex.EncodeToString(sum[:16])
}

// IsSkipRetry reports whether study-service started the run by itself for a
// skipped study. Its job does not know the run; they are bound by the job ID.
func (entity *InferenceIngestionProcessingRun) IsSkipRetry() bool {
	return strings.HasPrefix(entity.ID, skipRetryRunIDPrefix)
}

// GetModelName returns the PostgreSQL table name for processing runs.
func (entity *InferenceIngestionProcessingRun) GetModelName() string {
	return "ingestion_processing_runs"
}
