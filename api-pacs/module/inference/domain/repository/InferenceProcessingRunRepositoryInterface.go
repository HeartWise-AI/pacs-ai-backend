package repository

import (
	"context"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// InferenceProcessingRunRepositoryInterface owns transactional processing-run persistence.
type InferenceProcessingRunRepositoryInterface interface {
	// ApplyProcessingRunExecutionTransition atomically applies one execution event and recalculates its run.
	// It is the only way to change the status of a stored execution.
	ApplyProcessingRunExecutionTransition(ctx context.Context, data types.ApplyInferenceIngestionProcessingTransition) (types.ApplyInferenceIngestionProcessingTransitionResult, error)
	// CreateProcessingRun atomically allocates the next study-local run number and inserts the run.
	CreateProcessingRun(ctx context.Context, data types.CreateInferenceIngestionProcessingRun) (entity.InferenceIngestionProcessingRun, error)
	// CreateProcessingRunPlan atomically freezes a run and its expected executions.
	// Automatic requests reuse the active plan; manual requests conflict while a run is active.
	CreateProcessingRunPlan(ctx context.Context, data types.CreateInferenceIngestionProcessingRunPlan) (types.CreateInferenceIngestionProcessingRunPlanResult, error)
	// ClaimExecutionForDispatch is called before an execution of a study-wide
	// run is sent, under the study's lock, the one a viewer run is created
	// under. It refuses with RunAlreadyActive while a viewer run of the same
	// model and procedure phase is active on the study, with DispatchUnderWay
	// when another path claimed the execution and has not sent it yet, and
	// with DuplicateRecord when it was sent. A claim nobody finished (the
	// process that took it stopped) is taken over once it is older than
	// DispatchClaimLifetime by the clock of the database, the only clock the
	// claims are read by: the processes' own clocks play no part.
	// Otherwise the claim is stored with its Token in one statement:
	// from then on no other path sends the execution, and a viewer run of
	// that model is refused. Of all of them, one runs.
	// FinishExecutionDispatch must follow, whatever happened.
	ClaimExecutionForDispatch(ctx context.Context, data types.ClaimExecutionForDispatch) error
	// FinishExecutionDispatch ends the claim that holds data.Token, and no
	// other: completed when the execution was sent, removed when it was not
	// (it may be claimed again at once). A claim that was taken over
	// meanwhile is its new holder's: nothing changes, and MissingRecord is
	// returned. A claim that is never finished (the process stopped) may be
	// taken over after DispatchClaimLifetime; a completed one never.
	FinishExecutionDispatch(ctx context.Context, data types.ClaimExecutionForDispatch, sent bool) error
	// ViewerRunActiveForModel reports whether a viewer run of the model is
	// active on the study.
	ViewerRunActiveForModel(ctx context.Context, tenantID, studyInstanceUID, modelName string) (bool, error)
	// OpenSkipRetryRun opens, or finds, the run of a study-service job that runs a skipped execution again.
	OpenSkipRetryRun(ctx context.Context, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error)
	// ListIngestionTenants returns the tenants that have an ingestion job.
	ListIngestionTenants(ctx context.Context) ([]string, error)
	// SelectActiveProcessingRun returns the tenant-scoped non-terminal run for a study.
	SelectActiveProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error)
	// SelectProcessingRun returns one tenant-scoped processing run by ID.
	SelectProcessingRun(ctx context.Context, tenantID, processingRunID string) (entity.InferenceIngestionProcessingRun, error)
	// SelectLatestProcessingRun returns the newest tenant-scoped run for a study.
	SelectLatestProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error)
	// SelectLatestStudyWideProcessingRun returns the newest tenant-scoped run for a study, single-model viewer runs excluded.
	SelectLatestStudyWideProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error)
	// ListProcessingRunHistory returns tenant-scoped runs ordered newest first.
	ListProcessingRunHistory(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) ([]entity.InferenceIngestionProcessingRun, error)
	// ListProcessingRunHistoryPage returns bounded tenant-scoped history with has-more information.
	ListProcessingRunHistoryPage(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) (types.InferenceIngestionProcessingRunHistoryPage, error)
	// ListProcessingRunsForReconciliation returns bounded active stale or attention-required work.
	// Terminal history is never continuously polled.
	ListProcessingRunsForReconciliation(ctx context.Context, data types.ListInferenceIngestionProcessingRunsForReconciliation) ([]entity.InferenceIngestionProcessingRun, error)
	// ListNeverRanAutomaticProcessingRuns returns a bounded batch of old
	// automatic runs that are not finished and whose executions all never ran.
	ListNeverRanAutomaticProcessingRuns(ctx context.Context, data types.ListNeverRanAutomaticProcessingRuns) ([]entity.InferenceIngestionProcessingRun, error)
	// ExpireNeverRanProcessingRun atomically re-checks and closes one such run.
	// No row is deleted.
	ExpireNeverRanProcessingRun(ctx context.Context, data types.ExpireNeverRanProcessingRun) (types.ExpireNeverRanProcessingRunResult, error)
	// ListLegacyProcessingRunBackfillRows returns only run-less execution metadata needed by the read-only dry run.
	ListLegacyProcessingRunBackfillRows(ctx context.Context) ([]types.LegacyProcessingRunBackfillRow, error)
	// LoadLegacyProcessingRunVerificationSnapshot reads runs, executions, and orphans at one point in time.
	LoadLegacyProcessingRunVerificationSnapshot(ctx context.Context) (types.LegacyProcessingRunVerificationSnapshot, error)
	// ImportLegacyProcessingRun atomically creates and links one preflight-approved LEGACY_IMPORT study.
	ImportLegacyProcessingRun(ctx context.Context, data types.ImportLegacyProcessingRun) (types.ImportLegacyProcessingRunResult, error)
	// RollbackLegacyProcessingRun atomically unlinks executions before deleting one LEGACY_IMPORT run.
	RollbackLegacyProcessingRun(ctx context.Context, data types.RollbackLegacyProcessingRun) (types.RollbackLegacyProcessingRunResult, error)
	// RecordProcessingRunReconciliationAttempt atomically increments failures or resets them after success.
	RecordProcessingRunReconciliationAttempt(ctx context.Context, data types.RecordInferenceIngestionProcessingRunReconciliationAttempt) (entity.InferenceIngestionProcessingRun, error)
	// ListProcessingRunExecutions returns the expected model executions for a tenant-scoped run.
	ListProcessingRunExecutions(ctx context.Context, tenantID, processingRunID string) ([]entity.InferenceIngestionProcessingJob, error)
	// ListProcessingRunExecutionsByRunIDs loads executions for a bounded tenant-scoped history page.
	ListProcessingRunExecutionsByRunIDs(ctx context.Context, data types.ListInferenceIngestionProcessingRunExecutions) ([]entity.InferenceIngestionProcessingJob, error)
	// SelectProcessingRunExecution returns one exact tenant/run/candidate/model execution.
	SelectProcessingRunExecution(ctx context.Context, tenantID, processingRunID, candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error)
	// SelectProcessingRunExecutionByID returns one exact tenant/run/execution match.
	SelectProcessingRunExecutionByID(ctx context.Context, tenantID, processingRunID, executionID string) (entity.InferenceIngestionProcessingJob, error)
	// SelectReportStudy returns the study of the tenant's stored report that the given run, execution and
	// study-service job name together; missing when they do not belong together. Run or execution is required.
	SelectReportStudy(ctx context.Context, tenantID, processingRunID, executionID, studyServiceJobID string) (string, error)
	// UpdateProcessingRunAggregate applies an optimistic versioned aggregate update.
	UpdateProcessingRunAggregate(ctx context.Context, data types.UpdateInferenceIngestionProcessingRunAggregate) (entity.InferenceIngestionProcessingRun, error)
}
