package service

import (
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// A dispatch to study-service runs in a goroutine of this process: it waits
// for a dispatch slot, makes sure the model container answers, and retries.
// Nothing durable says "a dispatch is under way", so a gateway restart loses
// it: the candidate stays RETRIEVED and its execution stays pending for ever.
//
// liveStudyServiceDispatches is the in-process record of dispatches under way.
// The reconciliation worker uses it to tell an orphaned execution from one
// that is merely slow, and to start at most one recovery per execution.
var liveStudyServiceDispatches = &studyServiceDispatchTracker{live: map[string]int{}}

type studyServiceDispatchTracker struct {
	mu   sync.Mutex
	live map[string]int
}

func studyServiceDispatchKey(tenantID, processingRunID, candidateID, modelName string) string {
	return strings.TrimSpace(tenantID) + "\x1f" + strings.TrimSpace(processingRunID) + "\x1f" +
		strings.TrimSpace(candidateID) + "\x1f" + strings.TrimSpace(modelName)
}

func (tracker *studyServiceDispatchTracker) begin(key string) {
	tracker.mu.Lock()
	tracker.live[key]++
	tracker.mu.Unlock()
}

// beginIfIdle registers a dispatch only when none is under way for the key.
func (tracker *studyServiceDispatchTracker) beginIfIdle(key string) bool {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.live[key] > 0 {
		return false
	}
	tracker.live[key]++
	return true
}

func (tracker *studyServiceDispatchTracker) end(key string) {
	tracker.mu.Lock()
	if tracker.live[key]--; tracker.live[key] <= 0 {
		delete(tracker.live, key)
	}
	tracker.mu.Unlock()
}

func (tracker *studyServiceDispatchTracker) isLive(key string) bool {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	return tracker.live[key] > 0
}

// studyServiceDispatchHandoffs makes the handoff of an execution to
// study-service and its cancellation by a user mutually exclusive. A dispatch
// holds the execution's key during each attempt, from the check that the
// execution is still pending until the answer is recorded, and not while it
// waits to try again. A cancellation waits for the attempt in flight, which
// ends within studyServiceDispatchAttemptTimeout. So a cancellation knows
// whether study-service took the execution, and a dispatch that goes on after
// a cancellation finds the execution cancelled and sends nothing.
//
// The lock only gives the better answer. The execution's row decides: a
// terminal status is final, so a job accepted, started or finished after the
// cancellation changes nothing.
var studyServiceDispatchHandoffs = &dispatchHandoffLock{held: map[string]*dispatchHandoff{}}

type dispatchHandoffLock struct {
	mu   sync.Mutex
	held map[string]*dispatchHandoff
}

type dispatchHandoff struct {
	slot chan struct{}
	refs int
}

func (lock *dispatchHandoffLock) entry(key string) *dispatchHandoff {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	handoff, ok := lock.held[key]
	if !ok {
		handoff = &dispatchHandoff{slot: make(chan struct{}, 1)}
		lock.held[key] = handoff
	}
	handoff.refs++
	return handoff
}

func (lock *dispatchHandoffLock) drop(key string, handoff *dispatchHandoff) {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if handoff.refs--; handoff.refs <= 0 {
		delete(lock.held, key)
	}
}

// acquire waits for the key and returns the function that releases it.
func (lock *dispatchHandoffLock) acquire(key string) func() {
	handoff := lock.entry(key)
	handoff.slot <- struct{}{}
	return func() {
		<-handoff.slot
		lock.drop(key, handoff)
	}
}

// acquireBefore waits for the key until the deadline. A free key is taken even
// after it.
func (lock *dispatchHandoffLock) acquireBefore(key string, deadline time.Time) (func(), bool) {
	if release, ok := lock.tryAcquire(key); ok {
		return release, true
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	handoff := lock.entry(key)
	select {
	case handoff.slot <- struct{}{}:
		return func() {
			<-handoff.slot
			lock.drop(key, handoff)
		}, true
	case <-timer.C:
		lock.drop(key, handoff)
		return nil, false
	}
}

// tryAcquire takes the key only when nobody holds it.
func (lock *dispatchHandoffLock) tryAcquire(key string) (func(), bool) {
	handoff := lock.entry(key)
	select {
	case handoff.slot <- struct{}{}:
		return func() {
			<-handoff.slot
			lock.drop(key, handoff)
		}, true
	default:
		lock.drop(key, handoff)
		return nil, false
	}
}

// redispatchOrphanedExecution dispatches again an automatic execution whose
// dispatch was lost, typically by a gateway restart. The caller has already
// asked study-service, by processing run and by candidate, and found no job
// for it. It returns whether a dispatch was started and, when not, why.
//
// The rule is deliberately narrow. Everything must hold:
//   - the run was started automatically and is not finished;
//   - the execution is still pending and has no study-service job;
//   - its candidate has been retrieved, so nothing else will dispatch it
//     (a candidate that is still growing or queued for retrieval is dispatched
//     by the retrieval worker when its time comes);
//   - both have been in that state longer than the pending threshold, so a
//     dispatch that is about to start is not raced;
//   - the execution has not been pending longer than the re-dispatch age
//     limit: a study that old is not sent to a model unasked;
//   - no dispatch for it is under way in this process;
//   - its ingestion job is running and names the same model.
//
// The dispatch itself is the ordinary one: it re-reads the execution and does
// nothing unless it is still pending, it uses the candidate ID as request ID,
// and study-service answers an automatic request for a study and model it is
// already processing with that existing job instead of creating a second one.
type orphanedExecutionRecoveryResult struct {
	Started     bool
	ShouldClose bool
	SkipReason  entity.InferenceIngestionProcessingJobSkipReasonCode
	Reason      string
}

func (service *InferenceCommandService) redispatchOrphanedExecution(
	run entity.InferenceIngestionProcessingRun,
	candidate entity.InferenceIngestionCandidate,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	config processingReconciliationConfig,
) orphanedExecutionRecoveryResult {
	// The key is the one the ordinary dispatch registers itself under, from
	// the moment it is scheduled, including while it waits for a dispatch slot.
	key := studyServiceDispatchKey(candidate.TenantID, run.ID, execution.CandidateID, execution.ModelName)
	switch {
	case run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerAuto:
		return orphanedExecutionRecoveryResult{Reason: "run was not started automatically"}
	case run.Phase == entity.InferenceIngestionProcessingRunPhaseTerminal:
		return orphanedExecutionRecoveryResult{Reason: "run is finished"}
	case execution.Status != entity.InferenceIngestionProcessingJobStatusPending || execution.HasStudyServiceJob():
		return orphanedExecutionRecoveryResult{Reason: "execution was already dispatched"}
	case liveStudyServiceDispatches.isLive(key):
		// A dispatch still under way (for example waiting a long time for a
		// dispatch slot during a backlog) is neither an orphan to dispatch
		// again nor one to close: closing it would make that dispatch find
		// the execution skipped and drop the work.
		return orphanedExecutionRecoveryResult{Reason: "a dispatch is under way"}
	case run.IsPartialExam():
		// The run of a model on a part of its exam (partial_exam.go) is
		// sent by the pass that planned it, with the series it counted,
		// which are not kept. One that was never sent (that process
		// stopped) is not sent again, least of all as a run on the whole
		// exam: once no dispatch can still hold it, it is closed, and the
		// next pass plans a new one on the exam as it is then.
		pendingSince := processingExecutionStateChangedAt(execution, run)
		if pendingSince.IsZero() || now.Before(pendingSince.Add(max(config.PendingStaleAfter, partialRunNeverSentAfter))) {
			return orphanedExecutionRecoveryResult{Reason: "the run on a partial exam may still be sent by the pass that planned it"}
		}
		return orphanedExecutionRecoveryResult{
			ShouldClose: true,
			SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan,
			Reason:      "the run on a partial exam was never sent",
		}
	case candidate.Status == entity.InferenceIngestionCandidateStatusDisappeared ||
		candidate.Status == entity.InferenceIngestionCandidateStatusFailed:
		return orphanedExecutionRecoveryResult{
			ShouldClose: true,
			SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonNoUsableDICOM,
			Reason:      "candidate is " + string(candidate.Status) + ", so the execution cannot be dispatched",
		}
	case candidate.Status != entity.InferenceIngestionCandidateStatusRetrieved:
		return orphanedExecutionRecoveryResult{Reason: "candidate is " + string(candidate.Status) + ", not retrieved"}
	case strings.TrimSpace(candidate.ID) == "" || strings.TrimSpace(candidate.ID) != strings.TrimSpace(execution.CandidateID):
		return orphanedExecutionRecoveryResult{Reason: "candidate does not match the execution"}
	}
	threshold := config.PendingStaleAfter
	pendingSince := processingExecutionStateChangedAt(execution, run)
	if pendingSince.IsZero() || now.Before(pendingSince.Add(threshold)) {
		return orphanedExecutionRecoveryResult{Reason: "execution has not been pending long enough"}
	}
	retrievedAt := candidateRetrievedAt(candidate)
	if retrievedAt.IsZero() || now.Before(retrievedAt.Add(threshold)) {
		return orphanedExecutionRecoveryResult{Reason: "candidate was retrieved a moment ago"}
	}
	// The execution could not be sent before its study was here, however old
	// the run is.
	dispatchableSince := pendingSince
	if retrievedAt.After(dispatchableSince) {
		dispatchableSince = retrievedAt
	}
	if config.RedispatchMaxAge > 0 && now.After(dispatchableSince.Add(config.RedispatchMaxAge)) {
		return orphanedExecutionRecoveryResult{
			ShouldClose: true,
			SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan,
			Reason:      "execution exceeded the automatic dispatch recovery window",
		}
	}
	if err := service.requireManagedIngestionReady(); err != nil {
		return orphanedExecutionRecoveryResult{Reason: "model manager is not ready"}
	}
	job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
	if err != nil {
		return orphanedExecutionRecoveryResult{Reason: "ingestion job cannot be read: " + err.Error()}
	}
	switch {
	case job.Status != entity.InferenceIngestionJobStatusRunning:
		return orphanedExecutionRecoveryResult{Reason: "ingestion job is " + string(job.Status)}
	case strings.TrimSpace(job.TenantID) != strings.TrimSpace(run.TenantID):
		return orphanedExecutionRecoveryResult{Reason: "ingestion job belongs to another workspace"}
	case strings.TrimSpace(job.ModelName) != strings.TrimSpace(execution.ModelName):
		return orphanedExecutionRecoveryResult{Reason: "ingestion job names another model"}
	}
	// A retrieved candidate is not enough: the execution is sent only on an
	// exam that is complete now (exam_completeness_gate.go). Otherwise it
	// stays pending and is looked at again on the next pass.
	if examCompleteGateEnabled() {
		decision, _, gateErr := service.examCompleteness(context.Background(), candidateExamQuery(job, candidate.StudyInstanceUID))
		if gateErr != nil {
			return orphanedExecutionRecoveryResult{Reason: "the exam cannot be verified complete: " + gateErr.Error()}
		}
		if !decision.Complete {
			return orphanedExecutionRecoveryResult{Reason: "the exam is not complete: " + string(decision.Reason)}
		}
	}
	if !liveStudyServiceDispatches.beginIfIdle(key) {
		return orphanedExecutionRecoveryResult{Reason: "a dispatch is under way"}
	}
	if examCompleteGateEnabled() {
		// Claimed like any execution about to be sent: not while the viewer
		// runs the model on the exam, and not while another path sends it
		// (ClaimExecutionForDispatch).
		claimErr := service.claimExecutionForDispatch(context.Background(), repositoryTypes.ClaimExecutionForDispatch{
			TenantID: run.TenantID, StudyInstanceUID: candidate.StudyInstanceUID,
			ProcessingRunID: run.ID, CandidateID: candidate.ID, ModelName: execution.ModelName,
		})
		if claimErr != nil {
			liveStudyServiceDispatches.end(key)
			switch claimErr.Error() {
			case apiError.RunAlreadyActive:
				return orphanedExecutionRecoveryResult{Reason: "the viewer runs the model on the exam"}
			case apiError.DuplicateRecord, apiError.DispatchUnderWay:
				return orphanedExecutionRecoveryResult{Reason: "the execution is claimed by a dispatch"}
			}
			return orphanedExecutionRecoveryResult{Reason: "the execution cannot be claimed: " + claimErr.Error()}
		}
	}
	log.Printf("[Ingestion reconciliation worker] re-dispatching orphaned execution processing_run_id=%s execution_id=%s candidate_id=%s ingestion_job_id=%s model_name=%s pending_since=%s",
		run.ID, execution.ID, candidate.ID, job.ID, execution.ModelName, formatEasternTime(pendingSince))
	go func() {
		defer liveStudyServiceDispatches.end(key)
		sent, err := service.runStudyServiceDispatch(job, candidate, run.ID, strings.TrimSpace(candidate.ID), "", "")
		service.finishDispatchClaim(key, sent)
		if err != nil && isPermanentRedispatchError(err) {
			service.failUndispatchableExecution(run, candidate, job, execution, err)
		}
	}()
	return orphanedExecutionRecoveryResult{Started: true}
}

// candidateRetrievedAt returns when the candidate became RETRIEVED;
// updated_at also moves when the study is merely seen again by the poller.
func candidateRetrievedAt(candidate entity.InferenceIngestionCandidate) time.Time {
	if candidate.RetrievedAt != nil {
		return *candidate.RetrievedAt
	}
	return candidate.UpdatedAt
}

// isPermanentRedispatchError reports whether a recovered dispatch failed for a
// reason the next cycle cannot change: what it needs (the model registration,
// the execution, the candidate's data) no longer exists or is not valid.
func isPermanentRedispatchError(err error) bool {
	for _, code := range []string{apiError.MissingRecord, apiError.InvalidPayload} {
		if message := err.Error(); message == code || strings.HasSuffix(message, ": "+code) {
			return true
		}
	}
	return false
}

// failUndispatchableExecution ends an execution whose recovered dispatch can
// never succeed. The ordinary dispatch fails the execution itself for most
// errors; it cannot when the error comes before it knows the execution, and
// such an execution was dispatched again, and failed again, at every cycle.
// Only an execution that is still pending is failed.
func (service *InferenceCommandService) failUndispatchableExecution(
	run entity.InferenceIngestionProcessingRun,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	execution entity.InferenceIngestionProcessingJob,
	dispatchErr error,
) {
	log.Printf("[Ingestion reconciliation worker] failing execution that cannot be dispatched processing_run_id=%s execution_id=%s candidate_id=%s model_name=%s err=%v",
		run.ID, execution.ID, candidate.ID, execution.ModelName, dispatchErr)
	runID := run.ID
	service.recordFailedProcessingDispatchWithAttention(
		context.Background(), candidate, job,
		types.DispatchStudyRequest{ProcessingRunID: &runID, Modality: canonicalStudyServiceModality(job.DICOMModality)},
		fmt.Errorf("study was not sent to the model: its dispatch was lost and cannot be started again (%w); reprocess the study if it is still needed", dispatchErr),
		entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	)
}

// launchStudyServiceDispatch runs one dispatch in the background. The caller
// has registered key in liveStudyServiceDispatches; it is released when the
// dispatch has ended, whatever its outcome.
func (service *InferenceCommandService) launchStudyServiceDispatch(
	key string,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) {
	go func() {
		defer liveStudyServiceDispatches.end(key)
		sent, _ := service.runStudyServiceDispatch(job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent, selection...)
		service.finishDispatchClaim(key, sent)
	}()
}

// runStudyServiceDispatch waits for a dispatch slot, dispatches, and returns
// whether the execution was sent, and the final error after logging it. An
// execution that is no longer pending (cancelled meanwhile) is not sent and
// is no error: its claim is given back, never completed.
func (service *InferenceCommandService) runStudyServiceDispatch(
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) (bool, error) {
	if limiter := service.StudyServiceDispatchSemaphore; limiter != nil {
		limiter <- struct{}{}
		defer func() {
			<-limiter
		}()
	}

	sent, err := service.sendCandidateToStudyService(
		context.Background(), job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent,
		selection...,
	)
	if err != nil {
		log.Printf("[Ingestion dispatch] final dispatch failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
			candidate.ID,
			job.ID,
			requestID,
			err,
		)
	}
	return sent, err
}
