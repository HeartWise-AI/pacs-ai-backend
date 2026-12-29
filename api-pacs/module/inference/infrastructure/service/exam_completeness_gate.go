package service

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/domain/entity"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// The exam completeness gate.
//
// Every path of api-pacs that starts a model on a stored exam asks
// examCompleteness first: the ingestion runner, the retrieval worker (before
// and after a retrieval), a manual or batch reprocess, a run asked from the
// viewer, a direct prediction, and the re-dispatch of an execution that was
// never sent. The rule:
//
//  1. Nothing is under way: no move of a series of the exam (the viewer's
//     included) is sent or waiting, and no upload of it is receiving images
//     or being deleted.
//  2. Every series a PACS of the tenant announces with at least one image is
//     stored with at least the announced image count. A series announced
//     with no image is not required.
//  3. The stored copy is at rest: the store says so itself, or the same copy
//     was read twice, examStableWindow apart on this clock. The store's
//     clock is never compared with this one.
//  4. What the counts cannot show is accepted only on a copy read twice
//     unchanged, and recorded as not verifiable: a stored series without an
//     announced count, and counts that stay short after the mover compared
//     the exam image by image and found nothing to move, or after
//     examShortCountRounds retrievals that ended well and changed nothing.
//     An exam no PACS lists is recorded the same way.
//  5. A finished upload of the tenant that no PACS lists is complete as it
//     is; for a run someone asks on their upload, no PACS is asked.
//  6. A run on series someone picked needs those series only: each stored
//     with at least its announced count and none being moved.
//  7. An exam every PACS announces with no image at all is empty: its
//     candidate is closed (failed, state "empty_exam"), nothing is retried.
//
// An exam that is not complete starts no model: it is retrieved, or looked
// at again on a later pass; nothing waits in place. A PACS that cannot
// answer leaves the exam not judged (it waits), never complete.
//
// EXAM_COMPLETE_GATE_ENABLED=false returns to the decision made before the
// gate: an exam with at least one stored image is taken as retrieved.

type examIncompleteReason string

const (
	// Final: every PACS that lists the exam announces no image at all.
	examEmpty examIncompleteReason = entity.InferenceIngestionCandidateRetrievalStateEmptyExam
	// Needs a retrieval.
	examNotStored     examIncompleteReason = "not_stored"
	examImagesMissing examIncompleteReason = "images_missing"
	// Needs time: the exam is asked about again later.
	examMoveUnderWay    examIncompleteReason = "move_under_way"
	examUploadUnderWay  examIncompleteReason = "upload_under_way"
	examStillArriving   examIncompleteReason = "still_arriving"
	examAwaitingRecount examIncompleteReason = "awaiting_second_count"
	examCannotVerify    examIncompleteReason = "cannot_verify"
)

// Why a complete exam is recorded as not verifiable by PACS image counts.
const (
	examBasisNoPACSSource     = "no_pacs_source"
	examBasisSeriesNotCounted = "series_without_count"
	examBasisCountsShort      = "counts_short_stable"
)

// examDecision is the gate's answer for one exam at one moment.
type examDecision struct {
	Complete bool
	// Reason an exam is not complete; empty when it is.
	Reason examIncompleteReason
	// NotVerifiable: complete on a copy at rest, not on image counts a PACS
	// gave. Basis says why.
	NotVerifiable bool
	Basis         string
	// RetryIn is how long until an exam that needs time may be complete.
	RetryIn time.Duration
}

// waits reports whether time alone, not a retrieval, can complete the exam.
func (decision examDecision) waits() bool {
	switch decision.Reason {
	case examMoveUnderWay, examUploadUnderWay, examStillArriving, examAwaitingRecount, examCannotVerify:
		return true
	}
	return false
}

func examCompleteGateEnabled() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("EXAM_COMPLETE_GATE_ENABLED")))
	return err != nil || enabled
}

const (
	defaultExamStableWindow = 20 * time.Second
	defaultExamGateMaxWait  = 2 * time.Hour
	// examShortCountRounds is how many retrievals in a row must end well and
	// leave the same stored and announced counts before counts that stay
	// short are accepted as not verifiable.
	examShortCountRounds = 3
	// examMemoryLifetime is how long an exam nobody asked about is remembered.
	examMemoryLifetime = 24 * time.Hour
)

// examStableWindow is how long the stored copy of an exam must be seen
// unchanged (EXAM_COMPLETE_STABLE_SECONDS).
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

// examQuery names an exam and what it is compared with.
type examQuery struct {
	tenantID, studyInstanceUID string
	// sources are the modalities the exam may have come from.
	sources []string
	// uploadStandsAlone: someone asks to run on the exam as it is stored; a
	// finished upload of theirs is then not compared with any PACS.
	uploadStandsAlone bool
	// series, when someone picked the series to run on: only those must be
	// complete.
	series []string
}

func (query examQuery) key() string {
	key := query.tenantID + "\x00" + query.studyInstanceUID
	if len(query.series) > 0 {
		picked := slices.Clone(query.series)
		slices.Sort(picked)
		key += "\x00" + strings.Join(picked, "\x00")
	}
	return key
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

// candidateExamQuery is the question for a candidate of an ingestion job:
// the exam is compared with the modality the job found it on.
func candidateExamQuery(job entity.InferenceIngestionJob, studyInstanceUID string) examQuery {
	query := examQuery{tenantID: job.TenantID, studyInstanceUID: studyInstanceUID}
	if source := examSource(job); source != "" {
		query.sources = []string{source}
	}
	return query
}

// requestedExamQuery is the question when someone asks for a run on a stored
// exam and no single ingestion job stands for it: the exam is compared with
// every modality the tenant's ingestion jobs read. Jobs that cannot be read
// are an error: the exam is not judged without its sources.
func (service *InferenceCommandService) requestedExamQuery(tenantID, studyInstanceUID string) (examQuery, error) {
	query := examQuery{tenantID: tenantID, studyInstanceUID: studyInstanceUID, uploadStandsAlone: true}
	if !examCompleteGateEnabled() {
		return query, nil
	}
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if err != nil && err.Error() != apiError.MissingRecord {
		return query, err
	}
	seen := map[string]bool{}
	for _, job := range jobs {
		source := examSource(job)
		if job.TenantID != tenantID || source == "" || seen[source] {
			continue
		}
		seen[source] = true
		query.sources = append(query.sources, source)
	}
	return query, nil
}

// examMemory remembers, per exam, the stored copy as it was last read and
// the retrievals that left its counts short. It lives in this process: after
// a restart an exam is simply read once more.
type examMemory struct {
	mu    sync.Mutex
	exams map[string]examSighting
}

type examSighting struct {
	fingerprint string
	since       time.Time // first read of this fingerprint
	seen        time.Time // last read
	// short counts: the counts last left short by a retrieval that ended
	// well, how many in a row, and whether they are accepted.
	shortCounts   string
	shortRounds   int
	shortAccepted bool
}

var examSightings = &examMemory{exams: map[string]examSighting{}}

// unchangedFor returns how long the exam has been read with this
// fingerprint; a new fingerprint starts at zero. Every reading counts,
// whoever asks: the candidates of one exam do not start each other over.
func (memory *examMemory) unchangedFor(key, fingerprint string, now time.Time) time.Duration {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	for kept, sighting := range memory.exams {
		if now.Sub(sighting.seen) > examMemoryLifetime {
			delete(memory.exams, kept)
		}
	}
	sighting := memory.exams[key]
	if sighting.since.IsZero() || sighting.fingerprint != fingerprint {
		sighting.fingerprint, sighting.since = fingerprint, now
	}
	sighting.seen = now
	memory.exams[key] = sighting
	return now.Sub(sighting.since)
}

// shortRound records a retrieval that ended well and left these counts
// short, and returns how many did so in a row. accept is for the mover
// having compared the exam image by image and found nothing to move.
func (memory *examMemory) shortRound(key, counts string, accept bool, now time.Time) int {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	sighting := memory.exams[key]
	if sighting.shortCounts != counts {
		sighting.shortCounts, sighting.shortRounds, sighting.shortAccepted = counts, 0, false
	}
	sighting.shortRounds++
	if accept || sighting.shortRounds >= examShortCountRounds {
		sighting.shortAccepted = true
	}
	sighting.seen = now
	memory.exams[key] = sighting
	return sighting.shortRounds
}

// shortAccepted reports whether these short counts were accepted.
func (memory *examMemory) shortAccepted(key, counts string) bool {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	sighting := memory.exams[key]
	return sighting.shortAccepted && sighting.shortCounts == counts
}

func (memory *examMemory) forgetAll() {
	memory.mu.Lock()
	memory.exams = map[string]examSighting{}
	memory.mu.Unlock()
}

// examCounts is what must stay identical, in the store and on the PACS, for
// short counts to be accepted. The store's last-update mark is left out: a
// retrieval of images already stored may move it.
func examCounts(facts orthancAPITypes.StudyStoredFacts) string {
	return fmt.Sprintf("%d/%d/%d/%d/%d", facts.LocalSeries, facts.LocalInstances, facts.Series, facts.Missing, facts.Announced)
}

var examGateDecisionsTotal = expvar.NewMap("exam_completeness_gate_decisions_total")

var examGateOutcomes = map[string]struct{}{
	"complete": {}, "complete_not_verifiable": {},
	string(examEmpty): {}, string(examNotStored): {}, string(examImagesMissing): {}, string(examMoveUnderWay): {}, string(examUploadUnderWay): {},
	string(examStillArriving): {}, string(examAwaitingRecount): {}, string(examCannotVerify): {},
}

// examCompleteness is the gate. An error means the local store or the
// database could not be read: the exam is not judged, and not complete.
func (service *InferenceCommandService) examCompleteness(ctx context.Context, query examQuery) (examDecision, orthancAPITypes.StudyStoredFacts, error) {
	if !examCompleteGateEnabled() {
		local, err := service.isStudyPresentLocally(ctx, query.studyInstanceUID)
		if err != nil {
			return examDecision{Reason: examCannotVerify}, orthancAPITypes.StudyStoredFacts{}, err
		}
		if !local {
			return examDecision{Reason: examNotStored}, orthancAPITypes.StudyStoredFacts{}, nil
		}
		return examDecision{Complete: true}, orthancAPITypes.StudyStoredFacts{}, nil
	}

	facts, err := service.OrthancCommandServiceInterface.StudyStoredFacts(ctx, orthancServiceTypes.StudyStoredFactsQuery{
		TenantID: query.tenantID, StudyInstanceUID: query.studyInstanceUID,
		ModalityIDs: query.sources, UploadStandsAlone: query.uploadStandsAlone, SeriesInstanceUIDs: query.series,
	})
	if err != nil {
		examGateDecisionsTotal.Add(string(examCannotVerify), 1)
		return examDecision{Reason: examCannotVerify}, facts, err
	}
	decision := decideExamCompleteness(facts, query.key(), time.Now(), examStableWindow())
	outcome := string(decision.Reason)
	if decision.Complete {
		outcome = "complete"
		if decision.NotVerifiable {
			outcome = "complete_not_verifiable"
			log.Printf("[Exam gate] completeness not verifiable by PACS image counts; accepted on a copy at rest study=%s basis=%s series=%d short=%d uncounted=%d stored_instances=%d announced_instances=%d",
				logredact.UID(query.studyInstanceUID), decision.Basis, facts.Series, facts.Missing, facts.Uncounted, facts.LocalInstances, facts.Announced)
		}
	}
	examGateDecisionsTotal.Add(boundedMetricLabelValue(outcome, examGateOutcomes), 1)
	return decision, facts, nil
}

// decideExamCompleteness applies the gate's rule to the facts.
func decideExamCompleteness(facts orthancAPITypes.StudyStoredFacts, key string, now time.Time, window time.Duration) examDecision {
	if facts.LocalInstances == 0 {
		if facts.PACSSource && !facts.Picked && facts.Series == 0 {
			// Listed, and every series of it announced with no image.
			return examDecision{Reason: examEmpty}
		}
		return examDecision{Reason: examNotStored}
	}
	// Every reading is remembered, so a later one can tell a copy at rest.
	unchanged := examSightings.unchangedFor(key, facts.Fingerprint, now)
	if facts.Upload == orthancAPITypes.UploadUnderWay {
		return examDecision{Reason: examUploadUnderWay, RetryIn: window}
	}
	if facts.MovesActive {
		return examDecision{Reason: examMoveUnderWay, RetryIn: window}
	}
	if facts.SourceUnanswered {
		return examDecision{Reason: examCannotVerify, RetryIn: window}
	}
	if !facts.PACSSource && facts.Upload == orthancAPITypes.UploadFinished {
		// The upload's own record says every image of it is stored.
		return examDecision{Complete: true}
	}

	basis := ""
	switch {
	case !facts.PACSSource:
		basis = examBasisNoPACSSource
	case facts.Missing > 0:
		if !examSightings.shortAccepted(key, examCounts(facts)) {
			return examDecision{Reason: examImagesMissing}
		}
		basis = examBasisCountsShort
	case facts.Uncounted > 0:
		basis = examBasisSeriesNotCounted
	}

	if facts.Picked && basis == "" {
		// Picked series, each stored with at least its announced count and
		// none being moved: nothing more of them can arrive.
		return examDecision{Complete: true}
	}
	if basis == examBasisCountsShort || basis == examBasisSeriesNotCounted {
		// Counts cannot show the exam whole: the same copy read twice.
		if unchanged < window {
			return examDecision{Reason: examAwaitingRecount, RetryIn: window - unchanged}
		}
	} else if !facts.Stable && unchanged < window {
		return examDecision{Reason: examStillArriving, RetryIn: window - unchanged}
	}
	return examDecision{Complete: true, NotVerifiable: basis != "", Basis: basis}
}

// noteShortRetrieval records that a retrieval ended well and the exam's
// counts are still short. found nothing: the mover compared the exam with
// the PACS image by image and had nothing to move.
func noteShortRetrieval(query examQuery, facts orthancAPITypes.StudyStoredFacts, foundNothing bool) int {
	return examSightings.shortRound(query.key(), examCounts(facts), foundNothing, time.Now())
}

// examRetrievalDetails is stored with a candidate taken as retrieved: the
// record that its completeness was not verifiable, when it was not, with the
// Orthanc jobs of its retrieval, when there was one.
func examRetrievalDetails(decision examDecision, jobs []orthancAPITypes.GetJobResponse) *string {
	if !decision.NotVerifiable {
		return marshalOrthancJobs(jobs)
	}
	details := struct {
		Completeness string                           `json:"completeness"`
		Basis        string                           `json:"basis"`
		Jobs         []orthancAPITypes.GetJobResponse `json:"jobs,omitempty"`
	}{Completeness: "not_verifiable", Basis: decision.Basis, Jobs: jobs}
	encoded, err := json.Marshal(details)
	if err != nil {
		encoded = []byte(`{"completeness":"not_verifiable"}`)
	}
	text := string(encoded)
	return &text
}

// examRefusal is the error code for a run someone asked for on an exam that
// is not complete: not stored at all, or not whole yet.
func examRefusal(decision examDecision) string {
	if decision.Reason == examNotStored || decision.Reason == examEmpty {
		return apiError.StudyNotAvailableLocally
	}
	return apiError.StudyStillBeingRetrieved
}

// requireCompleteExam is the gate for a run someone asks for on a stored
// exam (the viewer, a direct prediction). Gate off, it is the check made
// before the gate: at least one stored image.
func (service *InferenceCommandService) requireCompleteExam(ctx context.Context, tenantID, studyInstanceUID string, pickedSeries []string) error {
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return err
	}
	query.series = pickedSeries
	decision, _, err := service.examCompleteness(ctx, query)
	if err != nil {
		return err
	}
	if !decision.Complete {
		if examCompleteGateEnabled() {
			log.Printf("[Exam gate] run refused: exam not complete study=%s reason=%s", logredact.UID(studyInstanceUID), decision.Reason)
		}
		return errors.New(examRefusal(decision))
	}
	return nil
}
