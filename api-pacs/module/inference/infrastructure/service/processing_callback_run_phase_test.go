package service

import (
	"bytes"
	"context"
	"log"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func runPhaseCallbackService(execution entity.InferenceIngestionProcessingJob) (*InferenceCommandService, *processingRunCallbackRunRepository, *processingRunCallbackCommandRepository) {
	runID := "run-1"
	base := &processingRunCallbackRunRepository{
		selectedExecution: execution,
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs:       []entity.InferenceIngestionProcessingRun{{ID: runID, TenantID: "tenant-a", StudyInstanceUID: "study-1", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{execution},
		},
	}
	commands := &processingRunCallbackCommandRepository{}
	return &InferenceCommandService{
		InferenceQueryRepositoryInterface: &processingRunCallbackQueryRepository{
			candidate: entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a", StudyInstanceUID: "study-1"},
			execution: execution,
		},
		InferenceCommandRepositoryInterface:       commands,
		InferenceProcessingRunRepositoryInterface: base,
	}, base, commands
}

// The phase a callback names is checked against the phase stored at dispatch.
// The stored one is kept; a difference is logged without any identifier.
func TestProcessingCallbackRunPhaseIsACrossCheckOnly(t *testing.T) {
	runID, jobID := "run-1", "ss-job-1"
	execution := entity.InferenceIngestionProcessingJob{
		ID: "execution-1", ProcessingRunID: &runID, CandidateID: "candidate-1", TenantID: "tenant-a",
		ModelName: "DeepCORO-JEPA", StudyServiceJobID: &jobID, ProcedurePhase: "post_pci",
		Status: entity.InferenceIngestionProcessingJobStatusQueued,
	}
	callback := func(phase string) (string, string, *processingRunCallbackRunRepository, error) {
		service, runs, _ := runPhaseCallbackService(execution)
		var logged bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logged)
		defer log.SetOutput(previous)
		result, err := service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
			CandidateID: "candidate-1", ProcessingRunID: runID, StudyInstanceUID: "study-1",
			ModelName: "DeepCORO-JEPA", StudyServiceJobID: jobID, Status: "completed", RunPhase: phase,
		})
		return result.Outcome, logged.String(), runs, err
	}

	for _, same := range []string{"post_pci", ""} {
		outcome, logged, runs, err := callback(same)
		require.NoError(t, err)
		require.Equal(t, "applied", outcome)
		require.NotContains(t, logged, "procedure phase")
		require.Len(t, runs.transitions, 1)
	}

	outcome, logged, runs, err := callback("diagnostic")
	require.NoError(t, err)
	require.Equal(t, "applied", outcome, "the callback still ends the execution")
	require.Len(t, runs.transitions, 1)
	require.Contains(t, logged, "the stored one is kept")
	for _, identifier := range []string{"run-1", "execution-1", "candidate-1", "study-1", "ss-job-1", "tenant-a"} {
		require.NotContains(t, logged, identifier)
	}

	_, _, runs, err = callback("Not A Phase")
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Empty(t, runs.transitions)
}

// Without a run of its own, a job of another phase is not the model's
// execution for the exam: nothing is created, the diagnostic one is not moved.
func TestProcessingCallbackOfAnotherPhaseWithoutARunIsIgnored(t *testing.T) {
	execution := entity.InferenceIngestionProcessingJob{
		ID: "execution-1", CandidateID: "candidate-1", TenantID: "tenant-a", ModelName: "DeepCORO-JEPA",
		Status: entity.InferenceIngestionProcessingJobStatusQueued,
	}
	service, runs, commands := runPhaseCallbackService(execution)

	result, err := service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
		CandidateID: "candidate-1", StudyInstanceUID: "study-1",
		ModelName: "DeepCORO-JEPA", StudyServiceJobID: "ss-job-2", Status: "completed", RunPhase: "post_pci",
	})

	require.NoError(t, err)
	require.Equal(t, "ignored", result.Outcome)
	require.Empty(t, runs.transitions)
	require.Empty(t, commands.inserts)
}

// The worklist's live events carry no phase and replace the status of the
// study: the run of another phase is not announced there.
func TestARunOfAnotherPhaseIsNotAnnouncedOnTheWorklist(t *testing.T) {
	for phase, announced := range map[string]int{"post_pci": 0, "diagnostic": 1, "": 1} {
		runID, jobID := "run-1", "ss-job-1"
		execution := entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &runID, CandidateID: "candidate-1", TenantID: "tenant-a",
			ModelName: "DeepCORO-JEPA", StudyServiceJobID: &jobID, ProcedurePhase: phase,
			Status: entity.InferenceIngestionProcessingJobStatusQueued,
		}
		service, runs, _ := runPhaseCallbackService(execution)
		publisher := &recordingWorklistNotificationPublisher{}
		service.WorklistNotificationPublisherInterface = publisher
		done := execution
		done.Status = entity.InferenceIngestionProcessingJobStatusCompleted
		runs.transitionResult = &repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
			Outcome: "applied", Changed: true, Execution: done,
			Run: entity.InferenceIngestionProcessingRun{
				ID: runID, TenantID: "tenant-a", StudyInstanceUID: "study-1", RunNumber: 2,
				RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest,
				Phase:      entity.InferenceIngestionProcessingRunPhaseTerminal, Version: 3,
			},
		}

		result, err := service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
			CandidateID: "candidate-1", ProcessingRunID: runID, StudyInstanceUID: "study-1",
			ModelName: "DeepCORO-JEPA", StudyServiceJobID: jobID, Status: "completed", RunPhase: phase,
		})

		require.NoError(t, err, phase)
		require.Equal(t, "applied", result.Outcome)
		require.Len(t, publisher.notifications, announced, phase)
	}
}

// The phase of a callback is checked before anything is opened for it: a
// retry of a skipped job that names another phase, or none that is one,
// opens no run (the repository of this test cannot open one).
func TestProcessingCallbackPhaseIsCheckedBeforeARetryRunIsOpened(t *testing.T) {
	for phase, want := range map[string]string{"post_pci": "", "Not A Phase": apiError.InvalidPayload} {
		execution := entity.InferenceIngestionProcessingJob{
			ID: "execution-1", CandidateID: "candidate-1", TenantID: "tenant-a", ModelName: "DeepCORO-JEPA",
			Status: entity.InferenceIngestionProcessingJobStatusSkipped,
		}
		service, runs, commands := runPhaseCallbackService(execution)

		result, err := service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
			CandidateID: "candidate-1", StudyInstanceUID: "study-1", ModelName: "DeepCORO-JEPA",
			StudyServiceJobID: "ss-job-3", RetryOfJobID: "ss-job-1", Status: "running", RunPhase: phase,
		})

		if want == "" {
			require.NoError(t, err, phase)
			require.Equal(t, "ignored", result.Outcome)
		} else {
			require.EqualError(t, err, want)
		}
		require.Empty(t, runs.transitions)
		require.Empty(t, commands.inserts)
	}
}
