package service

import (
	"context"
	"errors"
	"log"
	"strings"

	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// study-service skips a study that lacks the series a model needs, and runs the
// model again by itself, as a new job, when more series arrive. The skipped
// execution here is final, so the new job gets a run of its own. Its first
// event opens that run; the event then takes the path of any other callback.

// openSkipRetryRun returns the ID of the run of a job that retries a skipped
// one, or "" when there is nothing to open: the event is then ignored.
func (service *InferenceCommandService) openSkipRetryRun(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	modelName string,
	data types.HandleStudyServiceProcessingCallback,
) (string, error) {
	jobID := strings.TrimSpace(data.StudyServiceJobID)
	if jobID == "" {
		return "", nil
	}
	result, err := service.InferenceProcessingRunRepositoryInterface.OpenSkipRetryRun(ctx, repositoryTypes.OpenSkipRetryRun{
		TenantID:          candidate.TenantID,
		StudyInstanceUID:  candidate.StudyInstanceUID,
		CandidateID:       candidate.ID,
		ModelName:         modelName,
		StudyServiceJobID: jobID,
		RetryOfJobID:      strings.TrimSpace(data.RetryOfJobID),
		ExecutionID:       generateID(),
	})
	if err != nil {
		return "", err
	}
	if result.RunID == "" {
		log.Printf("[Ingestion callback] no run opened for a retried job candidate_id=%s study_service_job_id=%s reason=%q",
			candidate.ID, jobID, result.Reason)
		if result.NotYet {
			// An error, so study-service sends the event again.
			return "", errors.New(result.Reason)
		}
		return "", nil
	}
	if result.Created {
		log.Printf("[Ingestion callback] run opened for a retried job processing_run_id=%s candidate_id=%s", result.RunID, candidate.ID)
	}
	return result.RunID, nil
}

// adoptSkipRetries applies the retries of skipped jobs among the jobs
// study-service lists for a candidate, for those whose callbacks were lost. A
// retry that cannot be applied does not stop the reconciliation of the run.
func (service *InferenceCommandService) adoptSkipRetries(ctx context.Context, candidateID string, jobs []types.StudyServiceJob) {
	for _, job := range jobs {
		if trimmedPointerValue(job.RetryOfJobID) == "" || trimmedPointerValue(job.ProcessingRunID) != "" ||
			trimmedPointerValue(job.CandidateID) != candidateID {
			continue
		}
		if _, err := service.HandleStudyServiceProcessingCallback(ctx, reconciledStudyServiceCallback(candidateID, job)); err != nil {
			log.Printf("[Ingestion reconciliation worker] retried job not applied candidate_id=%s study_service_job_id=%s err=%v",
				candidateID, strings.TrimSpace(job.JobID), err)
		}
	}
}

// adoptSkipRetriesOfCandidate is used when the reconciler learns that a job was
// skipped: its callbacks were lost, and those of its retry were refused.
func (service *InferenceCommandService) adoptSkipRetriesOfCandidate(ctx context.Context, tenantID, candidateID string) {
	jobs, err := service.ProcessingDispatcherInterface.GetJobsByCandidate(ctx, tenantID, candidateID)
	if err != nil {
		log.Printf("[Ingestion reconciliation worker] jobs not listed candidate_id=%s err=%v", candidateID, err)
		return
	}
	service.adoptSkipRetries(ctx, candidateID, jobs)
}
