package service

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"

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
	status entity.InferenceIngestionProcessingJobStatus,
	data types.HandleStudyServiceProcessingCallback,
) (string, error) {
	jobID := strings.TrimSpace(data.StudyServiceJobID)
	if jobID == "" {
		return "", nil
	}
	createdAt := data.JobCreatedAt
	if createdAt == nil && status == entity.InferenceIngestionProcessingJobStatusQueued {
		createdAt = data.OccurredAt
	}
	result, err := service.InferenceProcessingRunRepositoryInterface.OpenSkipRetryRun(ctx, repositoryTypes.OpenSkipRetryRun{
		TenantID:          candidate.TenantID,
		StudyInstanceUID:  candidate.StudyInstanceUID,
		CandidateID:       candidate.ID,
		StudyServiceJobID: jobID,
		RetryOfJobID:      strings.TrimSpace(data.RetryOfJobID),
		JobCreatedAt:      createdAt,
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
// retry that cannot be applied does not stop the others, nor the reconciliation
// of a run; the first such error is returned.
func (service *InferenceCommandService) adoptSkipRetries(ctx context.Context, tenantID, candidateID string, jobs []types.StudyServiceJob) error {
	tenantID, candidateID = strings.TrimSpace(tenantID), strings.TrimSpace(candidateID)
	var firstErr error
	for _, job := range retriedJobsFirst(jobs) {
		if trimmedPointerValue(job.RetryOfJobID) == "" || trimmedPointerValue(job.ProcessingRunID) != "" ||
			trimmedPointerValue(job.CandidateID) != candidateID || callbackValueMismatch(trimmedPointerValue(job.TenantID), tenantID) {
			continue
		}
		callback := reconciledStudyServiceCallback(candidateID, job)
		callback.TenantID = tenantID // the candidate must be of the tenant the jobs were asked for
		if _, err := service.HandleStudyServiceProcessingCallback(ctx, callback); err != nil {
			log.Printf("[Ingestion reconciliation worker] retried job not applied candidate_id=%s study_service_job_id=%s err=%v",
				candidateID, strings.TrimSpace(job.JobID), err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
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
	if err := service.adoptSkipRetriesOfCandidate(ctx, tenantID, candidateID); err != nil {
		log.Printf("[Ingestion reconciliation worker] retried jobs not adopted candidate_id=%s err=%v", candidateID, err)
	}
}

func (service *InferenceCommandService) adoptSkipRetriesOfCandidate(ctx context.Context, tenantID, candidateID string) error {
	jobs, err := service.ProcessingDispatcherInterface.GetJobsByCandidate(ctx, tenantID, strings.TrimSpace(candidateID))
	if err != nil {
		return err
	}
	return service.adoptSkipRetries(ctx, tenantID, candidateID, jobs)
}

const (
	// skipRetryCandidatesPerCycle bounds the job listings one cycle asks for a tenant.
	skipRetryCandidatesPerCycle = 25
	// skipRetryDeadLetterAttempts is how many cycles a dead letter that cannot
	// be applied is tried in: an hour with the default interval.
	skipRetryDeadLetterAttempts = 12
)

// deadLetterMemory counts, per tenant, the failed attempts on each dead letter;
// skipRetryDeadLetterAttempts means that it is done with. It holds only those
// study-service still lists, at most one page (250) for each tenant. A restart
// forgets it, which costs one more look at each.
type deadLetterMemory struct {
	mutex    sync.Mutex
	attempts map[string]map[string]int
}

// open drops what is no longer listed and returns the others still to be
// applied by candidate, the least tried first.
func (memory *deadLetterMemory) open(tenantID string, listed []types.StudyServiceCallbackDeadLetter) (candidates []string, letters map[string][]string) {
	memory.mutex.Lock()
	defer memory.mutex.Unlock()
	before, now := memory.attempts[tenantID], map[string]int{}
	letters = map[string][]string{}
	tried := map[string]int{}
	for _, letter := range listed {
		candidateID := strings.TrimSpace(letter.Payload.CandidateID)
		if candidateID == "" || strings.TrimSpace(letter.Payload.RetryOfJobID) == "" || strings.TrimSpace(letter.Payload.ProcessingRunID) != "" {
			continue
		}
		count := before[letter.DeadLetterID]
		now[letter.DeadLetterID] = count
		if count >= skipRetryDeadLetterAttempts {
			continue
		}
		if _, found := letters[candidateID]; !found {
			candidates = append(candidates, candidateID)
			tried[candidateID] = count
		}
		letters[candidateID] = append(letters[candidateID], letter.DeadLetterID)
		tried[candidateID] = min(tried[candidateID], count)
	}
	if memory.attempts == nil {
		memory.attempts = map[string]map[string]int{}
	}
	memory.attempts[tenantID] = now
	slices.SortStableFunc(candidates, func(a, b string) int { return tried[a] - tried[b] })
	return candidates, letters
}

func (memory *deadLetterMemory) record(tenantID string, letterIDs []string, applied bool) {
	memory.mutex.Lock()
	defer memory.mutex.Unlock()
	for _, id := range letterIDs {
		if applied {
			memory.attempts[tenantID][id] = skipRetryDeadLetterAttempts
		} else {
			memory.attempts[tenantID][id]++
		}
	}
}

// adoptUnreportedSkipRetries opens the run of each retry whose callbacks
// study-service gave up on. Nothing else would: the skipped run is finished, so
// the reconciler does not visit it, and the retry has no run to visit. Once per
// cycle it reads the dead letters of each tenant, and lists the jobs of a
// candidate only for dead letters it has not dealt with. The list also holds the
// later retries of a chain, which were ignored while this one was unknown.
func (service *InferenceCommandService) adoptUnreportedSkipRetries(ctx context.Context) {
	tenants, err := service.InferenceProcessingRunRepositoryInterface.ListIngestionTenants(ctx)
	if err != nil {
		log.Printf("[Ingestion reconciliation worker] tenants not listed for retried jobs err=%v", err)
		return
	}
	for _, tenantID := range tenants {
		listed, err := service.ProcessingDispatcherInterface.GetCallbackDeadLetters(ctx, tenantID)
		if err != nil {
			log.Printf("[Ingestion reconciliation worker] dead letters not read for retried jobs tenant_id=%s err=%v", tenantID, err)
			continue
		}
		candidates, letters := service.skipRetryDeadLetters.open(tenantID, listed)
		for _, candidateID := range candidates[:min(len(candidates), skipRetryCandidatesPerCycle)] {
			err := service.adoptSkipRetriesOfCandidate(ctx, tenantID, candidateID)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("[Ingestion reconciliation worker] retried jobs not adopted candidate_id=%s err=%v", candidateID, err)
			}
			service.skipRetryDeadLetters.record(tenantID, letters[candidateID], err == nil)
		}
	}
}
