package repository

import (
	"context"
	"errors"

	"github.com/afex/hystrix-go/hystrix"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// InferenceProcessingRunRepositoryCircuitBreaker decorates processing-run persistence.
type InferenceProcessingRunRepositoryCircuitBreaker struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
}

var _ domainRepository.InferenceProcessingRunRepositoryInterface = (*InferenceProcessingRunRepository)(nil)
var _ domainRepository.InferenceProcessingRunRepositoryInterface = (*InferenceProcessingRunRepositoryCircuitBreaker)(nil)

func withProcessingRunCircuit[T any](name string, operation func() (T, error)) (T, error) {
	output := make(chan T, 1)
	errChan := make(chan error, 1)
	hystrix.ConfigureCommand(name, config.Settings())
	errorsChannel := hystrix.Go(name, func() error {
		value, err := operation()
		if err != nil {
			errChan <- err
			return nil
		}
		output <- value
		return nil
	}, nil)

	var zero T
	select {
	case value := <-output:
		return value, nil
	case err := <-errChan:
		return zero, err
	case err := <-errorsChannel:
		return zero, err
	}
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ApplyProcessingRunExecutionTransition(
	ctx context.Context,
	data types.ApplyInferenceIngestionProcessingTransition,
) (types.ApplyInferenceIngestionProcessingTransitionResult, error) {
	return withProcessingRunCircuit(
		"apply_processing_run_execution_transition",
		func() (types.ApplyInferenceIngestionProcessingTransitionResult, error) {
			return repository.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(ctx, data)
		},
	)
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) CreateProcessingRun(ctx context.Context, data types.CreateInferenceIngestionProcessingRun) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("create_processing_run", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.CreateProcessingRun(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) CreateProcessingRunPlan(ctx context.Context, data types.CreateInferenceIngestionProcessingRunPlan) (types.CreateInferenceIngestionProcessingRunPlanResult, error) {
	return withProcessingRunCircuit("create_processing_run_plan", func() (types.CreateInferenceIngestionProcessingRunPlanResult, error) {
		return repository.InferenceProcessingRunRepositoryInterface.CreateProcessingRunPlan(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ClaimExecutionForDispatch(ctx context.Context, data types.ClaimExecutionForDispatch) error {
	_, err := withProcessingRunCircuit("claim_execution_for_dispatch", func() (struct{}, error) {
		return struct{}{}, repository.InferenceProcessingRunRepositoryInterface.ClaimExecutionForDispatch(ctx, data)
	})
	return err
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) FinishExecutionDispatch(ctx context.Context, data types.ClaimExecutionForDispatch, sent bool) error {
	_, err := withProcessingRunCircuit("finish_execution_dispatch", func() (struct{}, error) {
		return struct{}{}, repository.InferenceProcessingRunRepositoryInterface.FinishExecutionDispatch(ctx, data, sent)
	})
	return err
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ViewerRunActiveForModel(ctx context.Context, tenantID, studyInstanceUID, modelName string) (bool, error) {
	return withProcessingRunCircuit("viewer_run_active_for_model", func() (bool, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ViewerRunActiveForModel(ctx, tenantID, studyInstanceUID, modelName)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectEarlyDispatchClaim(ctx context.Context, tenantID, candidateID, modelName string) (types.ExecutionDispatchClaim, error) {
	return withProcessingRunCircuit("select_early_dispatch_claim", func() (types.ExecutionDispatchClaim, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectEarlyDispatchClaim(ctx, tenantID, candidateID, modelName)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) OpenSkipRetryRun(ctx context.Context, data types.OpenSkipRetryRun) (types.OpenSkipRetryRunResult, error) {
	return withProcessingRunCircuit("open_skip_retry_run", func() (types.OpenSkipRetryRunResult, error) {
		return repository.InferenceProcessingRunRepositoryInterface.OpenSkipRetryRun(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListIngestionTenants(ctx context.Context) ([]string, error) {
	return withProcessingRunCircuit("list_ingestion_tenants", func() ([]string, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListIngestionTenants(ctx)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectActiveProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("select_active_processing_run", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(ctx, tenantID, studyInstanceUID)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectProcessingRun(ctx context.Context, tenantID, processingRunID string) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("select_processing_run", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, tenantID, processingRunID)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectLatestProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("select_latest_processing_run", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectLatestProcessingRun(ctx, tenantID, studyInstanceUID)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListProcessingRunHistory(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) ([]entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("list_processing_run_history", func() ([]entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListProcessingRunHistory(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListProcessingRunHistoryPage(ctx context.Context, data types.ListInferenceIngestionProcessingRuns) (types.InferenceIngestionProcessingRunHistoryPage, error) {
	return withProcessingRunCircuit("list_processing_run_history_page", func() (types.InferenceIngestionProcessingRunHistoryPage, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListProcessingRunHistoryPage(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListProcessingRunsForReconciliation(
	ctx context.Context,
	data types.ListInferenceIngestionProcessingRunsForReconciliation,
) ([]entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("list_processing_runs_for_reconciliation", func() ([]entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListProcessingRunsForReconciliation(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListNeverRanAutomaticProcessingRuns(
	ctx context.Context,
	data types.ListNeverRanAutomaticProcessingRuns,
) ([]entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("list_never_ran_automatic_processing_runs", func() ([]entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListNeverRanAutomaticProcessingRuns(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ExpireNeverRanProcessingRun(
	ctx context.Context,
	data types.ExpireNeverRanProcessingRun,
) (types.ExpireNeverRanProcessingRunResult, error) {
	return withProcessingRunCircuit("expire_never_ran_processing_run", func() (types.ExpireNeverRanProcessingRunResult, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ExpireNeverRanProcessingRun(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListLegacyProcessingRunBackfillRows(ctx context.Context) ([]types.LegacyProcessingRunBackfillRow, error) {
	return withProcessingRunCircuit("list_legacy_processing_run_backfill_rows", func() ([]types.LegacyProcessingRunBackfillRow, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListLegacyProcessingRunBackfillRows(ctx)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) LoadLegacyProcessingRunVerificationSnapshot(ctx context.Context) (types.LegacyProcessingRunVerificationSnapshot, error) {
	return withProcessingRunCircuit("load_legacy_processing_run_verification_snapshot", func() (types.LegacyProcessingRunVerificationSnapshot, error) {
		return repository.InferenceProcessingRunRepositoryInterface.LoadLegacyProcessingRunVerificationSnapshot(ctx)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ImportLegacyProcessingRun(ctx context.Context, data types.ImportLegacyProcessingRun) (types.ImportLegacyProcessingRunResult, error) {
	return withProcessingRunCircuit("import_legacy_processing_run", func() (types.ImportLegacyProcessingRunResult, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ImportLegacyProcessingRun(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) RollbackLegacyProcessingRun(ctx context.Context, data types.RollbackLegacyProcessingRun) (types.RollbackLegacyProcessingRunResult, error) {
	return withProcessingRunCircuit("rollback_legacy_processing_run", func() (types.RollbackLegacyProcessingRunResult, error) {
		return repository.InferenceProcessingRunRepositoryInterface.RollbackLegacyProcessingRun(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) RecordProcessingRunReconciliationAttempt(
	ctx context.Context,
	data types.RecordInferenceIngestionProcessingRunReconciliationAttempt,
) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("record_processing_run_reconciliation_attempt", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.RecordProcessingRunReconciliationAttempt(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListProcessingRunExecutions(ctx context.Context, tenantID, processingRunID string) ([]entity.InferenceIngestionProcessingJob, error) {
	return withProcessingRunCircuit("list_processing_run_executions", func() ([]entity.InferenceIngestionProcessingJob, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, processingRunID)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) ListProcessingRunExecutionsByRunIDs(ctx context.Context, data types.ListInferenceIngestionProcessingRunExecutions) ([]entity.InferenceIngestionProcessingJob, error) {
	return withProcessingRunCircuit("list_processing_run_executions_by_run_ids", func() ([]entity.InferenceIngestionProcessingJob, error) {
		return repository.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutionsByRunIDs(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectProcessingRunExecution(ctx context.Context, tenantID, processingRunID, candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	return withProcessingRunCircuit("select_processing_run_execution", func() (entity.InferenceIngestionProcessingJob, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(ctx, tenantID, processingRunID, candidateID, modelName)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectProcessingRunExecutionByID(ctx context.Context, tenantID, processingRunID, executionID string) (entity.InferenceIngestionProcessingJob, error) {
	return withProcessingRunCircuit("select_processing_run_execution_by_id", func() (entity.InferenceIngestionProcessingJob, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecutionByID(ctx, tenantID, processingRunID, executionID)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectReportStudy(ctx context.Context, tenantID, processingRunID, executionID, studyServiceJobID string) (string, error) {
	return withProcessingRunCircuit("select_report_study", func() (string, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectReportStudy(ctx, tenantID, processingRunID, executionID, studyServiceJobID)
	})
}

// SelectExecutionProcedurePhase passes through when the repository has it.
func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectExecutionProcedurePhase(ctx context.Context, tenantID, executionID string) (string, string, error) {
	reader, ok := repository.InferenceProcessingRunRepositoryInterface.(interface {
		SelectExecutionProcedurePhase(ctx context.Context, tenantID, executionID string) (string, string, error)
	})
	if !ok {
		return "", "", nil
	}
	// Both values come back through the circuit: after a timeout the query
	// may still be running, and must not write what the caller reads.
	type phaseAndJob struct{ phase, job string }
	row, err := withProcessingRunCircuit("select_execution_procedure_phase", func() (phaseAndJob, error) {
		phase, job, err := reader.SelectExecutionProcedurePhase(ctx, tenantID, executionID)
		return phaseAndJob{phase, job}, err
	})
	return row.phase, row.job, err
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) UpdateProcessingRunAggregate(ctx context.Context, data types.UpdateInferenceIngestionProcessingRunAggregate) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("update_processing_run_aggregate", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.UpdateProcessingRunAggregate(ctx, data)
	})
}

func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectLatestStudyWideProcessingRun(ctx context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	return withProcessingRunCircuit("select_latest_study_wide_processing_run", func() (entity.InferenceIngestionProcessingRun, error) {
		return repository.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, tenantID, studyInstanceUID)
	})
}

// SelectProcessingRunExecutionByStudyServiceJob delegates when the wrapped
// repository supports the lookup.
func (repository *InferenceProcessingRunRepositoryCircuitBreaker) SelectProcessingRunExecutionByStudyServiceJob(ctx context.Context, tenantID, processingRunID, candidateID, studyServiceJobID string) (entity.InferenceIngestionProcessingJob, error) {
	finder, ok := repository.InferenceProcessingRunRepositoryInterface.(interface {
		SelectProcessingRunExecutionByStudyServiceJob(context.Context, string, string, string, string) (entity.InferenceIngestionProcessingJob, error)
	})
	if !ok {
		return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
	}
	return finder.SelectProcessingRunExecutionByStudyServiceJob(ctx, tenantID, processingRunID, candidateID, studyServiceJobID)
}
