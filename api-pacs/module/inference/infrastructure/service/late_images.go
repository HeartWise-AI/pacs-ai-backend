package service

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	orthancProvider "api-pacs/infrastructures/providers/api/orthanc"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// Late images (INGESTION_LATE_IMAGES_ENABLED, off by default).
//
// An angiogram goes on after its first images were retrieved: a coronary
// artery filmed later, a PCI. The runner still counts its images in the PACS,
// but a retrieved exam is never retrieved again. With this switch, a
// retrieved angiogram whose counts changed since, and then rested for the
// stability time of the job, is compared with the local store. When the PACS
// announces an angiogram series of which nothing is stored, what is missing
// is moved, once no other background move waits or runs. When there is none the
// exam is finished, and nothing is asked again until its counts change.
//
// A PCI adds a series every minute or two and rests only when it is over. An
// exam that keeps growing is therefore looked at as well, every
// lateImagesGrowingInterval from its first change. What that brings may be a
// series the PACS is still receiving; the look once the exam rested completes
// it, and brings the reports, which are left alone until then. That look is made
// whatever the looks before it found or fetched.
//
// Only images are brought. The candidate stays retrieved, no model is started
// and no result changes: the study-service sees the new series by itself.
const (
	lateImagesModality = "XA"
	// Of an exam that rested, since its last change: a pause during a case
	// takes nothing from the end of it.
	maxLateImageFollowUps = 3
	// Of such an exam, in all: its counts may change for hours beside a series
	// that never arrives.
	maxLateImageFollowUpsInAll = 12
	lateImagesLookAgain        = 10 * time.Minute
	// Of an exam that grows, in all.
	maxGrowingFollowUps       = 8
	lateImagesGrowingInterval = 5 * time.Minute

	lateImagesMaxExams      = 5                // looked at in one pass of the runner
	lateImagesPassTimeout   = 30 * time.Second // of all of them: the runner waits for the pass
	lateImagesLooksLifetime = 24 * time.Hour
	// Shorter than a move is remembered (24 h), so the follow-ups of an exam
	// are counted for as long as it may have one. An exam is seen before it is
	// first retrieved, and the time it was first seen is never written again;
	// that of its retrieval is, when someone reprocesses it.
	lateImagesMaxAge = 23 * time.Hour
)

func lateImagesEnabled() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("INGESTION_LATE_IMAGES_ENABLED")))
	// Without the completeness gate nothing compares an exam series by series.
	return err == nil && enabled && examCompleteGateEnabled()
}

// lateImageExam is one retrieved exam that changed in the PACS, whichever of
// the ingestion jobs hold a candidate of it.
type lateImageExam struct {
	job       entity.InferenceIngestionJob
	studyUID  string
	changedAt time.Time
	growing   bool // it has not rested for the stability time of any of them
}

func (exam lateImageExam) key() string { return exam.job.TenantID + "\x00" + exam.studyUID }

// lateImageExams gathers the exams of one pass of the runner, each once. A nil
// one gathers nothing.
type lateImageExams struct {
	exams []lateImageExam
}

func newLateImageExams() *lateImageExams {
	if !lateImagesEnabled() {
		return nil
	}
	return &lateImageExams{}
}

// add takes the candidates of a running job whose study the PACS listed in
// this pass, so inside the job's recent window.
func (gathered *lateImageExams) add(job entity.InferenceIngestionJob, candidates []entity.InferenceIngestionCandidate, seen map[string]struct{}, stableBefore time.Time) {
	if gathered == nil {
		return
	}
	for _, candidate := range candidates {
		if _, listed := seen[candidate.StudyInstanceUID]; !listed || !changedAfterRetrieval(job, candidate) {
			continue
		}
		exam := lateImageExam{
			job: job, studyUID: candidate.StudyInstanceUID, changedAt: candidate.LastChangedAt,
			growing: candidate.LastChangedAt.After(stableBefore),
		}
		index := slices.IndexFunc(gathered.exams, func(other lateImageExam) bool { return other.key() == exam.key() })
		if index < 0 {
			gathered.exams = append(gathered.exams, exam)
			continue
		}
		known := &gathered.exams[index]
		switch {
		case known.growing && !exam.growing:
			*known = exam // rested for this job: that is enough
		case known.growing == exam.growing && exam.changedAt.After(known.changedAt):
			known.changedAt = exam.changedAt
		}
	}
}

func changedAfterRetrieval(job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) bool {
	if candidate.Status != entity.InferenceIngestionCandidateStatusRetrieved {
		return false
	}
	// Queued once it had rested: any later change is one the retrieval may
	// have missed.
	retrieval := candidate.RetrievalQueuedAt
	if retrieval == nil {
		retrieval = candidate.RetrievedAt
	}
	if retrieval == nil || !candidate.LastChangedAt.After(*retrieval) {
		return false
	}
	if candidate.ModalitiesInStudy != nil && strings.TrimSpace(*candidate.ModalitiesInStudy) != "" {
		return slices.ContainsFunc(strings.FieldsFunc(*candidate.ModalitiesInStudy, func(r rune) bool {
			return r == '\\' || r == ',' || r == '/' || r == ' '
		}), isLateImagesModality)
	}
	return slices.ContainsFunc([]string(job.Modalities), isLateImagesModality)
}

func isLateImagesModality(modality string) bool {
	return strings.EqualFold(strings.TrimSpace(modality), lateImagesModality)
}

// lateImageLook is the last look at an exam. In memory: after a restart an
// exam is looked at once more, which moves nothing that is stored.
type lateImageLook struct {
	at        time.Time
	changedAt time.Time // the change that was looked at
	settled   bool      // nothing more to do until another change
}

type lateImageLooks struct {
	mu    sync.Mutex
	looks map[string]lateImageLook // once the exam rested
	// growing holds, for an exam that grows, when it was last looked at; at
	// first, its first change. After a restart that is its latest change.
	growing map[string]time.Time
}

func newLateImageLooks() *lateImageLooks {
	return &lateImageLooks{looks: map[string]lateImageLook{}, growing: map[string]time.Time{}}
}

var lateImagesLooked = newLateImageLooks()

// note starts the clock of the exams that began to grow, and forgets that of
// those that rested: their next change is a first one.
func (looked *lateImageLooks) note(exams []lateImageExam) {
	looked.mu.Lock()
	defer looked.mu.Unlock()
	for _, exam := range exams {
		if !exam.growing {
			delete(looked.growing, exam.key())
		} else if _, known := looked.growing[exam.key()]; !known {
			looked.growing[exam.key()] = exam.changedAt
		}
	}
}

func (looked *lateImageLooks) due(exam lateImageExam, now time.Time) bool {
	looked.mu.Lock()
	defer looked.mu.Unlock()
	if exam.growing {
		return now.Sub(looked.growing[exam.key()]) >= lateImagesGrowingInterval
	}
	look, known := looked.looks[exam.key()]
	switch {
	case !known || exam.changedAt.After(look.changedAt):
		return true
	case look.settled:
		return false
	default:
		return now.Sub(look.at) >= lateImagesLookAgain
	}
}

func (looked *lateImageLooks) record(exam lateImageExam, now time.Time, settled bool) {
	looked.mu.Lock()
	defer looked.mu.Unlock()
	for key, look := range looked.looks {
		if now.Sub(look.at) > lateImagesLooksLifetime {
			delete(looked.looks, key)
		}
	}
	for key, since := range looked.growing {
		if now.Sub(since) > lateImagesLooksLifetime {
			delete(looked.growing, key)
		}
	}
	if exam.growing {
		looked.growing[exam.key()] = now
		return
	}
	looked.looks[exam.key()] = lateImageLook{at: now, changedAt: exam.changedAt, settled: settled}
}

// fetchLateImages looks at the exams that are due, those that changed first
// before the others. While a background move waits or runs, none is: nothing
// is noted, and the next pass tries again.
func (service *InferenceCommandService) fetchLateImages(ctx context.Context, gathered *lateImageExams, now time.Time) {
	if gathered == nil {
		return
	}
	lateImagesLooked.note(gathered.exams)
	slices.SortStableFunc(gathered.exams, func(a, b lateImageExam) int { return a.changedAt.Compare(b.changedAt) })
	ctx, cancel := context.WithTimeout(ctx, lateImagesPassTimeout)
	defer cancel()
	looked := 0
	for _, exam := range gathered.exams {
		if ctx.Err() != nil || looked >= lateImagesMaxExams {
			return // the others wait for the next pass
		}
		if !lateImagesLooked.due(exam, now) {
			continue
		}
		if orthancProvider.BackgroundMovesUnfinished() {
			return
		}
		looked++
		settled, err := service.fetchLateImagesOf(ctx, exam, now)
		if errors.Is(err, orthancProvider.ErrFollowUpMustWait) {
			return
		}
		lateImagesLooked.record(exam, now, settled)
	}
}

// fetchLateImagesOf moves what the store lacks of the exam, when that holds a
// whole angiogram series, or what the fetches made while the exam grew left. It
// returns true when there is nothing more to do until the exam changes again,
// and ErrFollowUpMustWait when it could not start.
func (service *InferenceCommandService) fetchLateImagesOf(ctx context.Context, exam lateImageExam, now time.Time) (bool, error) {
	// The retrieval worker holds the same lock while it handles the exam.
	if !retrievalStudyLocks.tryLock(exam.key()) {
		return false, nil
	}
	defer retrievalStudyLocks.unlock(exam.key())

	candidates, err := service.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(repositoryTypes.ListInferenceIngestionCandidates{
		TenantID: exam.job.TenantID, StudyInstanceUID: &exam.studyUID,
	})
	if err != nil {
		log.Printf("[Late images] cannot read the candidates of an exam job_id=%s err=%v", exam.job.ID, err)
		return false, nil
	}
	if slices.ContainsFunc(candidates, func(candidate entity.InferenceIngestionCandidate) bool {
		return candidate.Status == entity.InferenceIngestionCandidateStatusRetrievalQueued
	}) {
		return false, nil // another job is retrieving it
	}
	if slices.ContainsFunc(candidates, func(candidate entity.InferenceIngestionCandidate) bool {
		return now.Sub(candidate.FirstSeenAt) >= lateImagesMaxAge
	}) {
		return true, nil
	}

	_, facts, err := service.examCompleteness(ctx, candidateExamQuery(exam.job, exam.studyUID))
	if err != nil || !facts.PACSSource || facts.MovesActive || facts.Upload == orthancAPITypes.UploadUnderWay {
		return false, nil // not known now, or on its way
	}
	if facts.LocalInstances == 0 {
		return true, nil // removed from the store since: a person may retrieve it
	}
	missing, left := missingLateSeries(facts), 0
	if !exam.growing && facts.FollowUpsWhileGrowing > 0 {
		left = seriesLeftWhileGrowing(facts)
	}
	followUps, growing := len(facts.FollowUps), facts.FollowUpsWhileGrowing
	if missing+left == 0 {
		if !exam.growing {
			log.Printf("[Late images] exam finished: every angiogram series of the PACS is stored job_id=%s follow_ups=%d while_growing=%d", exam.job.ID, followUps, growing)
		}
		return true, nil
	}
	followUp := orthancProvider.WithFollowUp(ctx, facts.LastFollowUp+1)
	if exam.growing {
		if growing >= maxGrowingFollowUps {
			log.Printf("[Late images] growing exam left until it rests after %d follow-ups job_id=%s missing_series=%d", growing, exam.job.ID, missing)
			return false, nil
		}
		followUp = orthancProvider.WithFollowUpWhileGrowing(ctx, growing+1)
	} else if sinceChange := followUpsSince(facts, exam.changedAt); sinceChange >= maxLateImageFollowUps || followUps >= maxLateImageFollowUpsInAll {
		log.Printf("[Late images] exam left as it is after %d follow-ups since its last change, %d in all job_id=%s missing_series=%d other_series=%d",
			sinceChange, followUps, exam.job.ID, missing, left)
		return true, nil
	}

	moves, err := service.OrthancCommandServiceInterface.RetrieveModalityStudyBySeries(
		followUp,
		orthancServiceTypes.RetrieveModalityStudyBySeries{
			TenantID: exam.job.TenantID, ModalityID: exam.job.DICOMModality, StudyInstanceUID: exam.studyUID,
		})
	if err != nil {
		if errors.Is(err, orthancProvider.ErrFollowUpMustWait) {
			return false, err
		}
		if err.Error() == apiError.DuplicateRecord {
			return missing == 0, nil // stored meanwhile, or nothing more to have of the others
		}
		log.Printf("[Late images] cannot fetch late series job_id=%s err=%v", exam.job.ID, err)
		return false, nil
	}
	log.Printf("[Late images] fetching late series job_id=%s growing=%t follow_up=%d missing_series=%d other_series=%d moves=%d",
		exam.job.ID, exam.growing, orthancProvider.FollowUpNumber(followUp), missing, left, len(moves))
	return false, nil // looked at again once the moves are over
}

// missingLateSeries counts the angiogram series the PACS announces of which
// nothing is stored. A series of which some images are missing, a report or a
// changed image count alone is no reason to fetch.
func missingLateSeries(facts orthancAPITypes.StudyStoredFacts) int {
	missing := 0
	for _, series := range facts.SeriesFacts {
		if isLateImagesModality(series.Modality) && series.Stored == 0 && (series.Announced > 0 || !series.Counted) {
			missing++
		}
	}
	return missing
}

// seriesLeftWhileGrowing counts what a fetch made while the exam grew does not
// bring: the rest of a series stored in part, and the series that are no
// angiogram. They are a reason to fetch only for an exam that had such a fetch.
func seriesLeftWhileGrowing(facts orthancAPITypes.StudyStoredFacts) int {
	left := 0
	for _, series := range facts.SeriesFacts {
		if series.Stored == 0 && isLateImagesModality(series.Modality) {
			continue // missingLateSeries
		}
		if series.Counted && series.Announced > 0 && !series.Complete || !series.Counted && series.Stored == 0 {
			left++
		}
	}
	return left
}

func followUpsSince(facts orthancAPITypes.StudyStoredFacts, change time.Time) int {
	since := 0
	for _, at := range facts.FollowUps {
		if at.After(change) {
			since++
		}
	}
	return since
}
