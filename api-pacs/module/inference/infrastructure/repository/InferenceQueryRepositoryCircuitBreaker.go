package repository

import (
	"context"
	"errors"
	"time"

	apiError "api-pacs/internal/errors"
	"github.com/afex/hystrix-go/hystrix"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// InferenceQueryRepositoryCircuitBreaker is the circuit breaker for the inference query repository
type InferenceQueryRepositoryCircuitBreaker struct {
	repository.InferenceQueryRepositoryInterface
}

func (r *InferenceQueryRepositoryCircuitBreaker) ListActiveModelRegistrations(ctx context.Context) ([]entity.InferenceModel, error) {
	reader, ok := r.InferenceQueryRepositoryInterface.(repository.ActiveModelRegistrationReader)
	if !ok {
		return nil, errors.New(apiError.MissingConfiguration)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	output := make(chan []entity.InferenceModel, 1)
	hystrix.ConfigureCommand("list_active_model_registrations", config.Settings())
	errChan := hystrix.GoC(ctx, "list_active_model_registrations", func(ctx context.Context) error {
		models, err := reader.ListActiveModelRegistrations(ctx)
		if err != nil {
			return err
		}
		output <- models
		return nil
	}, nil)
	select {
	case models := <-output:
		return models, nil
	case err := <-errChan:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SelectInferenceModelByID get inference model by id
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectInferenceModelByID(ctx context.Context, ID string) (entity.InferenceModel, error) {
	return withCircuit("select_inference_model_by_id", func() (entity.InferenceModel, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, ID)
	})
}

// SelectInferenceModelByContainerID get inference model by container
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectInferenceModelByContainer(ctx context.Context, tenantID, containerID string) (entity.InferenceModel, error) {
	return withCircuit("select_inference_model_by_container", func() (entity.InferenceModel, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
	})
}

// SelectInferenceModels get inference models by tenant id
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectInferenceModels(ctx context.Context, tenantID string) ([]entity.InferenceModel, error) {
	return withCircuitFallback("select_inference_models", []entity.InferenceModel{}, func() ([]entity.InferenceModel, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceModels(ctx, tenantID)
	})
}

// SelectInferenceIngestionJobs get inference ingestion jobs
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionJobs(tenantID *string) ([]entity.InferenceIngestionJob, error) {
	return withCircuitFallback("select_inference_ingestion_jobs", []entity.InferenceIngestionJob{}, func() ([]entity.InferenceIngestionJob, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(tenantID)
	})
}

// SelectInferenceIngestionJobByID get inference ingestion job by id
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionJobByID(ID string) (entity.InferenceIngestionJob, error) {
	return withCircuit("select_inference_ingestion_job_by_id", func() (entity.InferenceIngestionJob, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(ID)
	})
}

// SelectInferenceIngestionCandidateByID gets one ingestion candidate by id
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionCandidateByID(ID string) (entity.InferenceIngestionCandidate, error) {
	return withCircuit("select_inference_ingestion_candidate_by_id", func() (entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionCandidateByID(ID)
	})
}

// SelectInferenceIngestionProcessingJobByCandidateModel gets one processing job by candidate/model
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	return withCircuit("select_inference_ingestion_processing_job_by_candidate_model", func() (entity.InferenceIngestionProcessingJob, error) {
		return repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName)
	})
}

// ListInferenceIngestionCandidates lists ingestion candidates for debugging and operations
func (repository InferenceQueryRepositoryCircuitBreaker) ListInferenceIngestionCandidates(data types.ListInferenceIngestionCandidates) ([]entity.InferenceIngestionCandidate, error) {
	return withCircuitFallback("list_inference_ingestion_candidates", []entity.InferenceIngestionCandidate{}, func() ([]entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(data)
	})
}

// ListWorklistStudyStatuses returns one tenant-scoped current status per logical study.
func (repository InferenceQueryRepositoryCircuitBreaker) ListWorklistStudyStatuses(data types.ListWorklistStudyStatuses) (types.WorklistStudyStatusPage, error) {
	return withCircuit("list_worklist_study_statuses", func() (types.WorklistStudyStatusPage, error) {
		return repository.InferenceQueryRepositoryInterface.ListWorklistStudyStatuses(data)
	})
}

// ListCandidatesByJob lists ingestion candidates by ingestion job ID
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesByJob(ingestionJobID string) ([]entity.InferenceIngestionCandidate, error) {
	return withCircuitFallback("list_candidates_by_job", []entity.InferenceIngestionCandidate{}, func() ([]entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.ListCandidatesByJob(ingestionJobID)
	})
}

// ListCandidatesReadyForRetrieval lists stable ingestion candidates ready for retrieval
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesReadyForRetrieval(ingestionJobID string, stableBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	return withCircuitFallback("list_candidates_ready_for_retrieval", []entity.InferenceIngestionCandidate{}, func() ([]entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.ListCandidatesReadyForRetrieval(ingestionJobID, stableBefore)
	})
}

// ListCandidatesQueuedForRetrieval lists ingestion candidates queued for retrieval
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesQueuedForRetrieval() ([]entity.InferenceIngestionCandidate, error) {
	return withCircuitFallback("list_candidates_queued_for_retrieval", []entity.InferenceIngestionCandidate{}, func() ([]entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.ListCandidatesQueuedForRetrieval()
	})
}

// ListStaleProcessingCandidates lists candidates whose processing state appears stale.
func (repository InferenceQueryRepositoryCircuitBreaker) ListStaleProcessingCandidates(staleBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	return withCircuitFallback("list_stale_processing_candidates", []entity.InferenceIngestionCandidate{}, func() ([]entity.InferenceIngestionCandidate, error) {
		return repository.InferenceQueryRepositoryInterface.ListStaleProcessingCandidates(staleBefore)
	})
}

// SelectModelFeedbackByUserModelID get model feedback by model ID
func (repository InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackByUserModelID(ctx context.Context, data types.GetModelFeedbackByUserModelID) (entity.ModelFeedback, error) {
	return withCircuit("select_model_feedback_by_user_model_id", func() (entity.ModelFeedback, error) {
		return repository.InferenceQueryRepositoryInterface.SelectModelFeedbackByUserModelID(ctx, data)
	})
}

// SelectModelFeedbackAnswersByFeedbackID get model feedback answers by feedback ID
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackAnswersByFeedbackID(ctx context.Context, feedbackID string) ([]entity.ModelFeedbackAnswer, error) {
	return withCircuit("select_model_feedback_answers_by_feedback_id", func() ([]entity.ModelFeedbackAnswer, error) {
		return repository.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackID(ctx, feedbackID)
	})
}

// SelectModelFeedbacksByTenantID get every model feedback of a tenant
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbacksByTenantID(ctx context.Context, tenantID string) ([]entity.ModelFeedback, error) {
	return withCircuit("select_model_feedbacks_by_tenant_id", func() ([]entity.ModelFeedback, error) {
		return repository.InferenceQueryRepositoryInterface.SelectModelFeedbacksByTenantID(ctx, tenantID)
	})
}

// SelectModelFeedbackAnswersByFeedbackIDs get model feedback answers by feedback IDs
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackAnswersByFeedbackIDs(ctx context.Context, feedbackIDs []string) ([]entity.ModelFeedbackAnswer, error) {
	return withCircuit("select_model_feedback_answers_by_feedback_ids", func() ([]entity.ModelFeedbackAnswer, error) {
		return repository.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackIDs(ctx, feedbackIDs)
	})
}

// SelectOnboardingModelQuestionnaireAnswers select onboarding model questionnaire answers
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectOnboardingModelQuestionnaireAnswers(ctx context.Context, data types.GetOnboardingModelQuestionnaireAnswer) ([]entity.OnboardingModelQuestionnaireAnswer, error) {
	return withCircuit("select_onboarding_model_questionnaire_answers", func() ([]entity.OnboardingModelQuestionnaireAnswer, error) {
		return repository.InferenceQueryRepositoryInterface.SelectOnboardingModelQuestionnaireAnswers(ctx, data)
	})
}
