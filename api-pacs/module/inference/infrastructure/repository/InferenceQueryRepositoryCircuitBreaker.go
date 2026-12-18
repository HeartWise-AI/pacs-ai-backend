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
	output := make(chan entity.InferenceModel, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_model_by_id", config.Settings())
	errors := hystrix.Go("select_inference_model_by_id", func() error {
		inferenceModel, err := repository.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, ID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- inferenceModel
		return nil
	}, nil)

	select {
	case inferenceModel := <-output:
		return inferenceModel, nil
	case err := <-errChan:
		return entity.InferenceModel{}, err
	case err := <-errors:
		return entity.InferenceModel{}, err
	}
}

// SelectInferenceModelByContainerID get inference model by container
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectInferenceModelByContainer(ctx context.Context, tenantID, containerID string) (entity.InferenceModel, error) {
	output := make(chan entity.InferenceModel, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_model_by_container", config.Settings())
	errors := hystrix.Go("select_inference_model_by_container", func() error {
		inferenceModel, err := repository.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- inferenceModel
		return nil
	}, nil)

	select {
	case inferenceModel := <-output:
		return inferenceModel, nil
	case err := <-errChan:
		return entity.InferenceModel{}, err
	case err := <-errors:
		return entity.InferenceModel{}, err
	}
}

// SelectInferenceModels get inference models by tenant id
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectInferenceModels(ctx context.Context, tenantID string) ([]entity.InferenceModel, error) {
	output := make(chan []entity.InferenceModel, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_models", config.Settings())
	errors := hystrix.Go("select_inference_models", func() error {
		inferenceModels, err := repository.InferenceQueryRepositoryInterface.SelectInferenceModels(ctx, tenantID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- inferenceModels
		return nil
	}, nil)

	select {
	case inferenceModels := <-output:
		return inferenceModels, nil
	case err := <-errChan:
		return []entity.InferenceModel{}, err
	case err := <-errors:
		return []entity.InferenceModel{}, err
	}
}

// SelectInferenceIngestionJobs get inference ingestion jobs
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionJobs(tenantID *string) ([]entity.InferenceIngestionJob, error) {
	output := make(chan []entity.InferenceIngestionJob, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_ingestion_jobs", config.Settings())
	errors := hystrix.Go("select_inference_ingestion_jobs", func() error {
		jobs, err := repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(tenantID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- jobs
		return nil
	}, nil)

	select {
	case jobs := <-output:
		return jobs, nil
	case err := <-errChan:
		return []entity.InferenceIngestionJob{}, err
	case err := <-errors:
		return []entity.InferenceIngestionJob{}, err
	}
}

// SelectInferenceIngestionJobByID get inference ingestion job by id
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionJobByID(ID string) (entity.InferenceIngestionJob, error) {
	output := make(chan entity.InferenceIngestionJob, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_ingestion_job_by_id", config.Settings())
	errors := hystrix.Go("select_inference_ingestion_job_by_id", func() error {
		job, err := repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(ID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- job
		return nil
	}, nil)

	select {
	case job := <-output:
		return job, nil
	case err := <-errChan:
		return entity.InferenceIngestionJob{}, err
	case err := <-errors:
		return entity.InferenceIngestionJob{}, err
	}
}

// SelectInferenceIngestionCandidateByID gets one ingestion candidate by id
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionCandidateByID(ID string) (entity.InferenceIngestionCandidate, error) {
	output := make(chan entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_ingestion_candidate_by_id", config.Settings())
	errors := hystrix.Go("select_inference_ingestion_candidate_by_id", func() error {
		candidate, err := repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionCandidateByID(ID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidate
		return nil
	}, nil)

	select {
	case candidate := <-output:
		return candidate, nil
	case err := <-errChan:
		return entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return entity.InferenceIngestionCandidate{}, err
	}
}

// SelectInferenceIngestionProcessingJobByCandidateModel gets one processing job by candidate/model
func (repository InferenceQueryRepositoryCircuitBreaker) SelectInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	output := make(chan entity.InferenceIngestionProcessingJob, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_inference_ingestion_processing_job_by_candidate_model", config.Settings())
	errors := hystrix.Go("select_inference_ingestion_processing_job_by_candidate_model", func() error {
		processingJob, err := repository.InferenceQueryRepositoryInterface.SelectInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- processingJob
		return nil
	}, nil)

	select {
	case processingJob := <-output:
		return processingJob, nil
	case err := <-errChan:
		return entity.InferenceIngestionProcessingJob{}, err
	case err := <-errors:
		return entity.InferenceIngestionProcessingJob{}, err
	}
}

// SelectLegacyInferenceIngestionProcessingJobByCandidateModel gets the legacy processing job.
func (repository InferenceQueryRepositoryCircuitBreaker) SelectLegacyInferenceIngestionProcessingJobByCandidateModel(
	candidateID, modelName string,
) (entity.InferenceIngestionProcessingJob, error) {
	output := make(chan entity.InferenceIngestionProcessingJob, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_legacy_inference_ingestion_processing_job_by_candidate_model", config.Settings())
	errors := hystrix.Go("select_legacy_inference_ingestion_processing_job_by_candidate_model", func() error {
		processingJob, err := repository.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName)
		if err != nil {
			errChan <- err
			return nil
		}
		output <- processingJob
		return nil
	}, nil)

	select {
	case processingJob := <-output:
		return processingJob, nil
	case err := <-errChan:
		return entity.InferenceIngestionProcessingJob{}, err
	case err := <-errors:
		return entity.InferenceIngestionProcessingJob{}, err
	}
}

// ListInferenceIngestionCandidates lists ingestion candidates for debugging and operations
func (repository InferenceQueryRepositoryCircuitBreaker) ListInferenceIngestionCandidates(data types.ListInferenceIngestionCandidates) ([]entity.InferenceIngestionCandidate, error) {
	output := make(chan []entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_inference_ingestion_candidates", config.Settings())
	errors := hystrix.Go("list_inference_ingestion_candidates", func() error {
		candidates, err := repository.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidates
		return nil
	}, nil)

	select {
	case candidates := <-output:
		return candidates, nil
	case err := <-errChan:
		return []entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return []entity.InferenceIngestionCandidate{}, err
	}
}

// ListWorklistStudyStatuses returns one tenant-scoped current status per logical study.
func (repository InferenceQueryRepositoryCircuitBreaker) ListWorklistStudyStatuses(data types.ListWorklistStudyStatuses) (types.WorklistStudyStatusPage, error) {
	output := make(chan types.WorklistStudyStatusPage, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_worklist_study_statuses", config.Settings())
	errors := hystrix.Go("list_worklist_study_statuses", func() error {
		page, err := repository.InferenceQueryRepositoryInterface.ListWorklistStudyStatuses(data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- page
		return nil
	}, nil)

	select {
	case page := <-output:
		return page, nil
	case err := <-errChan:
		return types.WorklistStudyStatusPage{}, err
	case err := <-errors:
		return types.WorklistStudyStatusPage{}, err
	}
}

// ListCandidatesByJob lists ingestion candidates by ingestion job ID
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesByJob(ingestionJobID string) ([]entity.InferenceIngestionCandidate, error) {
	output := make(chan []entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_candidates_by_job", config.Settings())
	errors := hystrix.Go("list_candidates_by_job", func() error {
		candidates, err := repository.InferenceQueryRepositoryInterface.ListCandidatesByJob(ingestionJobID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidates
		return nil
	}, nil)

	select {
	case candidates := <-output:
		return candidates, nil
	case err := <-errChan:
		return []entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return []entity.InferenceIngestionCandidate{}, err
	}
}

// ListCandidatesReadyForRetrieval lists stable ingestion candidates ready for retrieval
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesReadyForRetrieval(ingestionJobID string, stableBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	output := make(chan []entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_candidates_ready_for_retrieval", config.Settings())
	errors := hystrix.Go("list_candidates_ready_for_retrieval", func() error {
		candidates, err := repository.InferenceQueryRepositoryInterface.ListCandidatesReadyForRetrieval(ingestionJobID, stableBefore)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidates
		return nil
	}, nil)

	select {
	case candidates := <-output:
		return candidates, nil
	case err := <-errChan:
		return []entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return []entity.InferenceIngestionCandidate{}, err
	}
}

// ListCandidatesQueuedForRetrieval lists ingestion candidates queued for retrieval
func (repository InferenceQueryRepositoryCircuitBreaker) ListCandidatesQueuedForRetrieval() ([]entity.InferenceIngestionCandidate, error) {
	output := make(chan []entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_candidates_queued_for_retrieval", config.Settings())
	errors := hystrix.Go("list_candidates_queued_for_retrieval", func() error {
		candidates, err := repository.InferenceQueryRepositoryInterface.ListCandidatesQueuedForRetrieval()
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidates
		return nil
	}, nil)

	select {
	case candidates := <-output:
		return candidates, nil
	case err := <-errChan:
		return []entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return []entity.InferenceIngestionCandidate{}, err
	}
}

// ListStaleProcessingCandidates lists candidates whose processing state appears stale.
func (repository InferenceQueryRepositoryCircuitBreaker) ListStaleProcessingCandidates(staleBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	output := make(chan []entity.InferenceIngestionCandidate, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("list_stale_processing_candidates", config.Settings())
	errors := hystrix.Go("list_stale_processing_candidates", func() error {
		candidates, err := repository.InferenceQueryRepositoryInterface.ListStaleProcessingCandidates(staleBefore)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- candidates
		return nil
	}, nil)

	select {
	case candidates := <-output:
		return candidates, nil
	case err := <-errChan:
		return []entity.InferenceIngestionCandidate{}, err
	case err := <-errors:
		return []entity.InferenceIngestionCandidate{}, err
	}
}

// SelectModelFeedbackByUserModelID get model feedback by model ID
func (repository InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackByUserModelID(ctx context.Context, data types.GetModelFeedbackByUserModelID) (entity.ModelFeedback, error) {
	output := make(chan entity.ModelFeedback, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_model_feedback_by_user_model_id", config.Settings())
	errors := hystrix.Go("select_model_feedback_by_user_model_id", func() error {
		modelFeedback, err := repository.InferenceQueryRepositoryInterface.SelectModelFeedbackByUserModelID(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- modelFeedback
		return nil
	}, nil)

	select {
	case modelFeedback := <-output:
		return modelFeedback, nil
	case err := <-errChan:
		return entity.ModelFeedback{}, err
	case err := <-errors:
		return entity.ModelFeedback{}, err
	}
}

// SelectModelFeedbackAnswersByFeedbackID get model feedback answers by feedback ID
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackAnswersByFeedbackID(ctx context.Context, feedbackID string) ([]entity.ModelFeedbackAnswer, error) {
	output := make(chan []entity.ModelFeedbackAnswer, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_model_feedback_answers_by_feedback_id", config.Settings())
	errors := hystrix.Go("select_model_feedback_answers_by_feedback_id", func() error {
		modelFeedbackAnswers, err := repository.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackID(ctx, feedbackID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- modelFeedbackAnswers
		return nil
	}, nil)

	select {
	case modelFeedbackAnswers := <-output:
		return modelFeedbackAnswers, nil
	case err := <-errChan:
		return nil, err
	case err := <-errors:
		return nil, err
	}
}

// SelectModelFeedbacksByTenantID get every model feedback of a tenant
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbacksByTenantID(ctx context.Context, tenantID string) ([]entity.ModelFeedback, error) {
	output := make(chan []entity.ModelFeedback, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_model_feedbacks_by_tenant_id", config.Settings())
	errors := hystrix.Go("select_model_feedbacks_by_tenant_id", func() error {
		modelFeedbacks, err := repository.InferenceQueryRepositoryInterface.SelectModelFeedbacksByTenantID(ctx, tenantID)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- modelFeedbacks
		return nil
	}, nil)

	select {
	case modelFeedbacks := <-output:
		return modelFeedbacks, nil
	case err := <-errChan:
		return nil, err
	case err := <-errors:
		return nil, err
	}
}

// SelectModelFeedbackAnswersByFeedbackIDs get model feedback answers by feedback IDs
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectModelFeedbackAnswersByFeedbackIDs(ctx context.Context, feedbackIDs []string) ([]entity.ModelFeedbackAnswer, error) {
	output := make(chan []entity.ModelFeedbackAnswer, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_model_feedback_answers_by_feedback_ids", config.Settings())
	errors := hystrix.Go("select_model_feedback_answers_by_feedback_ids", func() error {
		modelFeedbackAnswers, err := repository.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackIDs(ctx, feedbackIDs)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- modelFeedbackAnswers
		return nil
	}, nil)

	select {
	case modelFeedbackAnswers := <-output:
		return modelFeedbackAnswers, nil
	case err := <-errChan:
		return nil, err
	case err := <-errors:
		return nil, err
	}
}

// SelectOnboardingModelQuestionnaireAnswers select onboarding model questionnaire answers
func (repository *InferenceQueryRepositoryCircuitBreaker) SelectOnboardingModelQuestionnaireAnswers(ctx context.Context, data types.GetOnboardingModelQuestionnaireAnswer) ([]entity.OnboardingModelQuestionnaireAnswer, error) {
	output := make(chan []entity.OnboardingModelQuestionnaireAnswer, 1)
	errChan := make(chan error, 1)

	hystrix.ConfigureCommand("select_onboarding_model_questionnaire_answers", config.Settings())
	errors := hystrix.Go("select_onboarding_model_questionnaire_answers", func() error {
		answers, err := repository.InferenceQueryRepositoryInterface.SelectOnboardingModelQuestionnaireAnswers(ctx, data)
		if err != nil {
			errChan <- err
			return nil
		}

		output <- answers
		return nil
	}, nil)

	select {
	case answers := <-output:
		return answers, nil
	case err := <-errChan:
		return nil, err
	case err := <-errors:
		return nil, err
	}
}
