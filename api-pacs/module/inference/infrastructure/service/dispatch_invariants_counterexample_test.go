package service

// Counterexamples for invariants of the automatic-inference dispatch path.
//
// Every test in this file states an invariant the path relies on and is
// EXPECTED TO FAIL on the code it was written against (origin/master
// 954c9808): each failure is the demonstration of the counterexample, not a
// broken test. They are analysis artefacts on the branch
// analysis/dispatch-invariants and must not be merged as they are; each one
// becomes a regression test once the corresponding fix lands.

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// Invariant: after an ingestion job is upgraded to the current deployment,
// its model_name equals the artifact name of that deployment, because
// ResolveDispatchDeployment refuses any dispatch where they differ.
//
// Counterexample: the model image renames itself between versions
// ("EchoAlign (research use only)" 0.1.7 -> "EchoAlign" 0.1.9). The upgrade
// copies container, registration and version from the deployment but writes
// the job's own old name back, so every later dispatch of the upgraded job
// ends in INFERENCE_UPGRADE_CONFLICT.
func TestInvariantUpgradedIngestionJobTakesTheDeploymentArtifactName(t *testing.T) {
	service, capture := upgradeFixture(entity.InferenceIngestionJobStatusStopped)
	reader := service.InferenceQueryRepositoryInterface.(*ingestionRegistrationReader)
	reader.job.ModelName = "EchoAlign (research use only)"
	reader.model.Deployment.ModelName = "EchoAlign"

	err := service.UpgradeInferenceIngestionJob(context.Background(), serviceTypes.UpgradeInferenceIngestionJob{
		ID: "job-1", TenantID: "tenant-a", ExpectedModelVersion: "1.0.0",
	})

	require.NoError(t, err)
	require.Equal(t, "EchoAlign", capture.upgraded.ModelName,
		"the upgraded job keeps the former artifact name, so ResolveDispatchDeployment rejects every dispatch")
}

// Invariant: a dispatch that fails leaves a trace on its execution (failed, or
// the run flagged), so the study is not shown as merely waiting.
//
// Counterexample: an automatic dispatch has no execution ID of its own (the
// caller passes ""). When building the request fails (the deployment check
// returns INFERENCE_UPGRADE_CONFLICT, or local Orthanc does not know the study)
// the failure is recorded with that empty ID instead of the committed
// execution's, which is a no-op: the execution stays pending, the run gets no
// attention reason, and only ingestion_candidates.last_dispatch_error changes.
// The orphan recovery then repeats the same dispatch every cycle until the
// execution is closed as EXPIRED_NEVER_RAN.
func TestInvariantAutomaticDispatchFailureBeforeStudyServiceIsRecordedOnTheExecution(t *testing.T) {
	processingRunID := "run-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: "execution-1", ProcessingRunID: &processingRunID,
				Status: entity.InferenceIngestionProcessingJobStatusFailed,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{buildErr: errors.New(apiError.InferenceUpgradeConflict)}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	// Exactly what scheduleStudyServiceDispatch passes for an automatic run.
	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"candidate-1",
	)

	require.EqualError(t, err, apiError.InferenceUpgradeConflict)
	require.Zero(t, dispatcher.dispatchCalls)
	recorded := len(commandRepository.executionUpdates) > 0 || len(runRepository.updates) > 0
	require.True(t, recorded,
		"the dispatch failed before reaching study-service and neither the execution nor the run records it")
}

// Invariant: the automatic plan a retrieved candidate is dispatched under
// contains an execution for that candidate and its model.
//
// Counterexample: job A's candidate is retrieved first and freezes run 1 with
// the candidates known at that moment. A candidate of job B for the same study
// is created afterwards (job B started later, queries another modality, or its
// C-FIND failed on the earlier tick). When B's candidate is retrieved while
// run 1 is still active it is handed run 1 unchanged, its dispatch is refused
// ("cannot dispatch execution outside committed processing run") and model B
// never runs for the study: no execution, no attention reason.
func TestInvariantActiveAutomaticPlanCoversACandidateCreatedAfterItWasFrozen(t *testing.T) {
	activeRun := entity.InferenceIngestionProcessingRun{
		ID: "run-1", TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1,
		RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
		Phase:      entity.InferenceIngestionProcessingRunPhaseQueued,
	}
	runID := activeRun.ID
	runRepository := &processingRunPlannerRepository{
		activeRun: &activeRun,
		activeExecutions: []entity.InferenceIngestionProcessingJob{{
			ID: "execution-a", ProcessingRunID: &runID, CandidateID: "candidate-a", ModelName: "model-a",
			Status: entity.InferenceIngestionProcessingJobStatusQueued,
		}},
		create: func(data repositoryTypes.CreateInferenceIngestionProcessingRunPlan) (repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult, error) {
			return repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult{}, errors.New(apiError.DuplicateRecord)
		},
	}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &processingRunPlannerQueryRepository{
			candidates: []entity.InferenceIngestionCandidate{
				{ID: "candidate-a", TenantID: "tenant-a", IngestionJobID: "job-a", StudyInstanceUID: "1.2.3", Status: entity.InferenceIngestionCandidateStatusRetrieved},
				{ID: "candidate-b", TenantID: "tenant-a", IngestionJobID: "job-b", StudyInstanceUID: "1.2.3", Status: entity.InferenceIngestionCandidateStatusRetrieved},
			},
			jobs: map[string]entity.InferenceIngestionJob{
				"job-a": {ID: "job-a", TenantID: "tenant-a", ModelName: "model-a", DICOMModality: "PACS_QUERY", Modalities: []string{"US"}, Status: entity.InferenceIngestionJobStatusRunning},
				"job-b": {ID: "job-b", TenantID: "tenant-a", ModelName: "model-b", DICOMModality: "PACS_QUERY", Modalities: []string{"US"}, Status: entity.InferenceIngestionJobStatusRunning},
			},
		},
		InferenceProcessingRunRepositoryInterface: runRepository,
	}

	// What persistCandidateRetrievalResult does when candidate-b is retrieved.
	plan, err := service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})

	require.NoError(t, err)
	covered := false
	for _, execution := range plan.Executions {
		if execution.CandidateID == "candidate-b" && execution.ModelName == "model-b" {
			covered = true
		}
	}
	require.True(t, covered,
		"candidate-b was retrieved but the plan it is dispatched under has no execution for it: model-b never runs")
}

// Invariant: an automatic plan only expects executions something will
// dispatch.
//
// Counterexample: the plan takes every candidate of the study, whatever the
// state of its ingestion job. The candidate of a STOPPED job is never made
// stable, retrieved or dispatched, and the orphan recovery only closes
// executions whose candidate is RETRIEVED, FAILED or DISAPPEARED. Its pending
// execution therefore keeps the run active until the 30-day expiry, and an
// active run refuses a manual reprocess of the study.
func TestInvariantAutomaticPlanExpectsNoExecutionForAStoppedIngestionJob(t *testing.T) {
	var planned []repositoryTypes.CreateInferenceIngestionProcessingExecution
	runRepository := &processingRunPlannerRepository{
		create: func(data repositoryTypes.CreateInferenceIngestionProcessingRunPlan) (repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult, error) {
			planned = data.Executions
			return repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult{
				Run: entity.InferenceIngestionProcessingRun{ID: data.Run.ID}, Created: true,
			}, nil
		},
	}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &processingRunPlannerQueryRepository{
			candidates: []entity.InferenceIngestionCandidate{
				{ID: "candidate-running", TenantID: "tenant-a", IngestionJobID: "job-running", StudyInstanceUID: "1.2.3", Status: entity.InferenceIngestionCandidateStatusRetrieved},
				{ID: "candidate-stopped", TenantID: "tenant-a", IngestionJobID: "job-stopped", StudyInstanceUID: "1.2.3", Status: entity.InferenceIngestionCandidateStatusDiscovered},
			},
			jobs: map[string]entity.InferenceIngestionJob{
				"job-running": {ID: "job-running", TenantID: "tenant-a", ModelName: "model-a", DICOMModality: "PACS_QUERY", Modalities: []string{"US"}, Status: entity.InferenceIngestionJobStatusRunning},
				"job-stopped": {ID: "job-stopped", TenantID: "tenant-a", ModelName: "model-b", DICOMModality: "PACS_QUERY", Modalities: []string{"US"}, Status: entity.InferenceIngestionJobStatusStopped},
			},
		},
		InferenceProcessingRunRepositoryInterface: runRepository,
	}

	_, err := service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})

	require.NoError(t, err)
	for _, execution := range planned {
		require.NotEqual(t, "candidate-stopped", execution.CandidateID,
			"the plan expects model-b although its ingestion job is stopped and nothing will ever dispatch it")
	}
}

// Invariant: an execution the platform gave up on (it never reached a model)
// is told apart from a model that legitimately had nothing to analyse.
//
// Counterexample: the dispatch recovery closes such an execution as skipped
// with EXPIRED_NEVER_RAN and removes the run's attention reasons. The run then
// aggregates exactly like a clean one: SUCCESS_WITH_SKIPS, attention not
// required. Live on 2026-12-09: 228 runs (265 executions) ended this way, none
// flagged.
func TestInvariantRunWithAnExecutionThatNeverRanIsNotReportedAsClean(t *testing.T) {
	expired := entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan
	aggregate := entity.AggregateInferenceIngestionProcessingRun(entity.InferenceIngestionProcessingRunAggregationInput{
		Run: entity.InferenceIngestionProcessingRun{
			ID: "run-1", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
			Phase: entity.InferenceIngestionProcessingRunPhaseQueued,
		},
		Executions: []entity.InferenceIngestionProcessingJob{
			{ID: "execution-a", ModelName: "PanEcho", Status: entity.InferenceIngestionProcessingJobStatusCompleted},
			{ID: "execution-b", ModelName: "EchoAlign", Status: entity.InferenceIngestionProcessingJobStatusSkipped, SkipReasonCode: &expired},
		},
	})

	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, aggregate.Phase)
	clean := !aggregate.AttentionRequired && aggregate.Outcome != nil &&
		*aggregate.Outcome == entity.InferenceIngestionProcessingRunOutcomeSuccessWithSkips
	require.False(t, clean,
		"a run whose model was never dispatched ends SUCCESS_WITH_SKIPS without attention, like a run with a legitimate skip")
}
