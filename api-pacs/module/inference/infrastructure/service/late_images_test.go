package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancProvider "api-pacs/infrastructures/providers/api/orthanc"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/inference/domain/entity"
	orthancApplication "api-pacs/module/orthanc/application"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// lateState has no method that changes the status of a candidate, opens a
// processing run or queues a retrieval other than those of the embedded one;
// UpdateCandidateStatus and the like would panic.
type lateState struct {
	*realtimeWorklistE2EState
	order []string
}

func (state *lateState) SelectInferenceIngestionJobs(*string) ([]entity.InferenceIngestionJob, error) {
	jobs := make([]entity.InferenceIngestionJob, 0, len(state.order))
	for _, id := range state.order {
		jobs = append(jobs, state.jobs[id])
	}
	return jobs, nil
}

func (state *lateState) ListCandidatesByJob(jobID string) ([]entity.InferenceIngestionCandidate, error) {
	var listed []entity.InferenceIngestionCandidate
	for _, candidate := range state.candidates {
		if candidate.IngestionJobID == jobID {
			listed = append(listed, candidate)
		}
	}
	return listed, nil
}

func (state *lateState) ListCandidatesReadyForRetrieval(string, time.Time) ([]entity.InferenceIngestionCandidate, error) {
	return nil, nil
}

func (state *lateState) UpdateInferenceIngestionJobLastExecutedAt(string) error { return nil }

// lateQuery is the study list of the PACS.
type lateQuery struct {
	orthancApplication.OrthancQueryServiceInterface
	studies []orthancAPITypes.QueryModalityStudyAnswersResponse
}

func (query *lateQuery) FindModalityStudies(context.Context, orthancServiceTypes.FindModalityStudies) ([]orthancAPITypes.QueryModalityStudyAnswersResponse, string, error) {
	return query.studies, "", nil
}

type lateOrthanc struct {
	gateOrthanc
	followUps []int
	asked     []orthancServiceTypes.RetrieveModalityStudyBySeries
	mustWait  bool
	deadlines []time.Time
}

func (orthanc *lateOrthanc) StudyStoredFacts(ctx context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	deadline, _ := ctx.Deadline()
	orthanc.deadlines = append(orthanc.deadlines, deadline)
	return orthanc.gateOrthanc.StudyStoredFacts(ctx, data)
}

func (orthanc *lateOrthanc) RetrieveModalityStudyBySeries(ctx context.Context, data orthancServiceTypes.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error) {
	if orthanc.mustWait {
		return nil, orthancProvider.ErrFollowUpMustWait
	}
	orthanc.followUps = append(orthanc.followUps, orthancProvider.FollowUpNumber(ctx))
	orthanc.asked = append(orthanc.asked, data)
	return orthanc.gateOrthanc.RetrieveModalityStudyBySeries(ctx, data)
}

type lateFixture struct {
	t       *testing.T
	service *InferenceCommandService
	state   *lateState
	orthanc *lateOrthanc
	query   *lateQuery
}

// angiogram is an exam of the given series, of which the first stored ones
// are in the local store.
func angiogram(series, stored int, change ...func(*orthancAPITypes.StudyStoredFacts)) orthancAPITypes.StudyStoredFacts {
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Stable: true, Series: series, AnnouncedSeries: series, Announced: series,
		LocalSeries: stored, LocalInstances: stored, Missing: series - stored,
	}
	for index := range series {
		fact := orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("%s.%d", gateStudy, index), Modality: "XA", Announced: 1, Counted: true,
		}
		if index < stored {
			fact.Stored, fact.Complete = 1, true
		}
		facts.SeriesFacts = append(facts.SeriesFacts, fact)
	}
	for _, apply := range change {
		apply(&facts)
	}
	return facts
}

// newLateFixture is one angiogram retrieved an hour ago, held by seven
// running jobs, whose counts changed twenty minutes ago.
func newLateFixture(t *testing.T, facts ...orthancAPITypes.StudyStoredFacts) *lateFixture {
	t.Helper()
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("INGESTION_LATE_IMAGES_ENABLED", "true")
	lateImagesLooked = newLateImageLooks()
	now := time.Now()
	queued, xa := now.Add(-time.Hour), "XA\\SR"
	state := &lateState{realtimeWorklistE2EState: &realtimeWorklistE2EState{
		candidates: map[string]entity.InferenceIngestionCandidate{}, jobs: map[string]entity.InferenceIngestionJob{},
	}}
	for index := range 7 {
		job := entity.InferenceIngestionJob{
			ID: fmt.Sprintf("job-%d", index), TenantID: "tenant-a", DICOMModality: "PACS", Modalities: []string{"XA"},
			Status: entity.InferenceIngestionJobStatusRunning, StabilityMinutes: 5, RecentWindowMinutes: 240, MissingPollsThreshold: 3,
		}
		state.jobs[job.ID] = job
		state.order = append(state.order, job.ID)
		id := fmt.Sprintf("candidate-%d", index)
		state.candidates[id] = entity.InferenceIngestionCandidate{
			ID: id, TenantID: "tenant-a", IngestionJobID: job.ID, StudyInstanceUID: gateStudy, ModalitiesInStudy: &xa,
			Status: entity.InferenceIngestionCandidateStatusRetrieved, RetrievalQueuedAt: &queued, RetrievedAt: &queued,
			FirstSeenAt: now.Add(-2 * time.Hour), LastChangedAt: now.Add(-20 * time.Minute),
		}
	}
	orthanc := &lateOrthanc{gateOrthanc: gateOrthanc{facts: facts}}
	fixture := &lateFixture{t: t, state: state, orthanc: orthanc, query: &lateQuery{}}
	fixture.service = &InferenceCommandService{
		InferenceQueryRepositoryInterface: state, InferenceCommandRepositoryInterface: state,
		OrthancCommandServiceInterface: orthanc, OrthancQueryServiceInterface: fixture.query,
	}
	return fixture
}

func (fixture *lateFixture) each(change func(*entity.InferenceIngestionCandidate)) {
	for id, candidate := range fixture.state.candidates {
		change(&candidate)
		fixture.state.candidates[id] = candidate
	}
}

// pass is what the runner does after its poll listed the exam.
func (fixture *lateFixture) pass(at time.Time) {
	gathered := newLateImageExams()
	for _, id := range fixture.state.order {
		job := fixture.state.jobs[id]
		candidates, _ := fixture.state.ListCandidatesByJob(id)
		gathered.add(job, candidates, map[string]struct{}{gateStudy: {}}, at.Add(-5*time.Minute))
	}
	fixture.service.fetchLateImages(context.Background(), gathered, at)
}

func TestSeriesThatCameAfterTheRetrievalAreFetchedOnce(t *testing.T) {
	fixture := newLateFixture(t, angiogram(14, 8), angiogram(14, 14))
	before := map[string]entity.InferenceIngestionCandidate{}
	for id, candidate := range fixture.state.candidates {
		before[id] = candidate
	}
	now := time.Now()
	fixture.pass(now)
	require.Equal(t, []int{1}, fixture.orthanc.followUps, "one retrieval for seven candidates")
	require.Nil(t, fixture.orthanc.asked[0].UserID, "a background retrieval")
	require.Equal(t, before, fixture.state.candidates, "no candidate changes")

	fixture.pass(now.Add(time.Minute))
	require.Len(t, fixture.orthanc.queries, 1, "the PACS is not asked again at each pass")
	fixture.pass(now.Add(11 * time.Minute))
	fixture.pass(now.Add(30 * time.Minute))
	require.Len(t, fixture.orthanc.queries, 2, "every series is stored: finished")
	require.Len(t, fixture.orthanc.followUps, 1)

	// The exam grows again: it is looked at again.
	fixture.each(func(candidate *entity.InferenceIngestionCandidate) {
		candidate.LastChangedAt = now.Add(31 * time.Minute)
	})
	fixture.pass(now.Add(33 * time.Minute))
	require.Len(t, fixture.orthanc.queries, 2, "not before it rested")
	fixture.pass(now.Add(37 * time.Minute))
	require.Len(t, fixture.orthanc.queries, 3)
}

func TestNothingIsFetchedWithoutAWholeMissingSeries(t *testing.T) {
	series := func(index int, change func(*orthancAPITypes.SeriesStoredFacts)) func(*orthancAPITypes.StudyStoredFacts) {
		return func(facts *orthancAPITypes.StudyStoredFacts) { change(&facts.SeriesFacts[index]) }
	}
	for name, facts := range map[string]orthancAPITypes.StudyStoredFacts{
		"every series stored": angiogram(8, 8),
		"only a report":       angiogram(9, 8, series(8, func(fact *orthancAPITypes.SeriesStoredFacts) { fact.Modality = "SR" })),
		"a stored series short of an image": angiogram(8, 8, series(3, func(fact *orthancAPITypes.SeriesStoredFacts) {
			fact.Announced, fact.Complete = 2, false
		})),
		"a series announced empty": angiogram(9, 8, series(8, func(fact *orthancAPITypes.SeriesStoredFacts) { fact.Announced = 0 })),
		"removed from the store":   angiogram(8, 0),
		"a move under way":         angiogram(9, 8, func(facts *orthancAPITypes.StudyStoredFacts) { facts.MovesActive = true }),
		"no PACS answers":          angiogram(9, 8, func(facts *orthancAPITypes.StudyStoredFacts) { facts.PACSSource = false }),
		"three follow-ups already": angiogram(9, 8, func(facts *orthancAPITypes.StudyStoredFacts) {
			facts.FollowUps = []time.Time{time.Now(), time.Now(), time.Now()}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLateFixture(t, facts)
			fixture.pass(time.Now())
			require.Len(t, fixture.orthanc.queries, 1)
			require.Empty(t, fixture.orthanc.followUps)
		})
	}
}

func TestExamsThatAreNotLookedAt(t *testing.T) {
	now := time.Now()
	for name, change := range map[string]func(*entity.InferenceIngestionCandidate){
		"unchanged since it was queued": func(candidate *entity.InferenceIngestionCandidate) {
			candidate.LastChangedAt = now.Add(-61 * time.Minute)
		},
		"still growing": func(candidate *entity.InferenceIngestionCandidate) { candidate.LastChangedAt = now.Add(-time.Minute) },
		"not retrieved": func(candidate *entity.InferenceIngestionCandidate) {
			candidate.Status = entity.InferenceIngestionCandidateStatusFailed
		},
		"not an angiogram": func(candidate *entity.InferenceIngestionCandidate) {
			us := "US"
			candidate.ModalitiesInStudy = &us
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLateFixture(t, angiogram(14, 8))
			fixture.each(change)
			fixture.pass(now)
			require.Empty(t, fixture.orthanc.queries)
		})
	}

	t.Run("another job is retrieving it", func(t *testing.T) {
		fixture := newLateFixture(t, angiogram(14, 8))
		candidate := fixture.state.candidates["candidate-3"]
		candidate.Status = entity.InferenceIngestionCandidateStatusRetrievalQueued
		fixture.state.candidates["candidate-3"] = candidate
		fixture.pass(now)
		require.Empty(t, fixture.orthanc.queries)
	})
	t.Run("the retrieval worker holds it", func(t *testing.T) {
		fixture := newLateFixture(t, angiogram(14, 8))
		require.True(t, retrievalStudyLocks.tryLock("tenant-a\x00"+gateStudy))
		defer retrievalStudyLocks.unlock("tenant-a\x00" + gateStudy)
		fixture.pass(now)
		require.Empty(t, fixture.orthanc.queries)
	})
}

func TestAnUnansweredLookIsMadeAgainLater(t *testing.T) {
	fixture := newLateFixture(t, angiogram(14, 8))
	fixture.orthanc.factsErr = errors.New("store unavailable")
	now := time.Now()
	fixture.pass(now)
	fixture.orthanc.factsErr = nil
	fixture.pass(now.Add(5 * time.Minute))
	require.Empty(t, fixture.orthanc.followUps)
	fixture.pass(now.Add(10 * time.Minute))
	require.Equal(t, []int{1}, fixture.orthanc.followUps)
}

func TestAFollowUpThatMustWaitIsTriedAtTheNextPass(t *testing.T) {
	fixture := newLateFixture(t, angiogram(14, 8))
	fixture.orthanc.mustWait = true
	now := time.Now()
	fixture.pass(now)
	require.Empty(t, fixture.orthanc.followUps)
	require.Empty(t, lateImagesLooked.looks, "nothing is noted")
	fixture.orthanc.mustWait = false
	fixture.pass(now.Add(time.Minute))
	require.Equal(t, []int{1}, fixture.orthanc.followUps)
}

func TestAnExamFirstSeenADayAgoGetsNoFollowUp(t *testing.T) {
	now := time.Now()
	for age, fetched := range map[time.Duration]int{23*time.Hour - time.Minute: 1, 23 * time.Hour: 0} {
		fixture := newLateFixture(t, angiogram(14, 8))
		// Reprocessed since: the times of its retrieval are recent.
		candidate := fixture.state.candidates["candidate-3"]
		candidate.FirstSeenAt = now.Add(-age)
		fixture.state.candidates["candidate-3"] = candidate
		fixture.pass(now)
		require.Len(t, fixture.orthanc.followUps, fetched, "first seen %s ago", age)
		require.Len(t, fixture.orthanc.queries, fetched)
	}
}

func TestOnePassLastsThirtySecondsForAllItsExams(t *testing.T) {
	fixture := newLateFixture(t, angiogram(14, 14))
	now := time.Now()
	gathered := newLateImageExams()
	for index := range 3 {
		gathered.exams = append(gathered.exams, lateImageExam{
			job: fixture.state.jobs["job-0"], studyUID: fmt.Sprintf("%s.%d", gateStudy, index), changedAt: now.Add(-time.Hour),
		})
	}
	fixture.service.fetchLateImages(context.Background(), gathered, now)
	require.Len(t, fixture.orthanc.deadlines, 3)
	for _, deadline := range fixture.orthanc.deadlines {
		require.Equal(t, fixture.orthanc.deadlines[0], deadline, "one limit for the pass, not one per exam")
		require.WithinDuration(t, now.Add(30*time.Second), deadline, 5*time.Second)
	}
}

func TestTheRunnerFetchesLateSeriesOfRunningJobsOnly(t *testing.T) {
	run := func(t *testing.T, setting string, status entity.InferenceIngestionJobStatus, listed bool) *lateFixture {
		fixture := newLateFixture(t, angiogram(14, 8))
		t.Setenv("INGESTION_LATE_IMAGES_ENABLED", setting)
		for id, job := range fixture.state.jobs {
			job.Status = status
			fixture.state.jobs[id] = job
		}
		// The counts are those the candidates have: no change in this poll.
		studyAt := time.Now().In(time.Local).Add(-90 * time.Minute)
		if listed {
			fixture.query.studies = []orthancAPITypes.QueryModalityStudyAnswersResponse{{
				StudyInstanceUID: gateStudy, ModalitiesInStudy: "XA\\SR",
				StudyDate: studyAt.Format("20060102"), StudyTime: studyAt.Format("150405"),
			}}
		}
		require.NoError(t, fixture.service.ExecuteInferenceIngestionRunner(context.Background()))
		return fixture
	}
	running := entity.InferenceIngestionJobStatusRunning
	require.Equal(t, []int{1}, run(t, "true", running, true).orthanc.followUps)
	require.Empty(t, run(t, "true", entity.InferenceIngestionJobStatusPausedForDeploy, true).orthanc.queries, "paused job")
	require.Empty(t, run(t, "true", running, false).orthanc.queries, "outside the recent window")
	require.Empty(t, run(t, "", running, true).orthanc.queries, "off by default")
}

// caseExam is an angiogram that goes on in the PACS after its retrieval.
type caseExam struct {
	uid       string
	comes     []time.Duration // when each series reaches the PACS
	images    int             // of a series, one a minute; 1 when not set
	report    int             // the number of the series that is a report; 0 for none
	never     int             // the number of the series that never arrives; 0 for none
	forgotten int             // follow-ups made once rested that are no longer remembered
	stored    map[int]int     // images of each series in the store
	changedAt time.Duration
	seen      int
	fetched   []string // "minute:kind:number"
	rested    []time.Time
	growing   int
}

func (exam *caseExam) announced(index int, at time.Duration) int {
	if at < exam.comes[index] {
		return 0
	}
	return min(1+int((at-exam.comes[index])/time.Minute), max(exam.images, 1))
}

// caseRoom runs the passes of a minute each over exams of one job, retrieved
// at minute 0 with the series there were.
type caseRoom struct {
	gateOrthanc
	t       *testing.T
	service *InferenceCommandService
	state   *lateState
	start   time.Time
	at      time.Duration
	exams   []*caseExam
	busy    time.Duration // a background move is under way until then
	broken  bool          // nothing that is moved arrives
}

func newCaseRoom(t *testing.T, exams ...*caseExam) *caseRoom {
	fixture := newLateFixture(t)
	room := &caseRoom{t: t, service: fixture.service, state: fixture.state, start: time.Now(), exams: exams}
	fixture.service.OrthancCommandServiceInterface = room
	candidate, job := fixture.state.candidates["candidate-0"], fixture.state.order[0]
	fixture.state.order, fixture.state.candidates = []string{job}, map[string]entity.InferenceIngestionCandidate{}
	for _, exam := range exams {
		exam.stored = map[int]int{}
		for index := range exam.comes {
			if images := exam.announced(index, 0); images > 0 {
				exam.stored[index] = images
				exam.seen += images
			}
		}
		candidate.ID, candidate.StudyInstanceUID = exam.uid, exam.uid
		candidate.RetrievalQueuedAt, candidate.RetrievedAt, candidate.LastChangedAt = &room.start, &room.start, room.start.Add(-10*time.Minute)
		fixture.state.candidates[exam.uid] = candidate
	}
	return room
}

func (room *caseRoom) exam(uid string) *caseExam {
	for _, exam := range room.exams {
		if exam.uid == uid {
			return exam
		}
	}
	room.t.Fatalf("no exam %s", uid)
	return nil
}

func (room *caseRoom) StudyStoredFacts(_ context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	exam := room.exam(data.StudyInstanceUID)
	facts := orthancAPITypes.StudyStoredFacts{PACSSource: true, FollowUps: exam.rested, LastFollowUp: exam.forgotten + len(exam.rested), FollowUpsWhileGrowing: exam.growing}
	for index := range exam.comes {
		announced, stored := exam.announced(index, room.at), exam.stored[index]
		if announced == 0 {
			continue
		}
		facts.LocalInstances += stored
		modality := "XA"
		if index > 0 && index == exam.report {
			modality = "SR"
		}
		facts.SeriesFacts = append(facts.SeriesFacts, orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("%s.%d", exam.uid, index), Modality: modality,
			Announced: announced, Counted: true, Stored: stored, Complete: stored >= announced,
		})
	}
	return facts, nil
}

func (room *caseRoom) RetrieveModalityStudyBySeries(ctx context.Context, data orthancServiceTypes.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error) {
	require.Nil(room.t, data.UserID, "a background retrieval")
	if room.at < room.busy {
		return nil, orthancProvider.ErrFollowUpMustWait
	}
	room.busy = room.at + 30*time.Second
	exam, number, kind := room.exam(data.StudyInstanceUID), orthancProvider.FollowUpNumber(ctx), "rested"
	if orthancProvider.FollowUpWhileGrowing(ctx) {
		kind = "growing"
		require.Equal(room.t, exam.growing+1, number)
		exam.growing = number
	} else {
		require.Equal(room.t, exam.forgotten+len(exam.rested)+1, number)
		exam.rested = append(exam.rested, room.start.Add(room.at))
	}
	exam.fetched = append(exam.fetched, fmt.Sprintf("%d:%s:%d", int(room.at/time.Minute), kind, number))
	if !room.broken {
		for index := range exam.comes {
			if index > 0 && index == exam.never || kind == "growing" && (exam.stored[index] > 0 || index > 0 && index == exam.report) {
				continue
			}
			if images := exam.announced(index, room.at); images > 0 {
				exam.stored[index] = images
			}
		}
	}
	return []orthancAPITypes.QueryModalityResponse{{ID: "move"}}, nil
}

// until runs a pass a minute, the given one included.
func (room *caseRoom) until(minute int) {
	for ; room.at <= time.Duration(minute)*time.Minute; room.at += time.Minute {
		now, seen := room.start.Add(room.at), map[string]struct{}{}
		for _, exam := range room.exams {
			images := 0
			for index := range exam.comes {
				images += exam.announced(index, room.at)
			}
			if images != exam.seen {
				candidate := room.state.candidates[exam.uid]
				candidate.LastChangedAt, exam.seen = now, images
				room.state.candidates[exam.uid] = candidate
			}
			seen[exam.uid] = struct{}{}
		}
		job := room.state.jobs[room.state.order[0]]
		candidates, _ := room.state.ListCandidatesByJob(job.ID)
		gathered := newLateImageExams()
		gathered.add(job, candidates, seen, now.Add(-5*time.Minute))
		room.service.fetchLateImages(context.Background(), gathered, now)
	}
}

func (exam *caseExam) requireWhole(t *testing.T) {
	t.Helper()
	for index := range exam.comes {
		require.Equal(t, max(exam.images, 1), exam.stored[index], "series %d", index)
	}
}

// aCase is four left views, then a series every 90 seconds between two minutes.
func aCase(uid string, from, to int) *caseExam {
	exam := &caseExam{uid: uid, comes: make([]time.Duration, 4)}
	for at := time.Duration(from) * time.Minute; at <= time.Duration(to)*time.Minute; at += 90 * time.Second {
		exam.comes = append(exam.comes, at)
	}
	return exam
}

func TestALongCaseIsFetchedWhileItGrows(t *testing.T) {
	exam := aCase("1.2.1", 20, 45) // the right coronary at minute 20
	room := newCaseRoom(t, exam)
	room.until(19)
	require.Empty(t, exam.fetched)
	room.until(25)
	require.Equal(t, []string{"25:growing:1"}, exam.fetched, "five minutes after its first change")
	require.Equal(t, 1, exam.stored[4], "the right coronary is there, the case goes on")
	room.until(90)
	require.Equal(t, []string{
		"25:growing:1", "30:growing:2", "35:growing:3", "40:growing:4", "45:growing:5",
	}, exam.fetched[:5])
	require.LessOrEqual(t, len(exam.fetched), 7)
	exam.requireWhole(t)
}

func TestTheEndOfAVeryLongCaseIsFetchedAfterTheLooksAreUsedUp(t *testing.T) {
	exam := aCase("1.2.1", 5, 90)
	room := newCaseRoom(t, exam)
	room.until(93)
	require.Equal(t, maxGrowingFollowUps, exam.growing)
	require.Empty(t, exam.rested)
	room.until(200)
	require.Len(t, exam.rested, 1)
	exam.requireWhole(t)
}

func TestPausesTakeNothingFromTheEndOfTheCase(t *testing.T) {
	exam := &caseExam{uid: "1.2.1", comes: []time.Duration{0}}
	for minute := 10; minute <= 70; minute += 12 { // six series, a rest after each
		exam.comes = append(exam.comes, time.Duration(minute)*time.Minute)
	}
	room := newCaseRoom(t, exam)
	room.until(120)
	exam.requireWhole(t)
	require.LessOrEqual(t, len(exam.fetched), 6, "one for each change")
}

func TestTwoCasesAtOnceAreBothFetched(t *testing.T) {
	first, second := aCase("1.2.1", 10, 35), aCase("1.2.2", 10, 40)
	room := newCaseRoom(t, first, second)
	room.until(17)
	require.Equal(t, 1, first.growing)
	require.Equal(t, 1, second.growing)
	room.until(120)
	first.requireWhole(t)
	second.requireWhole(t)
	require.LessOrEqual(t, first.growing, maxGrowingFollowUps)
}

func TestARestartDuringACaseChangesNoCount(t *testing.T) {
	exam := aCase("1.2.1", 10, 60)
	room := newCaseRoom(t, exam)
	room.until(26)
	require.Equal(t, 3, exam.growing)
	lateImagesLooked = newLateImageLooks()
	room.until(33)
	require.Equal(t, 4, exam.growing, "looked at within five minutes, and counted on")
	lateImagesLooked = newLateImageLooks()
	room.until(120)
	require.LessOrEqual(t, exam.growing, maxGrowingFollowUps)
	exam.requireWhole(t)
}

func TestASeriesFetchedWhileThePACSReceivesItIsCompletedOnceTheExamRested(t *testing.T) {
	// The last series reaches the PACS image by image, and is fetched meanwhile.
	exam := &caseExam{uid: "1.2.1", comes: []time.Duration{0, 10 * time.Minute, 14 * time.Minute}, images: 4}
	room := newCaseRoom(t, exam)
	exam.stored[0] = 4
	room.until(16)
	require.Equal(t, 1, exam.growing)
	require.Equal(t, 2, exam.stored[2])
	room.until(60)
	exam.requireWhole(t)
	require.Len(t, exam.rested, 1)
}

func TestSeriesThatNeverArriveAreAskedForThreeTimesAfterARest(t *testing.T) {
	exam := aCase("1.2.1", 5, 90)
	room := newCaseRoom(t, exam)
	room.broken = true
	room.until(400)
	require.Equal(t, maxGrowingFollowUps, exam.growing)
	require.Len(t, exam.rested, maxLateImageFollowUps)
}

func TestAnExamThatRestedForOneJobIsNoLongerGrowing(t *testing.T) {
	fixture := newLateFixture(t, angiogram(14, 8))
	now, study := time.Now(), map[string]struct{}{gateStudy: {}}
	job, candidate := fixture.state.jobs["job-0"], fixture.state.candidates["candidate-0"]
	for _, order := range [][]time.Duration{{30 * time.Minute, 5 * time.Minute}, {5 * time.Minute, 30 * time.Minute}} {
		gathered := newLateImageExams()
		for _, stability := range order {
			gathered.add(job, []entity.InferenceIngestionCandidate{candidate}, study, now.Add(-stability))
		}
		require.Len(t, gathered.exams, 1)
		require.False(t, gathered.exams[0].growing)
	}
}

func TestAReportLeftDuringTheCaseIsFetchedOnceTheExamRested(t *testing.T) {
	exam := &caseExam{uid: "1.2.1", comes: []time.Duration{0, 10 * time.Minute, 12 * time.Minute}, report: 2}
	room := newCaseRoom(t, exam)
	room.until(16)
	require.Equal(t, []string{"15:growing:1"}, exam.fetched)
	require.Zero(t, exam.stored[2])
	room.until(60)
	require.Equal(t, []string{"15:growing:1", "17:rested:1"}, exam.fetched)
	exam.requireWhole(t)
}

func TestTheNextFollowUpIsNumberedAfterTheHighestThatIsRemembered(t *testing.T) {
	exam := aCase("1.2.1", 5, 5)
	exam.forgotten = 1
	room := newCaseRoom(t, exam)
	room.broken = true
	room.until(200) // the room checks each number
	require.Len(t, exam.rested, maxLateImageFollowUps)
}

// The worst exam: a series that never arrives, beside a case of an hour and then
// counts that change, and rest, for as long as an exam is looked at.
func TestAnExamIsFetchedTwentyTimesAtMostInADay(t *testing.T) {
	for _, pause := range []int{6, 7, 11, 16, 26, 36, 61} {
		exam := aCase("1.2.1", 5, 65)
		exam.never = 4
		for minute := 80; minute < 23*60; minute += pause {
			exam.comes = append(exam.comes, time.Duration(minute)*time.Minute)
		}
		room := newCaseRoom(t, exam)
		candidate := room.state.candidates[exam.uid]
		candidate.FirstSeenAt = room.start
		room.state.candidates[exam.uid] = candidate
		room.until(24 * 60)
		require.Equal(t, maxGrowingFollowUps, exam.growing, "a change every %d minutes", pause)
		require.Len(t, exam.rested, maxLateImageFollowUpsInAll, "a change every %d minutes", pause)
		require.Len(t, exam.fetched, 20)
	}
}
