package service

import (
	"context"
	"expvar"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/inference/domain/entity"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// The exam completeness gate.
//
// Every path that can start models on a stored exam asks examCompleteness
// first: the ingestion runner's and the retrieval worker's "already local"
// shortcuts, the check after a retrieval, and a manual or batch reprocess.
// An exam is complete when
//   - every series its PACS announces is stored with at least the announced
//     image count (one series-level query, kept for the decisions of one
//     study made in a row),
//   - no move of a series of the exam, the viewer's included, is sent or waiting,
//   - and the local store has received no image of it for examStableWindow.
// When the PACS gives no image count for a stored series, the counts cannot
// show that it is whole: the exam then also needs the same stored image
// count seen twice, examStableWindow apart, and the decision is recorded as
// not verifiable. An exam with no PACS source (an upload, a study pushed
// here) is judged on the local store alone: stored, no move, stable.
//
// EXAM_COMPLETE_GATE_ENABLED=false returns to the decision made before the
// gate: an exam with at least one stored image is taken as retrieved.

type examIncompleteReason string

const (
	// Needs a retrieval.
	examNotStored     examIncompleteReason = "not_stored"
	examImagesMissing examIncompleteReason = "images_missing"
	// Needs time: the exam is asked about again later.
	examMoveUnderWay    examIncompleteReason = "move_under_way"
	examStillArriving   examIncompleteReason = "still_arriving"
	examAwaitingRecount examIncompleteReason = "awaiting_second_count"
	examCannotVerify    examIncompleteReason = "cannot_verify"
)

// examDecision is the gate's answer for one exam at one moment.
type examDecision struct {
	Complete bool
	// Reason an exam is not complete; empty when it is.
	Reason examIncompleteReason
	// NotVerifiable: complete by the stability of the local store, not by
	// image counts the PACS gave.
	NotVerifiable bool
	// RetryIn is how long until an exam that needs time may be complete.
	RetryIn time.Duration
}

// waits reports whether time alone, not a retrieval, can complete the exam.
func (decision examDecision) waits() bool {
	switch decision.Reason {
	case examMoveUnderWay, examStillArriving, examAwaitingRecount, examCannotVerify:
		return true
	}
	return false
}

func examCompleteGateEnabled() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("EXAM_COMPLETE_GATE_ENABLED")))
	return err != nil || enabled
}

const (
	// examGateInlineWait is the longest the retrieval worker stays on one
	// candidate for its exam to become stable; a longer wait is left to the
	// next pass.
	examGateInlineWait      = 30 * time.Second
	defaultExamStableWindow = 20 * time.Second
	// examClockTolerance is how far ahead of this clock the store's last-image
	// time may be and still be believed.
	examClockTolerance     = time.Minute
	defaultExamGateMaxWait = 2 * time.Hour
)

// examStableWindow is how long the local store must have received no image
// of an exam (EXAM_COMPLETE_STABLE_SECONDS).
func examStableWindow() time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(os.Getenv("EXAM_COMPLETE_STABLE_SECONDS"))); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultExamStableWindow
}

// examGateMaxWait is how long a candidate queued for retrieval may wait for
// its exam to become complete before it is marked failed
// (EXAM_COMPLETE_MAX_WAIT_MINUTES).
func examGateMaxWait() time.Duration {
	if minutes, err := strconv.Atoi(strings.TrimSpace(os.Getenv("EXAM_COMPLETE_MAX_WAIT_MINUTES"))); err == nil && minutes > 0 {
		return time.Duration(minutes) * time.Minute
	}
	return defaultExamGateMaxWait
}

// examSource is the modality an exam of the job is compared with; empty for
// a job that has none (a run asked from the viewer).
func examSource(job entity.InferenceIngestionJob) string {
	source := strings.TrimSpace(job.DICOMModality)
	if strings.EqualFold(source, viewerIngestionJobSource) {
		return ""
	}
	return source
}

// examCounts remembers, for exams whose completeness the PACS cannot show,
// the stored image count and when it was first seen.
type examCounts struct {
	mu   sync.Mutex
	seen map[string]examCount
}

type examCount struct {
	instances int
	at        time.Time
}

var examRecounts = &examCounts{seen: map[string]examCount{}}

// unchangedFor returns how long the exam has been seen with this stored
// image count; a new count starts at zero.
func (counts *examCounts) unchangedFor(key string, instances int, now time.Time) time.Duration {
	counts.mu.Lock()
	defer counts.mu.Unlock()
	for kept, count := range counts.seen {
		if now.Sub(count.at) > 24*time.Hour {
			delete(counts.seen, kept)
		}
	}
	count, ok := counts.seen[key]
	if !ok || count.instances != instances {
		counts.seen[key] = examCount{instances: instances, at: now}
		return 0
	}
	return now.Sub(count.at)
}

func (counts *examCounts) forget(key string) {
	counts.mu.Lock()
	delete(counts.seen, key)
	counts.mu.Unlock()
}

var examGateDecisionsTotal = expvar.NewMap("exam_completeness_gate_decisions_total")

var examGateOutcomes = map[string]struct{}{
	"complete": {}, "complete_not_verifiable": {},
	string(examNotStored): {}, string(examImagesMissing): {}, string(examMoveUnderWay): {},
	string(examStillArriving): {}, string(examAwaitingRecount): {}, string(examCannotVerify): {},
}

// examGateOptions adjusts one decision.
type examGateOptions struct {
	// The mover has just compared the exam with the PACS image by image and
	// found nothing to move, while the PACS announces more images than are
	// stored: its announced counts are then treated as not usable.
	moverFoundNothingMissing bool
}

// examCompleteness is the gate. source is the modality the exam came from,
// empty when it has none. An error means the exam could not be judged; it is
// not complete then either.
func (service *InferenceCommandService) examCompleteness(
	ctx context.Context,
	tenantID, source, studyInstanceUID string,
	options examGateOptions,
) (examDecision, error) {
	if !examCompleteGateEnabled() {
		local, err := service.isStudyPresentLocally(ctx, studyInstanceUID)
		if err != nil {
			return examDecision{Reason: examCannotVerify}, err
		}
		if !local {
			return examDecision{Reason: examNotStored}, nil
		}
		return examDecision{Complete: true}, nil
	}

	facts, err := service.OrthancCommandServiceInterface.StudyStoredFacts(ctx, orthancServiceTypes.RetrieveModalityStudyBySeries{
		TenantID: tenantID, ModalityID: source, StudyInstanceUID: studyInstanceUID,
	})
	if err != nil {
		examGateDecisionsTotal.Add(string(examCannotVerify), 1)
		return examDecision{Reason: examCannotVerify}, err
	}
	decision := decideExamCompleteness(facts, tenantID+"\x00"+studyInstanceUID, time.Now(), examStableWindow(), options)
	outcome := string(decision.Reason)
	if decision.Complete {
		outcome = "complete"
		if decision.NotVerifiable {
			outcome = "complete_not_verifiable"
			log.Printf("[Exam gate] completeness not verifiable by PACS image counts; accepted on a stable local copy study_instance_uid=%s series=%d uncounted=%d stored_instances=%d",
				studyInstanceUID, facts.Series, facts.Uncounted, facts.LocalInstances)
		}
	}
	examGateDecisionsTotal.Add(boundedMetricLabelValue(outcome, examGateOutcomes), 1)
	return decision, nil
}

// decideExamCompleteness applies the gate's rule to the facts.
func decideExamCompleteness(
	facts orthancAPITypes.StudyStoredFacts,
	key string,
	now time.Time,
	window time.Duration,
	options examGateOptions,
) examDecision {
	if facts.LocalInstances == 0 {
		examRecounts.forget(key)
		return examDecision{Reason: examNotStored}
	}
	countsUnusable := false
	if facts.PACSSource && facts.Missing > 0 {
		if facts.MovesActive {
			return examDecision{Reason: examMoveUnderWay, RetryIn: window}
		}
		if !options.moverFoundNothingMissing {
			return examDecision{Reason: examImagesMissing}
		}
		countsUnusable = true
	}
	if facts.MovesActive {
		return examDecision{Reason: examMoveUnderWay, RetryIn: window}
	}
	if facts.LastUpdate.After(now.Add(examClockTolerance)) {
		// The store's clock is not ours: its last-image time says nothing.
		facts.LastUpdate = time.Time{}
	}
	if !facts.LastUpdate.IsZero() {
		if age := now.Sub(facts.LastUpdate); age < window {
			return examDecision{Reason: examStillArriving, RetryIn: window - age}
		}
	}
	notVerifiable := countsUnusable || (facts.PACSSource && facts.Uncounted > 0)
	// Without counts to compare, or without the store's own word on its last
	// image, the same stored count must be seen twice, a window apart.
	if notVerifiable || facts.LastUpdate.IsZero() {
		if unchanged := examRecounts.unchangedFor(key, facts.LocalInstances, now); unchanged < window {
			return examDecision{Reason: examAwaitingRecount, RetryIn: window - unchanged}
		}
	}
	examRecounts.forget(key)
	return examDecision{Complete: true, NotVerifiable: notVerifiable}
}

// examNotVerifiableDetails is stored with a candidate taken as retrieved on
// a stable local copy that PACS image counts could not confirm.
const examNotVerifiableDetails = `{"completeness":"not_verifiable","basis":"stable_local_copy"}`

// awaitExamComplete asks the gate again until the exam is complete, needs a
// retrieval, or the wait is over. It is for the short waits (a stable local
// copy, a second count).
func (service *InferenceCommandService) awaitExamComplete(
	ctx context.Context,
	tenantID, source, studyInstanceUID string,
	options examGateOptions,
	wait time.Duration,
) (examDecision, error) {
	deadline := time.Now().Add(wait)
	for {
		decision, err := service.examCompleteness(ctx, tenantID, source, studyInstanceUID, options)
		if err != nil || decision.Complete || !decision.waits() || time.Now().After(deadline) {
			return decision, err
		}
		pause := inferenceIngestionRetrievalPollInterval
		if decision.RetryIn > 0 && decision.RetryIn < pause {
			pause = decision.RetryIn
		}
		select {
		case <-ctx.Done():
			return decision, ctx.Err()
		case <-time.After(pause):
		}
	}
}
