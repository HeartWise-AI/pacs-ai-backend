package repository

import (
	"context"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

type InferenceCommandRepositoryInterface interface {
	// DeleteInferenceModel deletes an inference model
	DeleteInferenceModel(ctx context.Context, ID string) error
	// DeleteInferenceIngestionJob deletes an inference ingestion job
	DeleteInferenceIngestionJob(ID string) error
	// DeleteModelFeedback deletes model feedback
	DeleteModelFeedback(ctx context.Context, ID string) error
	// DeleteModelFeedbackAnswer deletes model feedback answer
	DeleteModelFeedbackAnswer(ctx context.Context, ID string) error
	// DeleteOnboardingModelQuestionnaireAnswer deletes onboarding model questionnaire answer
	DeleteOnboardingModelQuestionnaireAnswer(ctx context.Context, ID string) error
	// InsertModelFeedbackAnswer inserts a new  model feedback answer
	InsertModelFeedbackAnswer(ctx context.Context, data types.AddModelFeedbackAnswer) error
	// InsertInferenceModel inserts an inference model
	InsertInferenceModel(ctx context.Context, data types.AddInferenceModel) error
	// ReserveInferenceModelRegistration claims a tenant+name identity before create.
	ReserveInferenceModelRegistration(ctx context.Context, data types.ReserveInferenceModelRegistration) error
	// ReleaseInferenceModelRegistration drops a reservation owned by a failed create.
	ReleaseInferenceModelRegistration(ctx context.Context, data types.ReleaseInferenceModelRegistration) error
	// InsertInferenceIngestionJob inserts a new inference ingestion job
	InsertInferenceIngestionJob(data types.CreateInferenceIngestionJob) error
	// DeleteInferenceIngestionJobByContainerID deletes inference ingestion jobs by container ID
	DeleteInferenceIngestionJobByContainerID(tenantID, containerID string) error
	// InsertInferenceIngestionProcessingJob inserts a new inference ingestion processing job
	InsertInferenceIngestionProcessingJob(data types.AddInferenceIngestionProcessingJob) error
	// UpdateInferenceIngestionProcessingJob updates an inference ingestion processing job
	UpdateInferenceIngestionProcessingJob(data types.UpdateInferenceIngestionProcessingJob) error
	// MarkInferenceIngestionProcessingJobQueuedIfPending atomically queues a still-pending execution.
	MarkInferenceIngestionProcessingJobQueuedIfPending(data types.MarkQueuedProcessingDispatch) (updated bool, err error)
	// MarkInferenceIngestionProcessingJobQueuedFromFailedRetry atomically re-queues a failed execution for a distinct study-service job.
	MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(data types.MarkQueuedProcessingDispatch) (updated bool, err error)
	// CorrelateInferenceIngestionProcessingStudyServiceJob sets study_service_job_id only when empty.
	CorrelateInferenceIngestionProcessingStudyServiceJob(jobID, studyServiceJobID string) error
	// MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion queues a pending
	// uncorrelated execution for an AlreadyPresent reuse while clearing planned model_version.
	MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(data types.MarkQueuedProcessingDispatch) (updated bool, err error)
	// InsertOnboardingModelQuestionnaireAnswer inserts an onboarding model questionnaire answer
	InsertOnboardingModelQuestionnaireAnswer(ctx context.Context, data types.AddOnboardingModelQuestionnaireAnswer) error
	// UpdateInferenceModel updates an inference model
	UpdateInferenceModel(ctx context.Context, data types.UpdateInferenceModel) error
	// UpdateInferenceIngestionJob updates an inference ingestion job
	UpdateInferenceIngestionJob(data types.UpdateInferenceIngestionJob) error
	// UpgradeInferenceIngestionJob atomically retargets a safe, stopped ingestion job.
	UpgradeInferenceIngestionJob(data types.UpgradeInferenceIngestionJob) error
	// UpdateInferenceIngestionJobStatus updates the status of an inference ingestion job
	UpdateInferenceIngestionJobStatus(ID string, status entity.InferenceIngestionJobStatus) error
	// UpdateInferenceIngestionJobLastExecutedAt updates last executed at of infererence ingestion job
	UpdateInferenceIngestionJobLastExecutedAt(ID string) error
	// ReplaceInferenceModelRegistration atomically replaces an expected active
	// deployment and mints a new activation identity. previous is the rollback
	// baseline; committed is the stamped active deployment.
	ReplaceInferenceModelRegistration(ctx context.Context, data types.ReplaceInferenceModelRegistration) (previous, committed entity.InferenceModelDeployment, err error)
	// RestoreInferenceModelRegistration atomically restores a previously
	// captured deployment and mints a distinct activation for the restoration.
	RestoreInferenceModelRegistration(ctx context.Context, data types.RestoreInferenceModelRegistration) (committed entity.InferenceModelDeployment, err error)
	// UpsertIngestionCandidate upserts an ingestion candidate
	UpsertIngestionCandidate(data types.UpsertIngestionCandidate) error
	// UpsertIngestionCandidates atomically creates or refreshes a complete
	// candidate set without advancing its retrieval state.
	UpsertIngestionCandidates(ctx context.Context, data []types.UpsertIngestionCandidate) error
	// UpsertRetrievedIngestionCandidates atomically creates or refreshes a complete
	// set of local candidates and marks them retrieved.
	UpsertRetrievedIngestionCandidates(ctx context.Context, data []types.UpsertIngestionCandidate) error
	// UpdateCandidateStatus updates the status of an ingestion candidate
	UpdateCandidateStatus(ID string, status entity.InferenceIngestionCandidateStatus) error
	// SaveCandidateOrthancJobIDs stores Orthanc job IDs for an ingestion candidate
	SaveCandidateOrthancJobIDs(ID string, orthancJobIDs []string) error
	// UpdateCandidateRetrievalState stores retrieval state and error details for an ingestion candidate
	UpdateCandidateRetrievalState(data types.UpdateCandidateRetrievalState) error
	// UpdateCandidateDispatchState stores study-service dispatch state for an ingestion candidate
	UpdateCandidateDispatchState(data types.UpdateCandidateDispatchState) error
	// MarkCandidateRetrievalQueued marks an ingestion candidate as retrieval queued
	MarkCandidateRetrievalQueued(ID string) error
	// MarkCandidateRetrieved marks an ingestion candidate as retrieved
	MarkCandidateRetrieved(ID string) error
	// MarkCandidateRetrievedWithContext marks an ingestion candidate as retrieved with retrieval context
	MarkCandidateRetrievedWithContext(data types.UpdateCandidateRetrievalState) error
	// MarkCandidateDisappeared marks an ingestion candidate as disappeared
	MarkCandidateDisappeared(ID string) error
	// MarkCandidateFailed marks an ingestion candidate as failed
	MarkCandidateFailed(ID string) error
	// MarkCandidateFailedWithContext marks an ingestion candidate as failed with retrieval context
	MarkCandidateFailedWithContext(data types.UpdateCandidateRetrievalState) error
	// IncrementCandidateMissingPolls increments missing polls of an ingestion candidate
	IncrementCandidateMissingPolls(ID string) error
	// UpsertModelFeedback upserts model feedback
	UpsertModelFeedback(ctx context.Context, data types.UpsertModelFeedback) error
}
