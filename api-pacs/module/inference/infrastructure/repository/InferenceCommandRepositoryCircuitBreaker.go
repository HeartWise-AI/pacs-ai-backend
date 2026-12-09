package repository

import (
	"context"

	"github.com/afex/hystrix-go/hystrix"

	hystrix_config "api-pacs/configs/hystrix"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// InferenceCommandRepositoryCircuitBreaker circuit breaker for inference command repository
type InferenceCommandRepositoryCircuitBreaker struct {
	repository.InferenceCommandRepositoryInterface
}

var config = hystrix_config.Config{}

// withCircuitFallback runs operation as the named hystrix command. An error
// returned by operation is passed through without counting against the
// circuit; fallback is the value returned alongside any error.
func withCircuitFallback[T any](name string, fallback T, operation func() (T, error)) (T, error) {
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

	select {
	case value := <-output:
		return value, nil
	case err := <-errChan:
		return fallback, err
	case err := <-errorsChannel:
		return fallback, err
	}
}

func withCircuit[T any](name string, operation func() (T, error)) (T, error) {
	var zero T
	return withCircuitFallback(name, zero, operation)
}

func withCircuitError(name string, operation func() error) error {
	_, err := withCircuit(name, func() (struct{}, error) {
		return struct{}{}, operation()
	})
	return err
}

// DeleteInferenceModel is the decorator for the inference command repository to delete inference model
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteInferenceModel(ctx context.Context, ID string) error {
	return withCircuitError("delete_inference_model", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteInferenceModel(ctx, ID)
	})
}

// DeleteInferenceIngestionJob is the decorator for the inference command repository to delete inference ingestion job
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteInferenceIngestionJob(ID string) error {
	return withCircuitError("delete_inference_ingestion_job", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteInferenceIngestionJob(ID)
	})
}

// DeleteInferenceIngestionJobByContainerID is the decorator for the inference command repository to delete inference ingestion jobs by container ID
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteInferenceIngestionJobByContainerID(tenantID, containerID string) error {
	return withCircuitError("delete_inference_ingestion_job_by_container_id", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteInferenceIngestionJobByContainerID(tenantID, containerID)
	})
}

// DeleteModelFeedback is the decorator for the inference command repository to delete model feedback
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteModelFeedback(ctx context.Context, ID string) error {
	return withCircuitError("delete_model_feedback", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteModelFeedback(ctx, ID)
	})
}

// DeleteModelFeedbackAnswer is the decorator for the inference command repository to delete model feedback answer
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteModelFeedbackAnswer(ctx context.Context, ID string) error {
	return withCircuitError("delete_model_feedback_answer", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteModelFeedbackAnswer(ctx, ID)
	})
}

// DeleteOnboardingModelQuestionnaireAnswer is the decorator for the inference command repository to delete onboarding model questionnaire answer
func (repository *InferenceCommandRepositoryCircuitBreaker) DeleteOnboardingModelQuestionnaireAnswer(ctx context.Context, ID string) error {
	return withCircuitError("delete_onboarding_model_questionnaire_answer", func() error {
		return repository.InferenceCommandRepositoryInterface.DeleteOnboardingModelQuestionnaireAnswer(ctx, ID)
	})
}

// InsertModelFeedbackAnswer is the decorator for the inference command repository to insert model feedback answer
func (repository *InferenceCommandRepositoryCircuitBreaker) InsertModelFeedbackAnswer(ctx context.Context, data types.AddModelFeedbackAnswer) error {
	return withCircuitError("insert_model_feedback_answer", func() error {
		return repository.InferenceCommandRepositoryInterface.InsertModelFeedbackAnswer(ctx, data)
	})
}

// InsertInferenceModel is the decorator for the inference command repository to insert inference model
func (repository *InferenceCommandRepositoryCircuitBreaker) InsertInferenceModel(ctx context.Context, data types.AddInferenceModel) error {
	return withCircuitError("insert_inference_model", func() error {
		return repository.InferenceCommandRepositoryInterface.InsertInferenceModel(ctx, data)
	})
}

// InsertInferenceIngestionJob is the decorator for the inference command repository to insert inference ingestion job
func (repository *InferenceCommandRepositoryCircuitBreaker) InsertInferenceIngestionJob(data types.CreateInferenceIngestionJob) error {
	return withCircuitError("insert_inference_ingestion_job", func() error {
		return repository.InferenceCommandRepositoryInterface.InsertInferenceIngestionJob(data)
	})
}

// InsertInferenceIngestionProcessingJob is the decorator for the inference command repository to insert inference ingestion processing job
func (repository *InferenceCommandRepositoryCircuitBreaker) InsertInferenceIngestionProcessingJob(data types.AddInferenceIngestionProcessingJob) error {
	return withCircuitError("insert_inference_ingestion_processing_job", func() error {
		return repository.InferenceCommandRepositoryInterface.InsertInferenceIngestionProcessingJob(data)
	})
}

// UpdateInferenceIngestionProcessingJob is the decorator for the inference command repository to update inference ingestion processing job
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateInferenceIngestionProcessingJob(data types.UpdateInferenceIngestionProcessingJob) error {
	return withCircuitError("update_inference_ingestion_processing_job", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateInferenceIngestionProcessingJob(data)
	})
}

// UpsertIngestionCandidate is the decorator for the inference command repository to upsert ingestion candidate
func (repository *InferenceCommandRepositoryCircuitBreaker) UpsertIngestionCandidate(data types.UpsertIngestionCandidate) error {
	return withCircuitError("upsert_ingestion_candidate", func() error {
		return repository.InferenceCommandRepositoryInterface.UpsertIngestionCandidate(data)
	})
}

// UpsertIngestionCandidates atomically publishes a complete candidate bootstrap.
func (repository *InferenceCommandRepositoryCircuitBreaker) UpsertIngestionCandidates(ctx context.Context, data []types.UpsertIngestionCandidate) error {
	return withCircuitError("upsert_ingestion_candidates", func() error {
		return repository.InferenceCommandRepositoryInterface.UpsertIngestionCandidates(ctx, data)
	})
}

// UpsertRetrievedIngestionCandidates atomically publishes a complete local bootstrap.
func (repository *InferenceCommandRepositoryCircuitBreaker) UpsertRetrievedIngestionCandidates(ctx context.Context, data []types.UpsertIngestionCandidate) error {
	return withCircuitError("upsert_retrieved_ingestion_candidates", func() error {
		return repository.InferenceCommandRepositoryInterface.UpsertRetrievedIngestionCandidates(ctx, data)
	})
}

// InsertOnboardingModelQuestionnaireAnswer is the decorator for the inference command repository to insert onboarding model questionnaire answer
func (repository *InferenceCommandRepositoryCircuitBreaker) InsertOnboardingModelQuestionnaireAnswer(ctx context.Context, data types.AddOnboardingModelQuestionnaireAnswer) error {
	return withCircuitError("insert_onboarding_model_questionnaire_answer", func() error {
		return repository.InferenceCommandRepositoryInterface.InsertOnboardingModelQuestionnaireAnswer(ctx, data)
	})
}

// UpdateInferenceModel is the decorator for the inference command repository to update inference model
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateInferenceModel(ctx context.Context, data types.UpdateInferenceModel) error {
	return withCircuitError("update_inference_model", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateInferenceModel(ctx, data)
	})
}

// UpdateInferenceIngestionJob is the decorator for the inference command repository to update an inference ingestion job
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateInferenceIngestionJob(data types.UpdateInferenceIngestionJob) error {
	return withCircuitError("update_inference_ingestion_job", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJob(data)
	})
}

// UpgradeInferenceIngestionJob is the circuit-breaker decorator for safe job retargeting.
func (repository *InferenceCommandRepositoryCircuitBreaker) UpgradeInferenceIngestionJob(data types.UpgradeInferenceIngestionJob) error {
	return withCircuitError("upgrade_inference_ingestion_job", func() error {
		return repository.InferenceCommandRepositoryInterface.UpgradeInferenceIngestionJob(data)
	})
}

// UpdateInferenceIngestionJobStatus is the decorator for the inference command repository to update the status of an inference ingestion job
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateInferenceIngestionJobStatus(ID string, status entity.InferenceIngestionJobStatus) error {
	return withCircuitError("update_inference_ingestion_job_status", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobStatus(ID, status)
	})
}

// UpdateInferenceIngestionJobLastExecutedAt is the decorator for the inference command repository to update last executed at of an inference ingestion job
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateInferenceIngestionJobLastExecutedAt(ID string) error {
	return withCircuitError("update_inference_ingestion_job_last_executed_at", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobLastExecutedAt(ID)
	})
}

// UpdateCandidateStatus is the decorator for the inference command repository to update ingestion candidate status
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateCandidateStatus(ID string, status entity.InferenceIngestionCandidateStatus) error {
	return withCircuitError("update_candidate_status", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateCandidateStatus(ID, status)
	})
}

// SaveCandidateOrthancJobIDs is the decorator for the inference command repository to store Orthanc job IDs
func (repository *InferenceCommandRepositoryCircuitBreaker) SaveCandidateOrthancJobIDs(ID string, orthancJobIDs []string) error {
	return withCircuitError("save_candidate_orthanc_job_ids", func() error {
		return repository.InferenceCommandRepositoryInterface.SaveCandidateOrthancJobIDs(ID, orthancJobIDs)
	})
}

// UpdateCandidateRetrievalState is the decorator for the inference command repository to store retrieval state
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateCandidateRetrievalState(data types.UpdateCandidateRetrievalState) error {
	return withCircuitError("update_candidate_retrieval_state", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateCandidateRetrievalState(data)
	})
}

// UpdateCandidateDispatchState is the decorator for the inference command repository to store dispatch state
func (repository *InferenceCommandRepositoryCircuitBreaker) UpdateCandidateDispatchState(data types.UpdateCandidateDispatchState) error {
	return withCircuitError("update_candidate_dispatch_state", func() error {
		return repository.InferenceCommandRepositoryInterface.UpdateCandidateDispatchState(data)
	})
}

// ReplaceInferenceModelRegistration is the circuit-breaker decorator for an
// atomic inference model registration replacement.
func (repository *InferenceCommandRepositoryCircuitBreaker) ReplaceInferenceModelRegistration(
	ctx context.Context,
	data types.ReplaceInferenceModelRegistration,
) (entity.InferenceModelDeployment, error) {
	return withCircuit("replace_inference_model_registration", func() (entity.InferenceModelDeployment, error) {
		return repository.InferenceCommandRepositoryInterface.ReplaceInferenceModelRegistration(ctx, data)
	})
}

// RestoreInferenceModelRegistration is the circuit-breaker decorator for an
// atomic registration rollback.
func (repository *InferenceCommandRepositoryCircuitBreaker) RestoreInferenceModelRegistration(
	ctx context.Context,
	data types.RestoreInferenceModelRegistration,
) error {
	return withCircuitError("restore_inference_model_registration", func() error {
		return repository.InferenceCommandRepositoryInterface.RestoreInferenceModelRegistration(ctx, data)
	})
}

// MarkCandidateRetrievalQueued is the decorator for the inference command repository to mark ingestion candidate retrieval queued
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateRetrievalQueued(ID string) error {
	return withCircuitError("mark_candidate_retrieval_queued", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateRetrievalQueued(ID)
	})
}

// MarkCandidateRetrieved is the decorator for the inference command repository to mark ingestion candidate retrieved
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateRetrieved(ID string) error {
	return withCircuitError("mark_candidate_retrieved", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateRetrieved(ID)
	})
}

// MarkCandidateRetrievedWithContext is the decorator for the inference command repository to mark ingestion candidate retrieved with retrieval context
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateRetrievedWithContext(data types.UpdateCandidateRetrievalState) error {
	return withCircuitError("mark_candidate_retrieved_with_context", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(data)
	})
}

// MarkCandidateDisappeared is the decorator for the inference command repository to mark ingestion candidate disappeared
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateDisappeared(ID string) error {
	return withCircuitError("mark_candidate_disappeared", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateDisappeared(ID)
	})
}

// MarkCandidateFailed is the decorator for the inference command repository to mark ingestion candidate failed
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateFailed(ID string) error {
	return withCircuitError("mark_candidate_failed", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateFailed(ID)
	})
}

// MarkCandidateFailedWithContext is the decorator for the inference command repository to mark ingestion candidate failed with retrieval context
func (repository *InferenceCommandRepositoryCircuitBreaker) MarkCandidateFailedWithContext(data types.UpdateCandidateRetrievalState) error {
	return withCircuitError("mark_candidate_failed_with_context", func() error {
		return repository.InferenceCommandRepositoryInterface.MarkCandidateFailedWithContext(data)
	})
}

// IncrementCandidateMissingPolls is the decorator for the inference command repository to increment candidate missing polls
func (repository *InferenceCommandRepositoryCircuitBreaker) IncrementCandidateMissingPolls(ID string) error {
	return withCircuitError("increment_candidate_missing_polls", func() error {
		return repository.InferenceCommandRepositoryInterface.IncrementCandidateMissingPolls(ID)
	})
}

// UpsertModelFeedback is the decorator for the inference command repository to upsert model feedback
func (repository *InferenceCommandRepositoryCircuitBreaker) UpsertModelFeedback(ctx context.Context, data types.UpsertModelFeedback) error {
	return withCircuitError("upsert_model_feedback", func() error {
		return repository.InferenceCommandRepositoryInterface.UpsertModelFeedback(ctx, data)
	})
}
