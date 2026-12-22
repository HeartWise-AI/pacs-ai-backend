package service

import (
	"context"
	"errors"
	"log"
	"slices"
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

// adoptSkipRetries applies the retries of skipped jobs among jobs, for those
// whose callbacks were lost. A retry that cannot be applied does not stop the
// others, nor the reconciliation of a run.
func (service *InferenceCommandService) adoptSkipRetries(ctx context.Context, tenantID string, jobs []types.StudyServiceJob) {
	for _, job := range retriedJobsFirst(jobs) {
		candidateID := trimmedPointerValue(job.CandidateID)
		if trimmedPointerValue(job.RetryOfJobID) == "" || trimmedPointerValue(job.ProcessingRunID) != "" || candidateID == "" {
			continue
		}
		callback := reconciledStudyServiceCallback(candidateID, job)
		if callback.TenantID == "" {
			// The one the jobs were asked for.
			callback.TenantID = tenantID
		}
		if _, err := service.HandleStudyServiceProcessingCallback(ctx, callback); err != nil {
			log.Printf("[Ingestion reconciliation worker] retried job not applied candidate_id=%s study_service_job_id=%s err=%v",
				candidateID, strings.TrimSpace(job.JobID), err)
		}
	}
}

// retriedJobsFirst orders jobs by age, and each after the job it retries: the
// last retry of a chain must get the highest run number. study-service lists
// the newest first.
func retriedJobsFirst(jobs []types.StudyServiceJob) []types.StudyServiceJob {
	byAge := slices.Clone(jobs)
	slices.SortStableFunc(byAge, func(a, b types.StudyServiceJob) int {
		if a.CreatedAt == nil || b.CreatedAt == nil || a.CreatedAt.Equal(*b.CreatedAt) {
			return strings.Compare(a.JobID, b.JobID)
		}
		return a.CreatedAt.Compare(*b.CreatedAt)
	})
	unplaced := make(map[string]types.StudyServiceJob, len(byAge))
	for _, job := range byAge {
		unplaced[strings.TrimSpace(job.JobID)] = job
	}
	ordered := make([]types.StudyServiceJob, 0, len(byAge))
	for _, job := range byAge {
		var chain []types.StudyServiceJob
		for next, found := unplaced[strings.TrimSpace(job.JobID)]; found; next, found = unplaced[trimmedPointerValue(next.RetryOfJobID)] {
			delete(unplaced, strings.TrimSpace(next.JobID))
			chain = append(chain, next)
		}
		slices.Reverse(chain)
		ordered = append(ordered, chain...)
	}
	return ordered
}

// adoptSkipRetriesAfter is used when the reconciler has applied the state of
// job. If it was skipped, its callbacks were lost and those of its retry refused.
func (service *InferenceCommandService) adoptSkipRetriesAfter(ctx context.Context, tenantID, candidateID string, job types.StudyServiceJob) {
	if !strings.EqualFold(strings.TrimSpace(job.Status), string(entity.InferenceIngestionProcessingJobStatusSkipped)) {
		return
	}
	jobs, err := service.ProcessingDispatcherInterface.GetJobsByCandidate(ctx, tenantID, strings.TrimSpace(candidateID))
	if err != nil {
		log.Printf("[Ingestion reconciliation worker] jobs not listed candidate_id=%s err=%v", candidateID, err)
		return
	}
	service.adoptSkipRetries(ctx, tenantID, jobs)
}

// adoptUnreportedSkipRetries opens the run of each retry whose callbacks
// study-service gave up on. Nothing else would: the skipped run is finished, so
// the reconciler does not visit it, and the retry has no run to visit. Once per
// cycle it reads the dead letters of each tenant, and asks for a job only when
// its run is missing. A retry with a run is reconciled like any other.
func (service *InferenceCommandService) adoptUnreportedSkipRetries(ctx context.Context) {
	tenants, err := service.InferenceProcessingRunRepositoryInterface.ListIngestionTenants(ctx)
	if err != nil {
		log.Printf("[Ingestion reconciliation worker] tenants not listed for retried jobs err=%v", err)
		return
	}
	for _, tenantID := range tenants {
		if err := service.adoptUnreportedSkipRetriesOfTenant(ctx, tenantID); err != nil {
			log.Printf("[Ingestion reconciliation worker] unreported retried jobs not read tenant_id=%s err=%v", tenantID, err)
		}
	}
}

func (service *InferenceCommandService) adoptUnreportedSkipRetriesOfTenant(ctx context.Context, tenantID string) error {
	deadLetters, err := service.ProcessingDispatcherInterface.GetCallbackDeadLetters(ctx, tenantID)
	if err != nil {
		return err
	}
	runIDs := make([]string, 0)
	jobIDByRun := map[string]string{}
	for _, deadLetter := range deadLetters {
		jobID := strings.TrimSpace(deadLetter.JobID)
		runID := entity.SkipRetryRunID(jobID)
		if _, listed := jobIDByRun[runID]; listed || jobID == "" || strings.TrimSpace(deadLetter.Payload.RetryOfJobID) == "" ||
			strings.TrimSpace(deadLetter.Payload.ProcessingRunID) != "" {
			continue
		}
		jobIDByRun[runID] = jobID
		runIDs = append(runIDs, runID)
	}
	if len(runIDs) == 0 {
		return nil
	}
	stored, err := service.InferenceProcessingRunRepositoryInterface.ListStoredProcessingRunIDs(ctx, tenantID, runIDs)
	if err != nil {
		return err
	}
	jobs := make([]types.StudyServiceJob, 0)
	for _, runID := range runIDs {
		if slices.Contains(stored, runID) {
			continue
		}
		job, found, err := service.ProcessingDispatcherInterface.GetJobByID(ctx, tenantID, jobIDByRun[runID])
		if err != nil {
			return err
		}
		if found {
			jobs = append(jobs, job)
		}
	}
	service.adoptSkipRetries(ctx, tenantID, jobs)
	return nil
}
