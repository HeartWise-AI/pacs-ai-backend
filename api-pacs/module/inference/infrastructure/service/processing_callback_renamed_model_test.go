package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// renamedModelRunRepository finds nothing by the callback's (new) model name,
// only by the study-service job.
type renamedModelRunRepository struct {
	*processingRunCallbackRunRepository
	lookedUpJob string
}

func (repository *renamedModelRunRepository) SelectProcessingRunExecution(_ context.Context, _, _, _, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	if modelName == repository.selectedExecution.ModelName {
		return repository.selectedExecution, nil
	}
	return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
}

func (repository *renamedModelRunRepository) SelectProcessingRunExecutionByStudyServiceJob(_ context.Context, _, _, _, studyServiceJobID string) (entity.InferenceIngestionProcessingJob, error) {
	repository.lookedUpJob = studyServiceJobID
	if repository.selectedExecution.StudyServiceJobID != nil && *repository.selectedExecution.StudyServiceJobID == studyServiceJobID {
		return repository.selectedExecution, nil
	}
	return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
}

// study-service renamed "EchoAlign (research use only)" to "EchoAlign"; its
// completion callbacks were refused (400) and 152 executions stayed queued.
func TestProcessingCallbackOfARenamedModelMatchesTheExecutionByItsStudyServiceJob(t *testing.T) {
	runID, jobID := "run-1", "ss-job-1"
	execution := entity.InferenceIngestionProcessingJob{
		ID: "execution-1", ProcessingRunID: &runID, CandidateID: "candidate-1", TenantID: "tenant-a",
		ModelName: "EchoAlign (research use only)", StudyServiceJobID: &jobID,
		Status: entity.InferenceIngestionProcessingJobStatusQueued,
	}
	base := &processingRunCallbackRunRepository{
		selectedExecution: execution,
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs:       []entity.InferenceIngestionProcessingRun{{ID: runID, TenantID: "tenant-a", StudyInstanceUID: "study-1", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{execution},
		},
	}
	runRepository := &renamedModelRunRepository{processingRunCallbackRunRepository: base}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &processingRunCallbackQueryRepository{
			candidate: entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a", StudyInstanceUID: "study-1"},
			execution: execution,
		},
		InferenceCommandRepositoryInterface:       &processingRunCallbackCommandRepository{},
		InferenceProcessingRunRepositoryInterface: runRepository,
	}

	result, err := service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
		CandidateID: "candidate-1", ProcessingRunID: runID, StudyInstanceUID: "study-1",
		ModelName: "EchoAlign", StudyServiceJobID: jobID, Status: "completed",
	})

	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, jobID, runRepository.lookedUpJob)
	require.Len(t, base.transitions, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, base.transitions[0].Status)

	// Another job's callback still finds nothing and is refused.
	_, err = service.HandleStudyServiceProcessingCallback(context.Background(), serviceTypes.HandleStudyServiceProcessingCallback{
		CandidateID: "candidate-1", ProcessingRunID: runID, StudyInstanceUID: "study-1",
		ModelName: "EchoAlign", StudyServiceJobID: "other-job", Status: "completed",
	})
	require.EqualError(t, err, apiError.InvalidPayload)
}
