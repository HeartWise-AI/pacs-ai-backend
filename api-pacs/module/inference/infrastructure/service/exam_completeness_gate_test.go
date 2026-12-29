package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	orthancApplication "api-pacs/module/orthanc/application"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// Invented identifiers: no exam and no patient of a real site.
const gateStudy = "1.2.826.0.1.3680043.8.498.999900010001"

// gateOrthanc is the PACS and the local store as the gate sees them. facts
// are answered in turn, the last one for good; a retrieval that ends well
// makes the store hold afterRetrieve, when set.
type gateOrthanc struct {
	orthancApplication.OrthancCommandServiceInterface
	mu            sync.Mutex
	facts         []orthancAPITypes.StudyStoredFacts
	factsErr      error
	queries       []orthancServiceTypes.StudyStoredFactsQuery
	retrieves     int
	retrieveErr   error
	afterRetrieve *orthancAPITypes.StudyStoredFacts
}

func (orthanc *gateOrthanc) StudyStoredFacts(_ context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	orthanc.queries = append(orthanc.queries, data)
	if orthanc.factsErr != nil {
		return orthancAPITypes.StudyStoredFacts{}, orthanc.factsErr
	}
	facts := orthanc.facts[0]
	if len(orthanc.facts) > 1 {
		orthanc.facts = orthanc.facts[1:]
	}
	return facts, nil
}

func (orthanc *gateOrthanc) RetrieveModalityStudyBySeries(context.Context, orthancServiceTypes.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	orthanc.retrieves++
	if orthanc.retrieveErr != nil {
		return nil, orthanc.retrieveErr
	}
	if orthanc.afterRetrieve != nil {
		orthanc.facts = []orthancAPITypes.StudyStoredFacts{*orthanc.afterRetrieve}
	}
	return []orthancAPITypes.QueryModalityResponse{{ID: "move-1"}}, nil
}

func (orthanc *gateOrthanc) lastQuery() orthancServiceTypes.StudyStoredFactsQuery {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	return orthanc.queries[len(orthanc.queries)-1]
}

func (orthanc *gateOrthanc) retrieved() int {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	return orthanc.retrieves
}

// Facts of an exam of three series of ten images, whole and at rest.
func storedFacts(change func(*orthancAPITypes.StudyStoredFacts)) orthancAPITypes.StudyStoredFacts {
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: 3, AnnouncedSeries: 3, Announced: 30, LocalSeries: 3, LocalInstances: 30,
		Stable: true, Fingerprint: "3/30/20260101T000000",
	}
	if change != nil {
		change(&facts)
	}
	return facts
}

var (
	wholeExam = storedFacts(nil)
	// One series of three arrived; nothing is moving.
	partExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalSeries, facts.LocalInstances, facts.Fingerprint = 2, 1, 10, "1/10/20260101T000000"
	})
	// Whole, its last image stored a moment ago: the store does not call it stable yet.
	freshExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.Stable = false })
	// One series announced with ten images holds nine, and nothing moves.
	shortExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalInstances, facts.Fingerprint = 1, 29, "3/29/20260101T000000"
	})
	nothingStored = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalSeries, facts.LocalInstances, facts.Stable, facts.Fingerprint = 3, 0, 0, false, "0/0/"
	})
	// The PACS lists the exam and announces no image for any series of it.
	emptyExam = orthancAPITypes.StudyStoredFacts{PACSSource: true, AnnouncedSeries: 2, Fingerprint: "0/0/"}
)

type gateFixture struct {
	t          *testing.T
	service    *InferenceCommandService
	state      *realtimeWorklistE2EState
	orthanc    *gateOrthanc
	dispatched chan serviceTypes.DispatchStudyRequest
	job        entity.InferenceIngestionJob
	candidate  entity.InferenceIngestionCandidate
}

// newGateFixture is one exam with one candidate of a running ingestion job,
// in the given status, with the gate on.
func newGateFixture(t *testing.T, status entity.InferenceIngestionCandidateStatus, facts ...orthancAPITypes.StudyStoredFacts) *gateFixture {
	t.Helper()
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "1")
	examSightings.forgetAll()
	t.Cleanup(examSightings.forgetAll)

	job := entity.InferenceIngestionJob{
		ID: "job-a", TenantID: "tenant-a", ContainerID: "container-a", ModelName: "EchoModel", ModelVersion: "v1",
		DICOMModality: "PACS", Modalities: []string{"US"}, Status: entity.InferenceIngestionJobStatusRunning,
	}
	queuedAt := time.Now()
	candidate := entity.InferenceIngestionCandidate{
		ID: "candidate-a", TenantID: "tenant-a", IngestionJobID: job.ID, StudyInstanceUID: gateStudy,
		Status: status, RetrievalQueuedAt: &queuedAt,
	}
	state := &realtimeWorklistE2EState{
		candidates: map[string]entity.InferenceIngestionCandidate{candidate.ID: candidate},
		jobs:       map[string]entity.InferenceIngestionJob{job.ID: job},
		runs:       map[string]entity.InferenceIngestionProcessingRun{},
		executions: map[string]entity.InferenceIngestionProcessingJob{},
	}
	orthanc := &gateOrthanc{facts: facts}
	dispatched := make(chan serviceTypes.DispatchStudyRequest, 4)
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface:         state,
		InferenceCommandRepositoryInterface:       state,
		InferenceProcessingRunRepositoryInterface: state,
		InferenceQuotaManagerInterface:            &recordingInferenceQuotaManager{},
		OrthancCommandServiceInterface:            orthanc,
		OrthancQueryServiceInterface: &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
			ID: "move-1", State: string(orthancAPITypes.JobSuccess),
		}}},
		ProcessingDispatcherInterface: &guardedProcessingDispatcher{
			dispatchCall: dispatched, response: serviceTypes.DispatchStudyResponse{JobID: "study-job-a"},
			echoManualCorrelation: true,
		},
		StudyServiceDispatchSemaphore: make(chan struct{}, 1),
	}
	configureReadyInferenceContainer(service)
	return &gateFixture{t: t, service: service, state: state, orthanc: orthanc, dispatched: dispatched, job: job, candidate: candidate}
}

func (fixture *gateFixture) stored() entity.InferenceIngestionCandidate {
	return fixture.state.candidates[fixture.candidate.ID]
}

func (fixture *gateFixture) requireModelsStarted() {
	fixture.t.Helper()
	select {
	case <-fixture.dispatched:
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("the models were not started")
	}
}

func (fixture *gateFixture) requireNoModelStarted() {
	fixture.t.Helper()
	select {
	case <-fixture.dispatched:
		fixture.t.Fatal("models were started on an exam that is not complete")
	case <-time.After(150 * time.Millisecond):
	}
}

// One pass of the retrieval worker over the candidate.
func (fixture *gateFixture) workerPass() {
	fixture.t.Helper()
	require.NoError(fixture.t, fixture.service.retrieveQueuedIngestionCandidate(context.Background(), fixture.job, fixture.stored()))
}

func (fixture *gateFixture) reprocess() (serviceTypes.CreateStudyProcessingRunResult, error) {
	userID := "user-a"
	return fixture.service.CreateManualStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: gateStudy, UserID: &userID,
	})
}

// --- the rule ---

func TestGateRule(t *testing.T) {
	now := time.Now()
	window := 20 * time.Second
	for name, tc := range map[string]struct {
		facts         orthancAPITypes.StudyStoredFacts
		complete      bool
		notVerifiable bool
		reason        examIncompleteReason
		waits         bool
	}{
		"every announced series stored, nothing under way, at rest": {facts: wholeExam, complete: true},
		"nothing stored":                         {facts: nothingStored, reason: examNotStored},
		"a series short of its announced images": {facts: shortExam, reason: examImagesMissing},
		"a series short while a move is under way": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing, f.MovesActive = 1, true }),
			reason: examMoveUnderWay, waits: true,
		},
		"whole but a move is under way": {
			facts: storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }), reason: examMoveUnderWay, waits: true,
		},
		"whole but the store does not call it stable, first reading": {facts: freshExam, reason: examStillArriving, waits: true},
		"an upload of the exam is receiving images or being deleted": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Upload = orthancAPITypes.UploadUnderWay }),
			reason: examUploadUnderWay, waits: true,
		},
		"a finished upload of the tenant that no PACS lists, stored a moment ago": {
			facts: orthancAPITypes.StudyStoredFacts{
				LocalSeries: 1, LocalInstances: 4, Fingerprint: "1/4/x", Upload: orthancAPITypes.UploadFinished,
			},
			complete: true,
		},
		"a finished upload the PACS lists with more series is compared with the PACS": {
			facts: storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
				f.Missing, f.LocalSeries, f.LocalInstances, f.Upload = 2, 1, 10, orthancAPITypes.UploadFinished
			}),
			reason: examImagesMissing,
		},
		"a finished upload while the PACS cannot answer is not judged": {
			facts: orthancAPITypes.StudyStoredFacts{
				LocalSeries: 1, LocalInstances: 4, Stable: true, Fingerprint: "1/4/x",
				Upload: orthancAPITypes.UploadFinished, SourceUnanswered: true,
			},
			reason: examCannotVerify, waits: true,
		},
		"no PACS can answer": {
			facts:  orthancAPITypes.StudyStoredFacts{LocalSeries: 3, LocalInstances: 30, Stable: true, Fingerprint: "3/30/x", SourceUnanswered: true},
			reason: examCannotVerify, waits: true,
		},
		"no PACS lists the exam, at rest": {
			facts:    orthancAPITypes.StudyStoredFacts{LocalSeries: 3, LocalInstances: 30, Stable: true, Fingerprint: "3/30/x"},
			complete: true, notVerifiable: true,
		},
		"a stored series without an announced count, first reading, even at rest": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 1 }),
			reason: examAwaitingRecount, waits: true,
		},
		"the PACS announces no image at all": {facts: emptyExam, reason: examEmpty},
		"picked series whole, stored a moment ago": {
			facts:    storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.Stable = true, false }),
			complete: true,
		},
		"a picked series short": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.Missing = true, 1 }),
			reason: examImagesMissing,
		},
		"a picked series being moved": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.MovesActive = true, true }),
			reason: examMoveUnderWay, waits: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			examSightings.forgetAll()
			decision := decideExamCompleteness(tc.facts, "tenant-a\x00rule", now, window)
			require.Equal(t, tc.complete, decision.Complete)
			require.Equal(t, tc.reason, decision.Reason)
			require.Equal(t, tc.waits, decision.waits())
			require.Equal(t, tc.notVerifiable, decision.NotVerifiable)
		})
	}
	examSightings.forgetAll()
}

// The store's clock and time zone play no part: a copy is at rest when the
// store says so, or when it was read twice unchanged, a window apart on this
// clock. A last-update mark hours in the past or in the future changes
// nothing (review major 9).
func TestGateRuleNeverComparesTheStoresClock(t *testing.T) {
	const key = "tenant-a\x00clock"
	now := time.Now()
	window := 20 * time.Second
	for _, mark := range []string{"19990101T000000", "20991231T235959", ""} {
		examSightings.forgetAll()
		facts := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Stable, f.Fingerprint = false, "3/30/"+mark })

		require.Equal(t, examStillArriving, decideExamCompleteness(facts, key, now, window).Reason, mark)
		require.Equal(t, examStillArriving, decideExamCompleteness(facts, key, now.Add(19*time.Second), window).Reason, mark)
		require.True(t, decideExamCompleteness(facts, key, now.Add(20*time.Second), window).Complete, mark)

		// An image arrives: the copy changed, the window starts again.
		grown := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
			f.Stable, f.LocalInstances, f.Fingerprint = false, 31, "3/31/"+mark
		})
		require.Equal(t, examStillArriving, decideExamCompleteness(grown, key, now.Add(21*time.Second), window).Reason, mark)
	}
	examSightings.forgetAll()
}

// The candidates of one exam read it one after the other. The reading of one
// counts for the next: they do not start each other over (review blocker 4).
func TestGateRuleSiblingReadingsDoNotResetEachOther(t *testing.T) {
	examSightings.forgetAll()
	defer examSightings.forgetAll()
	const key = "tenant-a\x00siblings"
	now := time.Now()
	window := 20 * time.Second
	uncounted := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 3 })

	first := decideExamCompleteness(uncounted, key, now, window)
	require.Equal(t, examAwaitingRecount, first.Reason)

	later := now.Add(window)
	for sibling := 0; sibling < 5; sibling++ {
		decision := decideExamCompleteness(uncounted, key, later.Add(time.Duration(sibling)*time.Millisecond), window)
		require.True(t, decision.Complete, "candidate %d of the same exam", sibling)
		require.True(t, decision.NotVerifiable)
		require.Equal(t, examBasisSeriesNotCounted, decision.Basis)
	}
}

// Counts that stay short are accepted only after the mover found nothing to
// move, or after examShortCountRounds retrievals that ended well and changed
// nothing, and then only on a copy read twice unchanged (review major 7).
func TestGateRuleShortCountsAreAcceptedOnlyAfterRetrievalsThatChangeNothing(t *testing.T) {
	defer examSightings.forgetAll()
	now := time.Now()
	window := 20 * time.Second
	query := examQuery{tenantID: "tenant-a", studyInstanceUID: "short"}

	t.Run("retrievals that end well and change nothing", func(t *testing.T) {
		examSightings.forgetAll()
		for round := 1; round < examShortCountRounds; round++ {
			require.Equal(t, examImagesMissing, decideExamCompleteness(shortExam, query.key(), now, window).Reason)
			require.Equal(t, round, noteShortRetrieval(query, shortExam, false))
		}
		require.Equal(t, examImagesMissing, decideExamCompleteness(shortExam, query.key(), now, window).Reason)
		require.Equal(t, examShortCountRounds, noteShortRetrieval(query, shortExam, false))

		decision := decideExamCompleteness(shortExam, query.key(), now.Add(window), window)
		require.True(t, decision.Complete)
		require.True(t, decision.NotVerifiable)
		require.Equal(t, examBasisCountsShort, decision.Basis)
	})

	t.Run("a retrieval that brought images starts the count again", func(t *testing.T) {
		examSightings.forgetAll()
		noteShortRetrieval(query, partExam, false)
		noteShortRetrieval(query, partExam, false)
		require.Equal(t, 1, noteShortRetrieval(query, shortExam, false))
		require.Equal(t, examImagesMissing, decideExamCompleteness(shortExam, query.key(), now.Add(window), window).Reason)
	})

	t.Run("the mover compared image by image and found nothing to move", func(t *testing.T) {
		examSightings.forgetAll()
		require.Equal(t, examImagesMissing, decideExamCompleteness(shortExam, query.key(), now, window).Reason)
		noteShortRetrieval(query, shortExam, true)
		require.Equal(t, examAwaitingRecount, decideExamCompleteness(shortExam, query.key(), now.Add(time.Second), window).Reason)
		require.True(t, decideExamCompleteness(shortExam, query.key(), now.Add(window), window).Complete)
		// Other counts were never accepted.
		require.Equal(t, examImagesMissing, decideExamCompleteness(partExam, query.key(), now.Add(2*window), window).Reason)
	})
}

func TestGateSettings(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "")
	require.True(t, examCompleteGateEnabled(), "the gate is on unless switched off")
	require.Equal(t, defaultRetrievalWorkers, retrievalWorkers())
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	require.False(t, examCompleteGateEnabled())
	require.Equal(t, 1, retrievalWorkers(), "gate off and nothing set: one worker, as before the gate")
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "40")
	require.Equal(t, maxRetrievalWorkers, retrievalWorkers())
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "0")
	require.Equal(t, 1, retrievalWorkers())
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "45")
	require.Equal(t, 45*time.Second, examStableWindow())
	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "5")
	require.Equal(t, 5*time.Minute, examGateMaxWait())
}

// --- the automatic path ---

// Sequence 1: another candidate's retrieval failed and left one series of
// three. The runner queues this candidate, the worker retrieves what is
// missing, and the models start only on the whole exam.
func TestAPartlyStoredExamIsRetrievedBeforeItsModelsStart(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusStable, partExam)
	fixture.orthanc.afterRetrieve = &wholeExam

	fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.stored())
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()

	fixture.workerPass()
	require.Equal(t, 1, fixture.orthanc.retrieved())
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	fixture.requireModelsStarted()
	require.Equal(t, []string{"PACS"}, fixture.orthanc.lastQuery().ModalityIDs)
	require.False(t, fixture.orthanc.lastQuery().UploadStandsAlone, "an automatic candidate is always compared with its PACS")
}

// The worker never waits in place for an exam to come to rest: it leaves the
// candidate queued and returns at once (review blocker 4). After the moves
// the exam is whole but not at rest: no model starts on this pass, the
// candidate is queued again without its finished moves, and the next pass
// starts the models.
func TestTheWorkerYieldsInsteadOfWaitingForAnExamToComeToRest(t *testing.T) {
	t.Run("an exam that is still arriving", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, freshExam)
		t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "3600")

		started := time.Now()
		result, err := fixture.service.retrieveStableCandidate(context.Background(), fixture.job, fixture.stored())

		require.NoError(t, err)
		require.Less(t, time.Since(started), time.Second)
		require.Equal(t, candidateRetrievalOutcomeWaiting, result.Outcome)
		require.Equal(t, string(examStillArriving), *result.LastRetrievalError)
		require.Zero(t, fixture.orthanc.retrieved())
	})

	t.Run("after its own moves ended well", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		fixture.orthanc.afterRetrieve = &freshExam
		t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "3600")

		started := time.Now()
		fixture.workerPass()

		require.Less(t, time.Since(started), time.Second)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
		require.Empty(t, fixture.stored().OrthancJobIDs, "the finished moves are not read again")
		fixture.requireNoModelStarted()

		// The store now calls the copy stable.
		fixture.orthanc.mu.Lock()
		fixture.orthanc.facts = []orthancAPITypes.StudyStoredFacts{wholeExam}
		fixture.orthanc.mu.Unlock()
		fixture.workerPass()
		require.Equal(t, 1, fixture.orthanc.retrieved())
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
		fixture.requireModelsStarted()
	})
}

// A candidate whose exam never becomes complete fails after the longest
// wait, with the reason.
func TestACandidateThatWaitedTooLongFails(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued,
		storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }))
	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "1")
	candidate := fixture.stored()
	long := time.Now().Add(-2 * time.Minute)
	candidate.RetrievalQueuedAt = &long
	fixture.state.candidates[candidate.ID] = candidate

	fixture.workerPass()

	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
	require.Contains(t, *fixture.stored().LastRetrievalError, string(examMoveUnderWay))
	fixture.requireNoModelStarted()
}

// Review major 7: a series announced with ten images holds the nine the PACS
// really has. The moves end well and change nothing. The candidate is not
// failed: it is retrieved again on later passes, and after
// examShortCountRounds such retrievals the exam is accepted, recorded as not
// verifiable with the jobs of the retrieval.
func TestAnInflatedAnnouncedCountDoesNotFailTheExamForever(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, shortExam)
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "0")

	for round := 1; round <= examShortCountRounds; round++ {
		fixture.workerPass()
		require.Equal(t, round, fixture.orthanc.retrieved())
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "round %d", round)
		fixture.requireNoModelStarted()
	}

	fixture.workerPass()
	require.Equal(t, examShortCountRounds, fixture.orthanc.retrieved(), "accepted: nothing is retrieved again")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	fixture.requireModelsStarted()

	var details struct {
		Completeness string `json:"completeness"`
		Basis        string `json:"basis"`
	}
	require.NoError(t, json.Unmarshal([]byte(*fixture.stored().LastRetrievalErrorDetails), &details))
	require.Equal(t, "not_verifiable", details.Completeness)
	require.Equal(t, examBasisCountsShort, details.Basis)
}

// The mover compared the exam with the PACS image by image and found
// nothing to move although a count is short: accepted, as not verifiable.
func TestTheMoverFindsNothingMissingAlthoughACountIsShort(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, shortExam)
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "0")
	fixture.orthanc.retrieveErr = errors.New(apiError.DuplicateRecord)

	fixture.workerPass()

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	require.Contains(t, *fixture.stored().LastRetrievalErrorDetails, `"completeness":"not_verifiable"`)
	fixture.requireModelsStarted()
}

// Review major 8: the record that completeness was not verifiable is kept
// next to the jobs of the retrieval, not overwritten by them.
func TestTheNotVerifiableRecordIsKeptWithTheJobsOfTheRetrieval(t *testing.T) {
	uncounted := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 3 })
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
	fixture.orthanc.afterRetrieve = &uncounted
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "0")

	fixture.workerPass()

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	var details struct {
		Completeness string                           `json:"completeness"`
		Basis        string                           `json:"basis"`
		Jobs         []orthancAPITypes.GetJobResponse `json:"jobs"`
	}
	require.NoError(t, json.Unmarshal([]byte(*fixture.stored().LastRetrievalErrorDetails), &details))
	require.Equal(t, "not_verifiable", details.Completeness)
	require.Equal(t, examBasisSeriesNotCounted, details.Basis)
	require.Len(t, details.Jobs, 1)
	require.Equal(t, "move-1", details.Jobs[0].ID)
}

// A stored series without an announced count needs the same copy read twice,
// even when the store calls it stable: not on the first pass.
func TestASeriesWithoutACountNeedsTwoReadings(t *testing.T) {
	uncounted := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 3 })
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, uncounted)

	fixture.workerPass()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
	require.Zero(t, fixture.orthanc.retrieved())

	time.Sleep(1100 * time.Millisecond)
	fixture.workerPass()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	fixture.requireModelsStarted()
}

// Owner's ruling: an exam its PACS announces with no image is closed as
// failed with the state "empty_exam". Nothing is retrieved, retried or run.
func TestAnEmptyExamIsClosedAndNeverRetrievedOrRun(t *testing.T) {
	t.Run("at the ingestion runner", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusStable, emptyExam)

		fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.stored())

		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
		require.Equal(t, "empty_exam", *fixture.stored().LastRetrievalState)
		require.Zero(t, fixture.orthanc.retrieved())
		fixture.requireNoModelStarted()
	})
	t.Run("at the retrieval worker", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, emptyExam)

		fixture.workerPass()

		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
		require.Equal(t, "empty_exam", *fixture.stored().LastRetrievalState)
		require.Zero(t, fixture.orthanc.retrieved())
		fixture.requireNoModelStarted()
	})
}

// The local store or the database failing: the candidate is neither
// dispatched nor failed.
func TestAnExamThatCannotBeReadIsNeitherDispatchedNorFailed(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	fixture.orthanc.factsErr = errors.New("Orthanc unavailable")

	fixture.workerPass()

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
}

// --- manual reprocess ---

// Review major 5: the exam is compared with the modality of every ingestion
// job it runs under, not with one of them.
func TestManualReprocessAsksEveryPACSOfItsJobs(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrieved, partExam)
	other := fixture.job
	other.ID, other.DICOMModality, other.ModelName = "job-b", "PACS_B", "OtherModel"
	fixture.state.jobs[other.ID] = other
	sibling := fixture.candidate
	sibling.ID, sibling.IngestionJobID = "candidate-b", other.ID
	fixture.state.candidates[sibling.ID] = sibling

	_, err := fixture.reprocess()

	require.NoError(t, err)
	require.ElementsMatch(t, []string{"PACS", "PACS_B"}, fixture.orthanc.lastQuery().ModalityIDs)
	require.True(t, fixture.orthanc.lastQuery().UploadStandsAlone)
	// Not complete: both candidates are queued for retrieval and nothing starts.
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.state.candidates["candidate-a"].Status)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.state.candidates["candidate-b"].Status)
	fixture.requireNoModelStarted()
}

func TestManualReprocessOfACompleteExamStartsItsModelsAtOnce(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrieved, wholeExam)

	_, err := fixture.reprocess()

	require.NoError(t, err)
	fixture.requireModelsStarted()
	require.Zero(t, fixture.orthanc.retrieved())
}

func TestManualReprocessWhileThePACSCannotAnswerQueuesAndStartsNothing(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrieved,
		storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.PACSSource, f.SourceUnanswered = false, true }))

	_, err := fixture.reprocess()

	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
}

// --- several retrieval workers ---

// queuedCandidates lets the worker list the candidates queued for retrieval.
type queuedCandidates struct {
	*realtimeWorklistE2EState
	queued []entity.InferenceIngestionCandidate
}

func (state queuedCandidates) ListCandidatesQueuedForRetrieval() ([]entity.InferenceIngestionCandidate, error) {
	return state.queued, nil
}

// examTraffic answers "still arriving" slowly and records how many exams,
// and how many candidates of one exam, were being decided at once.
type examTraffic struct {
	orthancApplication.OrthancCommandServiceInterface
	mu         sync.Mutex
	inStudy    map[string]int
	exams      int
	maxExams   int
	maxInStudy int
	decisions  atomic.Int32
}

func (traffic *examTraffic) StudyStoredFacts(_ context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	traffic.mu.Lock()
	if traffic.inStudy[data.StudyInstanceUID] == 0 {
		traffic.exams++
	}
	traffic.inStudy[data.StudyInstanceUID]++
	traffic.maxExams = max(traffic.maxExams, traffic.exams)
	traffic.maxInStudy = max(traffic.maxInStudy, traffic.inStudy[data.StudyInstanceUID])
	traffic.mu.Unlock()

	time.Sleep(40 * time.Millisecond)
	traffic.decisions.Add(1)

	traffic.mu.Lock()
	traffic.inStudy[data.StudyInstanceUID]--
	if traffic.inStudy[data.StudyInstanceUID] == 0 {
		traffic.exams--
	}
	traffic.mu.Unlock()
	return freshExam, nil
}

// Owner's ruling: several exams are handled at once, the candidates of one
// exam never.
func TestTheRetrievalWorkerHandlesSeveralExamsAtOnceButOneExamByOneWorker(t *testing.T) {
	for name, tc := range map[string]struct {
		workers  string
		maxExams int
	}{
		"three workers": {workers: "3", maxExams: 3},
		"one worker":    {workers: "1", maxExams: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, freshExam)
			t.Setenv("INGESTION_RETRIEVAL_WORKERS", tc.workers)
			t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "3600")
			traffic := &examTraffic{inStudy: map[string]int{}}
			fixture.service.OrthancCommandServiceInterface = traffic
			var queued []entity.InferenceIngestionCandidate
			for _, study := range []string{gateStudy + ".1", gateStudy + ".2", gateStudy + ".3", gateStudy + ".4"} {
				for _, model := range []string{"a", "b", "c"} {
					candidate := fixture.candidate
					candidate.ID, candidate.StudyInstanceUID = "candidate-"+study+model, study
					queued = append(queued, candidate)
				}
			}
			fixture.service.InferenceQueryRepositoryInterface = queuedCandidates{realtimeWorklistE2EState: fixture.state, queued: queued}

			require.NoError(t, fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background()))

			require.EqualValues(t, len(queued), traffic.decisions.Load(), "every queued candidate was looked at")
			require.Equal(t, tc.maxExams, traffic.maxExams)
			require.Equal(t, 1, traffic.maxInStudy, "two candidates of one exam were decided at the same time")
		})
	}
}

// --- runs someone asks for ---

func gatedViewerRunFixture(t *testing.T, facts orthancAPITypes.StudyStoredFacts) (*viewerRunFixture, *gateOrthanc) {
	t.Helper()
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	examSightings.forgetAll()
	t.Cleanup(examSightings.forgetAll)
	fixture := newViewerRunFixture(t)
	orthanc := &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{facts}}
	fixture.service.OrthancCommandServiceInterface = orthanc
	// The tenant ingests this model automatically from its PACS, and the
	// exam's automatic candidate is not retrieved yet.
	fixture.query.jobs = []entity.InferenceIngestionJob{{
		ID: "job-1", TenantID: "tenant-a", ModelID: "registration-1", ContainerID: "container-1",
		ModelName: "DeepCORO-JEPA", ModelVersion: "1.3.0", Modalities: []string{"XA"},
		DICOMModality: "PACS", Status: entity.InferenceIngestionJobStatusRunning,
	}}
	fixture.query.candidates = []entity.InferenceIngestionCandidate{{
		ID: "candidate-auto", TenantID: "tenant-a", IngestionJobID: "job-1", StudyInstanceUID: "1.2.3",
		Status: entity.InferenceIngestionCandidateStatusRetrievalQueued,
	}}
	return fixture, orthanc
}

// Review blocker 3: a run asked from the viewer on an exam that is still
// being retrieved is refused with a code, starts nothing, and leaves the
// automatic candidate as it is.
func TestAViewerRunOnAnExamStillBeingRetrievedIsRefused(t *testing.T) {
	for name, facts := range map[string]orthancAPITypes.StudyStoredFacts{
		"series missing":     partExam,
		"a move under way":   storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }),
		"not at rest":        freshExam,
		"the PACS is silent": storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.PACSSource, f.SourceUnanswered = false, true }),
		"an upload under way": storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
			f.Upload = orthancAPITypes.UploadUnderWay
		}),
	} {
		t.Run(name, func(t *testing.T) {
			fixture, orthanc := gatedViewerRunFixture(t, facts)

			_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

			require.EqualError(t, err, apiError.StudyStillBeingRetrieved)
			require.Equal(t, []string{"PACS"}, orthanc.lastQuery().ModalityIDs, "compared with the PACS of the tenant's ingestion jobs")
			require.Empty(t, fixture.plans)
			require.Empty(t, fixture.quota.reserved)
			require.Empty(t, fixture.command.retrieved, "the automatic candidate was marked retrieved")
			require.Empty(t, fixture.dispatchCalls)
		})
	}
}

// Ruling 3(a): on a complete exam the run takes a candidate of its own under
// a viewer-owned job. The automatic candidate keeps its status, so the
// automatic run of the exam still happens.
func TestAViewerRunNeverTakesOverAnAutomaticCandidate(t *testing.T) {
	fixture, _ := gatedViewerRunFixture(t, wholeExam)

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	<-fixture.dispatchCalls
	require.Len(t, fixture.command.insertedJob, 1)
	require.Equal(t, viewerIngestionJobSource, fixture.command.insertedJob[0].DICOMModality)
	require.NotContains(t, fixture.command.retrieved, "candidate-auto")
	require.NotEqual(t, "candidate-auto", fixture.plans[0].Executions[0].CandidateID)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.query.candidates[0].Status)
}

// Ruling 3(c): with hand-picked series the gate is asked about those series
// only; they may be complete while the rest of the exam still arrives.
func TestAViewerRunOnPickedSeriesNeedsThoseSeriesOnly(t *testing.T) {
	picked := []string{"1.2.3.1", "1.2.3.2"}
	input := viewerRunInput()
	input.SeriesInstanceUIDs = picked

	t.Run("picked series complete", func(t *testing.T) {
		fixture, orthanc := gatedViewerRunFixture(t, storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
			f.Picked, f.Stable, f.Series, f.LocalSeries = true, false, 2, 2
		}))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

		require.NoError(t, err)
		<-fixture.dispatchCalls
		require.Equal(t, picked, orthanc.lastQuery().SeriesInstanceUIDs)
	})
	t.Run("a picked series short", func(t *testing.T) {
		fixture, _ := gatedViewerRunFixture(t, storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.Missing = true, 1 }))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

		require.EqualError(t, err, apiError.StudyStillBeingRetrieved)
		require.Empty(t, fixture.dispatchCalls)
	})
}

// Ruling 3(d): a run on a finished upload of the tenant is unchanged. The
// gate is told the upload stands alone, and the run starts at once.
func TestAViewerRunOnAFinishedUploadStartsAtOnce(t *testing.T) {
	fixture, orthanc := gatedViewerRunFixture(t, orthancAPITypes.StudyStoredFacts{
		LocalSeries: 1, LocalInstances: 4, Fingerprint: "1/4/x", Upload: orthancAPITypes.UploadFinished,
	})

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	<-fixture.dispatchCalls
	require.True(t, orthanc.lastQuery().UploadStandsAlone)
}

func TestAViewerRunOnAnExamThatIsNotStoredKeepsItsCode(t *testing.T) {
	fixture, _ := gatedViewerRunFixture(t, nothingStored)

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.EqualError(t, err, apiError.StudyNotAvailableLocally)
}

// The re-dispatch of an execution that was never sent goes through the gate
// (review blocker 3): a retrieved candidate is not enough.
func TestAnOrphanedExecutionIsNotSentAgainOnAnExamThatIsNotComplete(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	examSightings.forgetAll()
	defer examSightings.forgetAll()
	fixture := newRecoveryFixture(t)
	orthanc := &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{partExam}}
	fixture.service.OrthancCommandServiceInterface = orthanc

	require.Zero(t, fixture.cycle(t))
	require.Empty(t, fixture.dispatched)

	// The exam is whole now: the next pass sends it.
	orthanc.mu.Lock()
	orthanc.facts = []orthancAPITypes.StudyStoredFacts{wholeExam}
	orthanc.mu.Unlock()
	require.Equal(t, 1, fixture.cycle(t))
	<-fixture.dispatched
	close(fixture.release)
	require.Eventually(t, func() bool { return !liveStudyServiceDispatches.isLive(fixture.key) }, 5*time.Second, time.Millisecond)
}

// A direct prediction reads the stored images: it is refused on series that
// are not complete.
func TestADirectPredictionIsRefusedOnSeriesThatAreNotComplete(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	examSightings.forgetAll()
	defer examSightings.forgetAll()
	orthanc := &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{
		storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.MovesActive = true, true }),
	}}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &retrievedSeriesQueryRepository{},
		OrthancCommandServiceInterface:    orthanc,
		TenantStudies:                     retrievedTenantStudies{"tenant-a": {"1.2.3"}},
	}

	_, _, err := service.GenerateInferenceModelPredictRequest(context.Background(), "tenant-a", "container-a", serviceTypes.PredictInferenceModel{
		StudyInstanceUID: "1.2.3", SeriesInstanceUIDs: []string{"1.2.3.1"},
	})

	require.EqualError(t, err, apiError.StudyStillBeingRetrieved)
	require.Equal(t, []string{"1.2.3.1"}, orthanc.lastQuery().SeriesInstanceUIDs)
}

// --- the switch ---

// Gate off, the decisions are those made before the gate: any stored image
// counts as retrieved, and the store is asked the way it was.
func TestWithTheGateOffAStoredImageCountsAsRetrieved(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusStable, partExam)
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	fixture.service.OrthancAPIInterface = &manualReprocessOrthancAPI{local: true}

	fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.stored())

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	fixture.requireModelsStarted()
	require.Empty(t, fixture.orthanc.queries, "the gate's facts are not read with the gate off")
}
