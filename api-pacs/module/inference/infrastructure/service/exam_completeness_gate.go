package service

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	orthancProvider "api-pacs/infrastructures/providers/api/orthanc"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/domain/entity"
	orthancEntity "api-pacs/module/orthanc/domain/entity"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// The exam completeness gate.
//
// Every path of api-pacs that starts a model on a stored exam asks
// examCompleteness first: the ingestion runner, the retrieval worker (before
// and after a retrieval), a manual or batch reprocess, a run asked from the
// viewer, a direct prediction, and the re-dispatch of an execution that was
// never sent. One exception: a run asked from the viewer on an angiogram that
// is still growing (growing_exam.go). The rule:
//
//  1. Nothing is under way: no move of a series of the exam (the viewer's
//     included) is sent or waiting, and no upload of it is receiving images
//     or being deleted.
//  2. Every series a PACS of the tenant announces with at least one image is
//     stored with at least the announced image count. A series announced
//     with no image is not required.
//  3. A series stored with fewer images than announced is complete when
//     every PACS that announces it, asked image by image, lists no image
//     that is not stored (the announced count can be wrong). The mover
//     applies the same rule to its moves (orthanc.shortSeriesState). Only
//     a real list is an answer: an empty one, an error, a timeout leave the
//     series not complete, and are never read as "no more images". Such an
//     exam starts no model by itself: at the longest wait its candidate is
//     closed with the counts, for a run on picked series.
//  4. Rules 1 to 3 prove the exam complete at once: the store's "stable"
//     mark is not waited for. Where they cannot prove it, the exam is
//     accepted only on a stored copy at rest (the store itself says no
//     series of it received an image lately, Orthanc's IsStable; nothing is
//     remembered in this process), and recorded as not verifiable: a stored
//     series without an announced count; an exam no PACS lists.
//  5. A finished upload of the tenant that no PACS lists is complete as it
//     is; for a run someone asks on their upload, no PACS is asked.
//  6. A run on series someone picked needs those series only: each stored
//     with at least its announced count and none being moved. A picked
//     series that is not stored refuses the run, on an upload and on an
//     exam no PACS lists too.
//  7. An exam every PACS announces with no image at all is empty: its
//     candidate is closed (failed, state "empty_exam"), nothing is retried.
//     It is followed again if the PACS later announces images for it.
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
	examMoveUnderWay   examIncompleteReason = "move_under_way"
	examUploadUnderWay examIncompleteReason = "upload_under_way"
	examStillArriving  examIncompleteReason = "still_arriving"
	examCannotVerify   examIncompleteReason = "cannot_verify"
)

// Why a complete exam is recorded as not verifiable by PACS image counts.
const (
	examBasisNoPACSSource     = "no_pacs_source"
	examBasisSeriesNotCounted = "series_without_count"
	examBasisCountsShort      = "counts_short_images_match"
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
}

// waits reports whether time alone, not a retrieval, can complete the exam.
func (decision examDecision) waits() bool {
	switch decision.Reason {
	case examMoveUnderWay, examUploadUnderWay, examStillArriving, examCannotVerify:
		return true
	}
	return false
}

// examCompleteGateEnabled is the one switch of the gate, read where the
// mover reads it.
func examCompleteGateEnabled() bool {
	return orthancProvider.ExamCompleteGateEnabled()
}

const defaultExamGateMaxWait = 2 * time.Hour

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
// every modality the tenant's ingestion jobs that are not stopped read. Jobs
// that cannot be read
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
		// A stopped job reads no PACS: the modality it names may be gone.
		if job.Status != entity.InferenceIngestionJobStatusRunning && job.Status != entity.InferenceIngestionJobStatusPausedForDeploy {
			continue
		}
		source := examSource(job)
		if job.TenantID != tenantID || source == "" || seen[source] {
			continue
		}
		seen[source] = true
		query.sources = append(query.sources, source)
	}
	return query, nil
}

var examGateDecisionsTotal = expvar.NewMap("exam_completeness_gate_decisions_total")

var examGateOutcomes = map[string]struct{}{
	"complete": {}, "complete_not_verifiable": {},
	string(examEmpty): {}, string(examNotStored): {}, string(examImagesMissing): {}, string(examMoveUnderWay): {}, string(examUploadUnderWay): {},
	string(examStillArriving): {}, string(examCannotVerify): {},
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
	decision := decideExamCompleteness(facts)
	outcome := string(decision.Reason)
	if decision.Complete {
		outcome = "complete"
		if decision.NotVerifiable {
			outcome = "complete_not_verifiable"
			log.Printf("[Exam gate] completeness not verifiable by PACS image counts study=%s basis=%s series=%d short=%d uncounted=%d stored_instances=%d announced_instances=%d",
				logredact.UID(query.studyInstanceUID), decision.Basis, facts.Series, facts.Missing, facts.Uncounted, facts.LocalInstances, facts.Announced)
		}
	}
	examGateDecisionsTotal.Add(boundedMetricLabelValue(outcome, examGateOutcomes), 1)
	return decision, facts, nil
}

// decideExamCompleteness applies the gate's rule to the facts.
func decideExamCompleteness(facts orthancAPITypes.StudyStoredFacts) examDecision {
	if facts.LocalInstances == 0 {
		if facts.PACSSource && !facts.Picked && facts.Series == 0 {
			// Listed, and every series of it announced with no image.
			return examDecision{Reason: examEmpty}
		}
		return examDecision{Reason: examNotStored}
	}
	if facts.Upload == orthancAPITypes.UploadUnderWay || facts.Upload == orthancAPITypes.UploadSettling {
		return examDecision{Reason: examUploadUnderWay}
	}
	if facts.MovesActive {
		return examDecision{Reason: examMoveUnderWay}
	}
	if facts.SourceUnanswered {
		return examDecision{Reason: examCannotVerify}
	}
	if facts.Picked && facts.Missing > 0 && !facts.ShortVerified {
		// A picked series that is not stored, or not whole: whatever the
		// exam is (an upload, an exam no PACS lists), the run is not made on
		// the others alone.
		return examDecision{Reason: examImagesMissing}
	}
	if !facts.PACSSource && facts.Upload == orthancAPITypes.UploadFinished {
		// The upload's own record says every image of it is stored.
		return examDecision{Complete: true}
	}

	// basis: why the counts a PACS gave do not prove the exam complete.
	// atRest: the proof that is left is a stored copy that stopped changing.
	basis, atRest := "", false
	switch {
	case !facts.PACSSource:
		basis, atRest = examBasisNoPACSSource, true
	case facts.Missing > 0:
		if !facts.ShortVerified {
			return examDecision{Reason: examImagesMissing}
		}
		// The PACS lists every image: as good a proof as its counts.
		basis = examBasisCountsShort
	}
	if facts.PACSSource && facts.Uncounted > 0 {
		atRest = true
		if basis == "" {
			basis = examBasisSeriesNotCounted
		}
	}

	// Every announced series holds its announced count, or every image its
	// PACS lists, and nothing is being moved or uploaded: the exam is
	// complete now. The store's "stable" mark, which comes a while after the
	// last image, is waited for only where nothing else can tell.
	if atRest && !facts.Stable {
		return examDecision{Reason: examStillArriving}
	}
	return examDecision{Complete: true, NotVerifiable: basis != "", Basis: basis}
}

// candidateExamIsEmpty reports whether the exam of an automatic candidate
// holds no image on its PACS: every series announced with no image, or no
// series at all for an exam the PACS announced with none.
func candidateExamIsEmpty(decision examDecision, facts orthancAPITypes.StudyStoredFacts, query examQuery, candidate entity.InferenceIngestionCandidate) bool {
	if !examCompleteGateEnabled() {
		return false // before the gate, no candidate was closed as empty
	}
	if decision.Reason == examEmpty {
		return true
	}
	announcedNothing := candidate.InstanceCount != nil && *candidate.InstanceCount == 0 ||
		candidate.SeriesCount != nil && *candidate.SeriesCount == 0
	return decision.Reason == examNotStored && len(query.sources) > 0 &&
		!facts.PACSSource && !facts.SourceUnanswered && announcedNothing
}

// uploadSettlePoll is how often a run asked on a settling upload looks again.
var uploadSettlePoll = 500 * time.Millisecond

// candidateRetrievalStateWaiting starts the retrieval state of a queued
// candidate whose exam is not complete yet; the reason follows.
const candidateRetrievalStateWaiting = "waiting_"

// emptyExamGotImages reports whether a candidate closed as an empty exam
// (rule 7) is announced with images now: an exam that was only scheduled
// when it was first seen. It is followed again, like a new one.
//
// A PACS that gives no image count for its exams says it with a series
// count that is not zero.
func emptyExamGotImages(prior entity.InferenceIngestionCandidate, seriesCount, instanceCount *int) bool {
	hasImages := instanceCount != nil && *instanceCount > 0 ||
		instanceCount == nil && seriesCount != nil && *seriesCount > 0
	return examCompleteGateEnabled() &&
		prior.Status == entity.InferenceIngestionCandidateStatusFailed &&
		trimmedPointerValue(prior.LastRetrievalState) == entity.InferenceIngestionCandidateRetrievalStateEmptyExam &&
		hasImages
}

// examIncompleteDescription is the reason recorded on a candidate closed
// because its exam did not become complete: counts only.
func examIncompleteDescription(reason string, facts orthancAPITypes.StudyStoredFacts) string {
	if reason == string(examImagesMissing) && facts.IncompleteAnnounced > 0 {
		return fmt.Sprintf("Series incomplete on the PACS: announced %d images, stored %d. Run the models on picked series if these are enough.",
			facts.IncompleteAnnounced, facts.IncompleteStored)
	}
	return "Series incomplete after retrieve: the exam did not become complete in time (" + reason + ")"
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
// is not complete. One code per cause, so that what the user is told is
// true: a retrieval from the PACS is said only when one is moving.
func examRefusal(decision examDecision) string {
	switch decision.Reason {
	case examNotStored, examEmpty:
		return apiError.StudyNotAvailableLocally
	case examMoveUnderWay:
		return apiError.StudyStillBeingRetrieved
	case examUploadUnderWay:
		return apiError.StudyStillBeingUploaded
	case examCannotVerify:
		return apiError.StudyCannotBeVerified
	}
	// Images missing (of the exam or of the picked series) that nothing is
	// moving, or images that arrived a moment ago.
	return apiError.StudyNotCompleteLocally
}

// settledExamCompleteness is examCompleteness for a run someone asks for.
// An upload whose last request just ended: the run asked right after an
// upload waits the short time it takes to know that no request follows,
// instead of being refused (or queued). A request that does follow makes
// the upload under way.
func (service *InferenceCommandService) settledExamCompleteness(ctx context.Context, query examQuery) (examDecision, orthancAPITypes.StudyStoredFacts, error) {
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		return decision, facts, err
	}
	for waited := time.Duration(0); examCompleteGateEnabled() && !decision.Complete &&
		facts.Upload == orthancAPITypes.UploadSettling && waited < orthancEntity.UploadSettleAfter+time.Second; waited += uploadSettlePoll {
		select {
		case <-ctx.Done():
			return decision, facts, ctx.Err()
		case <-time.After(uploadSettlePoll):
		}
		if decision, facts, err = service.examCompleteness(ctx, query); err != nil {
			return decision, facts, err
		}
	}
	return decision, facts, nil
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
	decision, _, err := service.settledExamCompleteness(ctx, query)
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
