package service

import (
	orthancEntity "api-pacs/module/orthanc/domain/entity"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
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
		Stable: true,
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
		facts.Missing, facts.LocalSeries, facts.LocalInstances = 2, 1, 10
	})
	// Whole, its last image stored a moment ago: the store does not call it stable yet.
	freshExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.Stable = false })
	// Stored a moment ago, with a series the PACS gives no count for: only
	// the store coming to rest can tell that it is whole.
	arrivingExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.Uncounted, facts.Stable = 1, false })
	// One series announced with ten images holds nine, and nothing moves.
	shortExam = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalInstances = 1, 29
		facts.IncompleteAnnounced, facts.IncompleteStored = 10, 9
	})
	nothingStored = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalSeries, facts.LocalInstances, facts.Stable = 3, 0, 0, false
	})
	// The PACS lists the exam and announces no image for any series of it.
	emptyExam = orthancAPITypes.StudyStoredFacts{PACSSource: true, AnnouncedSeries: 2}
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
	// No candidate of an earlier test is still "left waiting".
	retrievalNotBefore.Clear()
	t.Cleanup(retrievalNotBefore.Clear)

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
		"a series short, and the PACS lists no image of it that is not stored": {
			facts:    storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing, f.ShortVerified = 1, true }),
			complete: true, notVerifiable: true,
		},
		"a series short while a move is under way": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing, f.MovesActive = 1, true }),
			reason: examMoveUnderWay, waits: true,
		},
		"whole but a move is under way": {
			facts: storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }), reason: examMoveUnderWay, waits: true,
		},
		// Third review, blocker 1: counts prove the exam complete at once.
		"whole, its last image stored a moment ago": {facts: freshExam, complete: true},
		"a series short, the PACS lists no image that is not stored, stored a moment ago": {
			facts:    storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing, f.ShortVerified, f.Stable = 1, true, false }),
			complete: true, notVerifiable: true,
		},
		// Third review, major 6.
		"a picked series that is not stored, on a finished upload": {
			facts: orthancAPITypes.StudyStoredFacts{
				Picked: true, Series: 1, Missing: 1, LocalSeries: 1, LocalInstances: 4, Stable: true, Upload: orthancAPITypes.UploadFinished,
			},
			reason: examImagesMissing,
		},
		"a picked series that is not stored, on an exam no PACS lists": {
			facts:  orthancAPITypes.StudyStoredFacts{Picked: true, Series: 1, Missing: 1, LocalSeries: 1, LocalInstances: 4, Stable: true},
			reason: examImagesMissing,
		},
		"picked series of an exam no PACS lists, all stored, at rest": {
			facts:    orthancAPITypes.StudyStoredFacts{Picked: true, LocalSeries: 2, LocalInstances: 8, Stable: true},
			complete: true, notVerifiable: true,
		},
		"an upload of the exam is receiving images or being deleted": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Upload = orthancAPITypes.UploadUnderWay }),
			reason: examUploadUnderWay, waits: true,
		},
		"a finished upload of the tenant that no PACS lists, stored a moment ago": {
			facts:    orthancAPITypes.StudyStoredFacts{LocalSeries: 1, LocalInstances: 4, Upload: orthancAPITypes.UploadFinished},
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
				LocalSeries: 1, LocalInstances: 4, Stable: true, Upload: orthancAPITypes.UploadFinished, SourceUnanswered: true,
			},
			reason: examCannotVerify, waits: true,
		},
		"no PACS can answer": {
			facts:  orthancAPITypes.StudyStoredFacts{LocalSeries: 3, LocalInstances: 30, Stable: true, SourceUnanswered: true},
			reason: examCannotVerify, waits: true,
		},
		"no PACS lists the exam, at rest": {
			facts:    orthancAPITypes.StudyStoredFacts{LocalSeries: 3, LocalInstances: 30, Stable: true},
			complete: true, notVerifiable: true,
		},
		"no PACS lists the exam, not at rest": {
			facts:  orthancAPITypes.StudyStoredFacts{LocalSeries: 3, LocalInstances: 30},
			reason: examStillArriving, waits: true,
		},
		// Second review, major 6: the store's own word is enough, at the
		// first question, in any process.
		"a stored series without an announced count, at rest": {
			facts:    storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 1 }),
			complete: true, notVerifiable: true,
		},
		"a stored series without an announced count, not at rest": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted, f.Stable = 1, false }),
			reason: examStillArriving, waits: true,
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
		"a picked series short, and the PACS lists no image of it that is not stored": {
			facts:    storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.Missing, f.ShortVerified = true, 1, true }),
			complete: true, notVerifiable: true,
		},
		"a picked series being moved": {
			facts:  storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.MovesActive = true, true }),
			reason: examMoveUnderWay, waits: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			decision := decideExamCompleteness(tc.facts)
			require.Equal(t, tc.complete, decision.Complete)
			require.Equal(t, tc.reason, decision.Reason)
			require.Equal(t, tc.waits, decision.waits())
			require.Equal(t, tc.notVerifiable, decision.NotVerifiable)
		})
	}
}

func TestGateSettings(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "")
	t.Setenv("ORTHANC_BACKGROUND_MOVE_SLOTS", "")
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "")
	require.True(t, examCompleteGateEnabled(), "the gate is on unless switched off")
	require.Equal(t, defaultRetrievalWorkers, retrievalWorkers())
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "0")
	require.Equal(t, defaultRetrievalWorkers, retrievalWorkers())
	// Second review, blocker 2: never more exams at once than the background
	// move slots can serve.
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "40")
	require.Equal(t, 3, retrievalWorkers(), "three slots by default")
	t.Setenv("ORTHANC_BACKGROUND_MOVE_SLOTS", "12")
	require.Equal(t, maxRetrievalWorkers, retrievalWorkers())
	t.Setenv("ORTHANC_BACKGROUND_MOVE_SLOTS", "1")
	require.Equal(t, 1, retrievalWorkers())
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	t.Setenv("ORTHANC_BACKGROUND_MOVE_SLOTS", "12")
	require.False(t, examCompleteGateEnabled())
	require.Equal(t, 1, retrievalWorkers(), "gate off: one worker, as before the gate, whatever is set")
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

// Third review, blocker 1: an exam whose every announced series holds its
// announced count is complete the moment its last image is stored. Nobody
// waits for the store to call it stable (a minute by default).
func TestACompleteExamStoredAMomentAgoStartsItsModelsAtOnce(t *testing.T) {
	t.Run("on the pass that retrieved it", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		fixture.orthanc.afterRetrieve = &freshExam

		fixture.workerPass()

		require.Equal(t, 1, fixture.orthanc.retrieved())
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
		fixture.requireModelsStarted()
	})

	t.Run("a run asked from the viewer right after the exam was retrieved there", func(t *testing.T) {
		fixture, _ := gatedViewerRunFixture(t, freshExam)

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		<-fixture.dispatchCalls
	})
}

// Third review, minors: what a queued candidate waits for is on its record,
// and is not an error; an exam closed as empty is followed again once the
// PACS announces images for it.
func TestWhatAQueuedCandidateWaitsForIsRecordedWithoutAnError(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam)

	fixture.workerPass()

	waiting := fixture.stored()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, waiting.Status)
	require.Equal(t, "waiting_still_arriving", *waiting.LastRetrievalState)
	require.Nil(t, waiting.LastRetrievalError)
}

func TestAnExamClosedAsEmptyIsFollowedAgainWhenImagesAreAnnounced(t *testing.T) {
	emptyState, failedState, images, none := entity.InferenceIngestionCandidateRetrievalStateEmptyExam, "failure", 12, 0
	closed := entity.InferenceIngestionCandidate{Status: entity.InferenceIngestionCandidateStatusFailed, LastRetrievalState: &emptyState}
	failed := entity.InferenceIngestionCandidate{Status: entity.InferenceIngestionCandidateStatusFailed, LastRetrievalState: &failedState}

	require.True(t, emptyExamGotImages(closed, nil, &images))
	require.False(t, emptyExamGotImages(closed, &images, &none))
	require.False(t, emptyExamGotImages(closed, nil, nil))
	require.True(t, emptyExamGotImages(closed, &images, nil), "a PACS that gives no image count for its exams")
	require.False(t, emptyExamGotImages(closed, &none, nil))
	require.False(t, emptyExamGotImages(failed, nil, &images), "a failed retrieval is not started again by the runner")

	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	require.False(t, emptyExamGotImages(closed, nil, &images))
}

// The setting of the retrieval workers is read in one place.
func TestTheRetrievalWorkersSettingIsReadInOnePlace(t *testing.T) {
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "")
	require.Zero(t, configuredRetrievalWorkers())
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "3")
	require.Equal(t, 3, configuredRetrievalWorkers())
	t.Setenv("ORTHANC_BACKGROUND_MOVE_SLOTS", "8")
	require.Equal(t, 3, retrievalWorkers())
}

// The worker never waits in place for an exam to come to rest: it leaves the
// candidate queued and returns at once (review blocker 4). After the moves
// the exam is whole but not at rest: no model starts on this pass, the
// candidate is queued again without its finished moves, and the next pass
// starts the models.
func TestTheWorkerYieldsInsteadOfWaitingForAnExamToComeToRest(t *testing.T) {
	t.Run("an exam that is still arriving", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam)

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
		fixture.orthanc.afterRetrieve = &arrivingExam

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

// A series announced with ten images holds the nine the PACS really has, and
// the PACS, asked image by image, lists no other: the exam is accepted at
// once, by any path and in any process, and recorded as not verifiable.
func TestAnInflatedAnnouncedCountIsAcceptedWhenThePACSListsNoOtherImage(t *testing.T) {
	inflated := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
		f.Missing, f.LocalInstances, f.ShortVerified = 1, 29, true
	})
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, inflated)

	fixture.workerPass()

	require.Zero(t, fixture.orthanc.retrieved())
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

// Images are missing and the PACS does not show otherwise. Retrievals that
// end well and bring nothing never make the exam complete: it is retrieved
// again on each pass, the time it has been queued keeps running, and it
// fails once it has waited long enough.
func TestAnExamThatStaysShortIsNeverRunAndFailsInTheEnd(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, shortExam)
	queuedAt := *fixture.stored().RetrievalQueuedAt

	for pass := 1; pass <= 5; pass++ {
		fixture.workerPass()
		require.Equal(t, pass, fixture.orthanc.retrieved())
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "pass %d", pass)
		require.Empty(t, fixture.stored().OrthancJobIDs, "the finished moves are not read again")
		require.Equal(t, queuedAt, *fixture.stored().RetrievalQueuedAt, "a retrieval does not start the wait over")
	}
	fixture.requireNoModelStarted()

	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "1")
	candidate := fixture.stored()
	long := time.Now().Add(-2 * time.Minute)
	candidate.RetrievalQueuedAt = &long
	fixture.state.candidates[candidate.ID] = candidate
	fixture.workerPass()
	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
	// Fourth review: closed with the counts, and nothing else, for whoever
	// reads the list of failed retrievals.
	require.Equal(t, "Series incomplete on the PACS: announced 10 images, stored 9. Run the models on picked series if these are enough.",
		*fixture.stored().LastRetrievalError)
	fixture.requireNoModelStarted()
}

// Fourth review, major 3: with the gate off no candidate is closed as an
// empty exam, whatever its PACS announces: it is retrieved, as before.
func TestWithTheGateOffAnExamAnnouncedWithNoImageIsRetrievedAsBefore(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusStable, orthancAPITypes.StudyStoredFacts{})
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	fixture.service.OrthancAPIInterface = &manualReprocessOrthancAPI{local: false}
	zero := 0
	candidate := fixture.stored()
	candidate.InstanceCount, candidate.SeriesCount = &zero, &zero
	fixture.state.candidates[candidate.ID] = candidate

	fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.stored())

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	require.False(t, candidateExamIsEmpty(examDecision{Reason: examEmpty}, orthancAPITypes.StudyStoredFacts{}, examQuery{sources: []string{"pacs"}}, fixture.stored()))
}

// Second review, blocker 3. One image of twenty is stored. The mover asks
// the PACS for the images of the series, gets no list, moves nothing and
// says "nothing to move". That proves nothing: no model starts.
func TestTheMoverFindingNothingToMoveDoesNotMakeAShortExamComplete(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, shortExam)
	fixture.orthanc.retrieveErr = errors.New(apiError.DuplicateRecord)

	for pass := 0; pass < 4; pass++ {
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	}
	fixture.requireNoModelStarted()
}

// Review major 8: the record that completeness was not verifiable is kept
// next to the jobs of the retrieval, not overwritten by them.
func TestTheNotVerifiableRecordIsKeptWithTheJobsOfTheRetrieval(t *testing.T) {
	uncounted := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 3 })
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
	fixture.orthanc.afterRetrieve = &uncounted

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

// A stored series without an announced count: the exam runs as soon as the
// store calls it stable, on the first pass, and not before.
func TestASeriesWithoutACountRunsOnceTheStoreCallsTheExamStable(t *testing.T) {
	arriving := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted, f.Stable = 3, false })
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, arriving)

	fixture.workerPass()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
	require.Zero(t, fixture.orthanc.retrieved())

	fixture.orthanc.mu.Lock()
	fixture.orthanc.facts = []orthancAPITypes.StudyStoredFacts{storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 3 })}
	fixture.orthanc.mu.Unlock()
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

// Second review, major 8. The usual empty exam: the PACS announced it with
// no image and lists no series of it at all.
func TestAnExamAnnouncedWithNoImageAndNoSeriesIsClosedAsEmpty(t *testing.T) {
	noSeries := orthancAPITypes.StudyStoredFacts{}
	zero, some := 0, 12
	for name, tc := range map[string]struct {
		instances *int
		facts     orthancAPITypes.StudyStoredFacts
		empty     bool
	}{
		"announced with no image, no series listed": {instances: &zero, facts: noSeries, empty: true},
		"announced with images: it is retrieved":    {instances: &some, facts: noSeries},
		"no count announced: it is retrieved":       {facts: noSeries},
		"the PACS could not answer: not judged":     {instances: &zero, facts: orthancAPITypes.StudyStoredFacts{SourceUnanswered: true}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusStable, tc.facts)
			candidate := fixture.stored()
			candidate.InstanceCount = tc.instances
			fixture.state.candidates[candidate.ID] = candidate

			fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.stored())

			if !tc.empty {
				require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
				return
			}
			require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
			require.Equal(t, "empty_exam", *fixture.stored().LastRetrievalState)
			require.Zero(t, fixture.orthanc.retrieved())
		})
	}

	t.Run("at the retrieval worker", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, noSeries)
		candidate := fixture.stored()
		candidate.SeriesCount = &zero
		fixture.state.candidates[candidate.ID] = candidate

		fixture.workerPass()

		require.Equal(t, "empty_exam", *fixture.stored().LastRetrievalState)
		require.Zero(t, fixture.orthanc.retrieved())
	})
}

// Second review, blocker 2. A move that waits for a slot is not being
// transferred: the candidate is not failed for it. It stays queued with its
// moves, and the transfer has its full time once it starts.
func TestAMoveWaitingForASlotIsNotARetrievalTimeout(t *testing.T) {
	shortTimeouts := func(t *testing.T) {
		timeout, poll := inferenceIngestionRetrievalTimeout, inferenceIngestionRetrievalPollInterval
		inferenceIngestionRetrievalTimeout, inferenceIngestionRetrievalPollInterval = 150*time.Millisecond, 10*time.Millisecond
		t.Cleanup(func() { inferenceIngestionRetrievalTimeout, inferenceIngestionRetrievalPollInterval = timeout, poll })
	}
	jobsIn := func(states ...orthancAPITypes.JobStatus) *manualRetrievalOrthancQuery {
		query := &manualRetrievalOrthancQuery{}
		for index, state := range states {
			query.jobs = append(query.jobs, orthancAPITypes.GetJobResponse{ID: fmt.Sprintf("move-%d", index), State: string(state)})
		}
		return query
	}

	t.Run("still waiting for a slot when the time is up: left queued with its moves", func(t *testing.T) {
		shortTimeouts(t)
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		fixture.service.OrthancQueryServiceInterface = jobsIn(orthancAPITypes.JobSuccess, orthancAPITypes.JobPending)

		fixture.workerPass()

		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
		require.Equal(t, []string{"move-1"}, []string(fixture.stored().OrthancJobIDs), "its moves are read again on the next pass")

		// Next pass: the moves ended, the exam is whole.
		fixture.service.OrthancQueryServiceInterface = jobsIn(orthancAPITypes.JobSuccess)
		fixture.orthanc.mu.Lock()
		fixture.orthanc.facts = []orthancAPITypes.StudyStoredFacts{wholeExam}
		fixture.orthanc.mu.Unlock()
		fixture.workerPass()
		require.Equal(t, 1, fixture.orthanc.retrieved(), "nothing is retrieved twice")
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
		fixture.requireModelsStarted()
	})

	t.Run("a transfer that runs past its time is a timeout, as before", func(t *testing.T) {
		shortTimeouts(t)
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		running := jobsIn(orthancAPITypes.JobRunning)
		// The time Orthanc counts for the transfer, in seconds.
		running.jobs[0].EffectiveRuntime = 2 * inferenceIngestionRetrievalTimeout.Seconds()
		fixture.service.OrthancQueryServiceInterface = running

		fixture.workerPass()

		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
		require.Equal(t, "timeout", *fixture.stored().LastRetrievalState)
	})

	// Second review of the gate alone, major 2: the worker looks at a
	// transfer once, then leaves the exam queued with its moves.
	t.Run("a transfer under way within its time: left queued, the worker goes on", func(t *testing.T) {
		shortTimeouts(t)
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		running := jobsIn(orthancAPITypes.JobRunning)
		fixture.service.OrthancQueryServiceInterface = running

		started := time.Now()
		fixture.workerPass()

		require.Less(t, time.Since(started), 120*time.Millisecond, "the worker stayed with the exam")
		require.Equal(t, 1, running.calls, "the transfer is looked at once: the worker does not follow it")
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
		require.Equal(t, []string{"move-1"}, []string(fixture.stored().OrthancJobIDs))
		require.Equal(t, "waiting_move_under_way", *fixture.stored().LastRetrievalState)
	})

	t.Run("moves that all wait for a slot: left at once", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		pending := jobsIn(orthancAPITypes.JobPending, orthancAPITypes.JobPending)
		fixture.service.OrthancQueryServiceInterface = pending

		started := time.Now()
		fixture.workerPass()

		require.Less(t, time.Since(started), time.Second)
		require.Equal(t, 1, pending.calls)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	})

	t.Run("gate off: waiting for a slot counts, as before the gate", func(t *testing.T) {
		shortTimeouts(t)
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
		fixture.service.OrthancAPIInterface = &manualReprocessOrthancAPI{}
		fixture.service.OrthancQueryServiceInterface = jobsIn(orthancAPITypes.JobPending)

		fixture.workerPass()

		require.Equal(t, "timeout", *fixture.stored().LastRetrievalState)
	})
}

// Second review, major 7. The viewer is running a model of the exam when its
// automatic run would start: the plan is refused where executions are
// created, the candidate goes back to the queue, and nothing is sent twice.
func TestAnAutomaticRunWaitsForAViewerRunOfTheSameModel(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	queuedAt := time.Now().Add(-30 * time.Minute)
	waiting := fixture.stored()
	waiting.RetrievalQueuedAt, waiting.OrthancJobIDs = &queuedAt, []string{"move-of-the-exam"}
	fixture.state.candidates[waiting.ID] = waiting
	fixture.state.viewerRunsModel = map[string]bool{fixture.job.ModelName: true}

	fixture.workerPass()

	// Third review, major 5: refused under the study's lock before the
	// candidate changes: it is not marked retrieved (nothing to strand), and
	// it keeps its queue time and its moves.
	kept := fixture.stored()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, kept.Status)
	require.Equal(t, queuedAt, *kept.RetrievalQueuedAt, "the longest wait is not started again")
	require.Equal(t, []string{"move-of-the-exam"}, []string(kept.OrthancJobIDs))
	require.Empty(t, fixture.state.claimed)
	fixture.requireNoModelStarted()

	// The viewer run ended: the next pass claims the execution and sends it.
	fixture.state.viewerRunsModel = nil
	fixture.workerPass()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	require.Equal(t, []string{fixture.job.ModelName}, fixture.state.claimed)
	fixture.requireModelsStarted()
}

// Third review, major 5: the execution of a run that already exists (another
// model of the exam created it) is claimed too, not only a new plan.
func TestAnExecutionOfAnExistingAutomaticRunIsClaimedBeforeItIsSent(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	_, err := fixture.service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: fixture.candidate.TenantID, StudyInstanceUID: fixture.candidate.StudyInstanceUID,
	})
	require.NoError(t, err)
	fixture.state.viewerRunsModel = map[string]bool{fixture.job.ModelName: true}

	fixture.workerPass()

	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
}

// Fourth review, major 2. An execution is claimed in one statement where
// executions are stored: of all the paths that may send it at the same
// moment, one does. The claim is completed by the dispatch, and given back
// on every path that sends nothing.
func TestAnExecutionIsSentOnceWhateverAsksForIt(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	candidate := fixture.stored() // every asker read the candidate before any claim
	complete := localRetrievalResult(examDecision{Complete: true}, nil, nil)

	require.NoError(t, fixture.service.startCompleteCandidate(context.Background(), fixture.job, candidate, complete))
	fixture.requireModelsStarted()
	require.Eventually(t, func() bool {
		fixture.state.claimMu.Lock()
		defer fixture.state.claimMu.Unlock()
		return len(fixture.state.sentClaims) == 1
	}, 2*time.Second, time.Millisecond, "the dispatch completes its claim")

	// The others still hold the candidate as it was before the claim.
	for range 3 {
		require.NoError(t, fixture.service.startCompleteCandidate(context.Background(), fixture.job, candidate, complete))
	}
	fixture.requireNoModelStarted()
	require.Equal(t, []string{fixture.job.ModelName}, fixture.state.claimed)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
}

func TestAClaimIsGivenBackWhenNothingIsSent(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	fixture.state.failMarkRetrieved = errors.New(apiError.DatabaseError)

	require.Error(t, fixture.service.startCompleteCandidate(context.Background(), fixture.job, fixture.stored(), localRetrievalResult(examDecision{Complete: true}, nil, nil)))

	fixture.requireNoModelStarted()
	require.Empty(t, fixture.state.claims, "the claim does not keep the execution from the next pass")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)

	// The next pass claims it again and sends it.
	fixture.state.failMarkRetrieved = nil
	fixture.workerPass()
	fixture.requireModelsStarted()
}

// First review of the gate alone, major 2. The process stops between the
// claim of an execution and the marking of its candidate as retrieved. The
// candidate must stay queued while the claim is neither sent nor given
// back: marked retrieved, nobody would send the execution of a manual run
// again. A new process does not take the claim over because it is new (the
// claim may be the live dispatch of a process that still runs, second
// review, major 1): only once the claim's lifetime has passed. Then the
// execution is sent, for a manual run (one exam or a batch: the same call
// per exam) and for an automatic one.
func TestAStopBetweenTheClaimAndTheRetrievedMarkLeavesNothingStranded(t *testing.T) {
	// The claim the stopped process left: taken, never sent, never given back.
	leaveClaim := func(fixture *gateFixture, runID string) string {
		key := runID + "/" + fixture.candidate.ID + "/" + fixture.job.ModelName
		fixture.state.claimMu.Lock()
		fixture.state.claims = map[string]repositoryTypes.ClaimExecutionForDispatch{key: {ProcessingRunID: runID, Token: "of the stopped process"}}
		fixture.state.claimMu.Unlock()
		return key
	}
	check := func(t *testing.T, fixture *gateFixture, runID string) {
		key := leaveClaim(fixture, runID)

		// While the claim lives it may be a dispatch under way, in this
		// process or in another: every pass leaves it alone.
		for pass := 0; pass < 2; pass++ {
			retrievalNotBefore.Clear()
			fixture.workerPass()
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status,
				"marked retrieved, the execution would never be sent")
			fixture.requireNoModelStarted()
		}

		// Its lifetime passed.
		fixture.state.claimMu.Lock()
		fixture.state.claimExpired = map[string]bool{key: true}
		fixture.state.claimMu.Unlock()
		retrievalNotBefore.Clear()
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
		select {
		case sent := <-fixture.dispatched:
			require.Equal(t, runID, trimmedPointerValue(sent.ProcessingRunID), "the execution of the run that waited is sent")
		case <-time.After(2 * time.Second):
			t.Fatal("the execution was never sent")
		}
	}

	for _, name := range []string{"manual reprocess", "batch reprocess"} {
		t.Run(name, func(t *testing.T) {
			fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrieved, partExam)
			result, err := fixture.reprocess()
			require.NoError(t, err)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
			fixture.orthanc.mu.Lock()
			fixture.orthanc.facts = []orthancAPITypes.StudyStoredFacts{wholeExam}
			fixture.orthanc.mu.Unlock()

			check(t, fixture, result.Run.ID)
		})
	}
	t.Run("automatic run", func(t *testing.T) {
		fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
		plan, err := fixture.service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
			TenantID: fixture.candidate.TenantID, StudyInstanceUID: fixture.candidate.StudyInstanceUID,
		})
		require.NoError(t, err)

		check(t, fixture, plan.Run.ID)
	})
}

// A viewer run that started before the automatic one: no automatic run is
// created to wait behind it, so the work list keeps showing the viewer's.
func TestNoAutomaticRunIsCreatedWhileTheViewerRunsTheModel(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	fixture.state.viewerRunsModel = map[string]bool{fixture.job.ModelName: true}
	fixture.state.viewerRunsModelBeforePlan = true

	fixture.workerPass()

	require.Empty(t, fixture.state.runs, "no automatic run waits behind the viewer's")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
	fixture.requireNoModelStarted()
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
	return arrivingExam, nil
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
			fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam)
			t.Setenv("INGESTION_RETRIEVAL_WORKERS", tc.workers)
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

// slowExam answers for one exam only when released, and at once for the
// others; it records the exams it was asked about.
type slowExam struct {
	orthancApplication.OrthancCommandServiceInterface
	slow    string
	release chan struct{}
	mu      sync.Mutex
	asked   map[string]int
}

func (exam *slowExam) StudyStoredFacts(_ context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	exam.mu.Lock()
	exam.asked[data.StudyInstanceUID]++
	exam.mu.Unlock()
	if data.StudyInstanceUID == exam.slow {
		<-exam.release
	}
	return arrivingExam, nil
}

func (exam *slowExam) askedAbout(study string) int {
	exam.mu.Lock()
	defer exam.mu.Unlock()
	return exam.asked[study]
}

// Third review, minor: an exam that takes long does not hold the pass, and
// the next pass handles the other exams while it is still being handled.
func TestASlowExamDoesNotDelayTheOtherExamsOfTheNextPass(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam)
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "2")
	previous := retrievalPassMaxWait
	retrievalPassMaxWait = 100 * time.Millisecond
	slow, second, third := gateStudy+".1", gateStudy+".2", gateStudy+".3"
	exams := &slowExam{slow: slow, release: make(chan struct{}), asked: map[string]int{}}
	t.Cleanup(func() {
		close(exams.release)
		require.Eventually(t, func() bool { return retrievalStudyLocks.tryLock("probe") }, 5*time.Second, time.Millisecond)
		retrievalStudyLocks.unlock("probe")
		require.Eventually(t, func() bool {
			retrievalWorkerPool.mu.Lock()
			defer retrievalWorkerPool.mu.Unlock()
			return retrievalWorkerPool.busy == 0
		}, 5*time.Second, time.Millisecond)
		retrievalPassMaxWait = previous
	})
	fixture.service.OrthancCommandServiceInterface = exams
	pass := func(studies ...string) time.Duration {
		var queued []entity.InferenceIngestionCandidate
		for _, study := range studies {
			candidate := fixture.candidate
			candidate.ID, candidate.StudyInstanceUID = "candidate-"+study, study
			queued = append(queued, candidate)
		}
		fixture.service.InferenceQueryRepositoryInterface = queuedCandidates{realtimeWorklistE2EState: fixture.state, queued: queued}
		started := time.Now()
		require.NoError(t, fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background()))
		return time.Since(started)
	}

	require.Less(t, pass(slow, second), 3*time.Second, "the pass waited for the slow exam")
	require.Equal(t, 1, exams.askedAbout(second))

	// The slow exam is still with its worker: it is not handled twice, and
	// the other worker takes the new exam.
	require.Less(t, pass(slow, third), 3*time.Second)
	require.Equal(t, 1, exams.askedAbout(third))
	require.Equal(t, 1, exams.askedAbout(slow))
}

// First review of the gate alone, major 1. Two exams whose moves wait for a
// slot are at the head of the queue, with two workers. They must not keep
// the workers: the exam behind them, complete, starts in the same pass, and
// the pass ends at once. Left waiting, they are not at the head of a pass
// asked for a moment later; they are again once their time has come.
func TestExamsWaitingForTheirMovesDoNotHoldTheWorkers(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "2")
	first, second, ready := gateStudy+".1", gateStudy+".2", gateStudy+".3"
	fixture.service.OrthancCommandServiceInterface = examsByStudy{facts: map[string]orthancAPITypes.StudyStoredFacts{first: nothingStored, second: nothingStored, ready: wholeExam}}
	pending := &countedJobs{jobs: []orthancAPITypes.GetJobResponse{
		{ID: "move-1", State: string(orthancAPITypes.JobRunning)}, {ID: "move-2", State: string(orthancAPITypes.JobPending)},
	}}
	fixture.service.OrthancQueryServiceInterface = pending

	var queued []entity.InferenceIngestionCandidate
	for index, study := range []string{first, second, ready} {
		candidate := fixture.candidate
		candidate.ID, candidate.StudyInstanceUID = "candidate-"+study, study
		at := time.Now().Add(time.Duration(index-10) * time.Minute)
		candidate.RetrievalQueuedAt = &at
		if study != ready {
			candidate.OrthancJobIDs = []string{"move-1", "move-2"}
		}
		fixture.state.candidates[candidate.ID] = candidate
		queued = append(queued, candidate)
	}
	// Two workers write the candidates of the test's store at once.
	candidates := &sharedCandidates{realtimeWorklistE2EState: fixture.state, queued: queued}
	fixture.service.InferenceQueryRepositoryInterface = candidates
	fixture.service.InferenceCommandRepositoryInterface = sharedCandidateWrites{sharedCandidates: candidates}

	started := time.Now()
	require.NoError(t, fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background()))

	require.Less(t, time.Since(started), 2*time.Second, "the pass stayed with exams that wait")
	fixture.requireModelsStarted()
	candidates.mu.Lock()
	defer candidates.mu.Unlock()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.state.candidates["candidate-"+ready].Status)
	for _, study := range []string{first, second} {
		waiting := fixture.state.candidates["candidate-"+study]
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, waiting.Status)
		require.Equal(t, []string{"move-1", "move-2"}, []string(waiting.OrthancJobIDs), "its moves are kept")
	}

	// A pass asked for at once does not look at them again.
	asked := pending.calls.Load()
	candidates.mu.Unlock()
	passErr := fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background())
	candidates.mu.Lock()
	require.NoError(t, passErr)
	require.Equal(t, asked, pending.calls.Load(), "the exams left waiting were looked at again before their time")

	// Their time has come: they are looked at again.
	now := time.Now().Add(retrievalLookAgainAfter + time.Second)
	require.Len(t, candidatesReadyForRetrieval(queued[:2], now), 2)
}

// Second review of the gate alone, major 2. Six exams whose transfers are
// slow were left waiting; a new exam, complete, is queued behind them. Two
// workers, and a pass too short for the looks at all six. In the order of
// the queue the pass would end before the new exam, pass after pass. The
// new exam is taken first and starts within the pass.
func TestANewExamIsNotKeptWaitingBySlowOlderExams(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
	t.Setenv("INGESTION_RETRIEVAL_WORKERS", "2")
	lookAgain, passWait := retrievalLookAgainAfter, retrievalPassMaxWait
	retrievalLookAgainAfter = time.Millisecond
	t.Cleanup(func() { retrievalLookAgainAfter, retrievalPassMaxWait = lookAgain, passWait })

	facts := map[string]orthancAPITypes.StudyStoredFacts{}
	var queued []entity.InferenceIngestionCandidate
	queue := func(study string, minutesAgo int, moves ...string) {
		candidate := fixture.candidate
		candidate.ID, candidate.StudyInstanceUID = "candidate-"+study, study
		at := time.Now().Add(-time.Duration(minutesAgo) * time.Minute)
		candidate.RetrievalQueuedAt, candidate.OrthancJobIDs = &at, moves
		fixture.state.candidates[candidate.ID] = candidate
		queued = append(queued, candidate)
	}
	for index := 0; index < 6; index++ {
		study := gateStudy + ".slow." + strconv.Itoa(index)
		facts[study] = nothingStored
		queue(study, 60-index, "move-1")
	}
	fixture.service.OrthancCommandServiceInterface = examsByStudy{facts: facts}
	// Each look at a transfer takes a while (Orthanc is busy).
	slow := &countedJobs{delay: 60 * time.Millisecond, jobs: []orthancAPITypes.GetJobResponse{{ID: "move-1", State: string(orthancAPITypes.JobRunning)}}}
	fixture.service.OrthancQueryServiceInterface = slow
	candidates := &sharedCandidates{realtimeWorklistE2EState: fixture.state, queued: queued}
	fixture.service.InferenceQueryRepositoryInterface = candidates
	fixture.service.InferenceCommandRepositoryInterface = sharedCandidateWrites{sharedCandidates: candidates}

	// A first pass, long enough, leaves the six waiting.
	retrievalPassMaxWait = 5 * time.Second
	require.NoError(t, fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background()))
	require.EqualValues(t, 6, slow.calls.Load())
	fixture.requireNoModelStarted()

	// The new exam arrives, the last of the queue. The pass has time for
	// two rounds of looks, not for the three the six exams take.
	fresh := gateStudy + ".new"
	candidates.mu.Lock()
	facts[fresh] = wholeExam
	queue(fresh, 0)
	candidates.queued = queued
	candidates.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	retrievalPassMaxWait = 150 * time.Millisecond

	require.NoError(t, fixture.service.ExecuteInferenceIngestionRetrievalWorker(context.Background()))

	fixture.requireModelsStarted()
	candidates.mu.Lock()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.state.candidates["candidate-"+fresh].Status,
		"the new exam waited behind the slow ones")
	candidates.mu.Unlock()
	// The workers that still look at slow exams end before the test does.
	require.Eventually(t, func() bool {
		retrievalWorkerPool.mu.Lock()
		defer retrievalWorkerPool.mu.Unlock()
		return retrievalWorkerPool.busy == 0
	}, 2*time.Second, 10*time.Millisecond)
}

// The order of a pass: the candidates never left waiting first, in the
// order of the queue; then those left waiting, the one left longest ago
// first; not those whose time has not come.
func TestAPassTakesTheExamsNotLookedAtSinceFirst(t *testing.T) {
	retrievalNotBefore.Clear()
	t.Cleanup(retrievalNotBefore.Clear)
	now := time.Now()
	queue := []entity.InferenceIngestionCandidate{{ID: "left-last"}, {ID: "left-first"}, {ID: "not-due"}, {ID: "new-1"}, {ID: "new-2"}}
	retrievalNotBefore.Store("left-last", now.Add(-time.Second))
	retrievalNotBefore.Store("left-first", now.Add(-time.Minute))
	retrievalNotBefore.Store("not-due", now.Add(time.Second))
	retrievalNotBefore.Store("gone", now.Add(-time.Hour))

	var order []string
	for _, candidate := range candidatesReadyForRetrieval(queue, now) {
		order = append(order, candidate.ID)
	}

	require.Equal(t, []string{"new-1", "new-2", "left-first", "left-last"}, order)
	_, kept := retrievalNotBefore.Load("gone")
	require.False(t, kept, "a candidate that left the queue holds nothing")
}

// sharedCandidates is the test's store read and written by several workers
// at once: the candidates are behind one lock.
type sharedCandidates struct {
	*realtimeWorklistE2EState
	mu     sync.Mutex
	queued []entity.InferenceIngestionCandidate
}

func (state *sharedCandidates) ListCandidatesQueuedForRetrieval() ([]entity.InferenceIngestionCandidate, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	var queued []entity.InferenceIngestionCandidate
	for _, candidate := range state.queued {
		if stored := state.candidates[candidate.ID]; stored.Status == entity.InferenceIngestionCandidateStatusRetrievalQueued {
			queued = append(queued, stored)
		}
	}
	return queued, nil
}

func (state *sharedCandidates) ListInferenceIngestionCandidates(data repositoryTypes.ListInferenceIngestionCandidates) ([]entity.InferenceIngestionCandidate, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.realtimeWorklistE2EState.ListInferenceIngestionCandidates(data)
}

func (state *sharedCandidates) SelectInferenceIngestionCandidateByID(id string) (entity.InferenceIngestionCandidate, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.realtimeWorklistE2EState.SelectInferenceIngestionCandidateByID(id)
}

type sharedCandidateWrites struct{ *sharedCandidates }

func (state sharedCandidateWrites) UpdateCandidateRetrievalState(data repositoryTypes.UpdateCandidateRetrievalState) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.realtimeWorklistE2EState.UpdateCandidateRetrievalState(data)
}

func (state sharedCandidateWrites) MarkCandidateRetrievedWithContext(data repositoryTypes.UpdateCandidateRetrievalState) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.realtimeWorklistE2EState.MarkCandidateRetrievedWithContext(data)
}

// countedJobs answers the same moves to every worker, and counts the asks.
type countedJobs struct {
	orthancApplication.OrthancQueryServiceInterface
	jobs  []orthancAPITypes.GetJobResponse
	calls atomic.Int32
	delay time.Duration
}

func (query *countedJobs) GetJobsInfo(context.Context, []string) ([]orthancAPITypes.GetJobResponse, error) {
	query.calls.Add(1)
	time.Sleep(query.delay)
	return query.jobs, nil
}

// examsByStudy answers the stored facts of each exam.
type examsByStudy struct {
	orthancApplication.OrthancCommandServiceInterface
	facts map[string]orthancAPITypes.StudyStoredFacts
}

func (exams examsByStudy) StudyStoredFacts(_ context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	return exams.facts[data.StudyInstanceUID], nil
}

func (examsByStudy) RetrieveModalityStudyBySeries(context.Context, orthancServiceTypes.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error) {
	return nil, errors.New("nothing is retrieved in this test")
}

// --- runs someone asks for ---

func gatedViewerRunFixture(t *testing.T, facts orthancAPITypes.StudyStoredFacts) (*viewerRunFixture, *gateOrthanc) {
	t.Helper()
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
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

// A viewer run that is refused for its exam does not ask the model about
// itself first (which may wake its container).
func TestAViewerRunRefusedForItsExamDoesNotAskTheModel(t *testing.T) {
	fixture, _ := gatedViewerRunFixture(t, partExam)
	// With the switch of runs on a partial exam on, the model is asked for
	// its rule when the exam is stored in part (partial_exam_test.go).
	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).err = errors.New(apiError.InferenceModelUnavailable)

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.EqualError(t, err, apiError.StudyNotCompleteLocally)
}

// Review blocker 3: a run asked from the viewer on an exam that is still
// being retrieved is refused with a code, starts nothing, and leaves the
// automatic candidate as it is.
func TestAViewerRunOnAnExamStillBeingRetrievedIsRefused(t *testing.T) {
	for name, facts := range map[string]orthancAPITypes.StudyStoredFacts{
		"series missing":     partExam,
		"a move under way":   storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }),
		"not at rest":        arrivingExam,
		"the PACS is silent": storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.PACSSource, f.SourceUnanswered = false, true }),
		"an upload under way": storedFacts(func(f *orthancAPITypes.StudyStoredFacts) {
			f.Upload = orthancAPITypes.UploadUnderWay
		}),
	} {
		t.Run(name, func(t *testing.T) {
			fixture, orthanc := gatedViewerRunFixture(t, facts)

			_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

			// One code per cause: a retrieval from the PACS is said only
			// when one is moving (review of the viewer, major 1).
			require.EqualError(t, err, map[string]string{
				"series missing":      apiError.StudyNotCompleteLocally,
				"a move under way":    apiError.StudyStillBeingRetrieved,
				"not at rest":         apiError.StudyNotCompleteLocally,
				"the PACS is silent":  apiError.StudyCannotBeVerified,
				"an upload under way": apiError.StudyStillBeingUploaded,
			}[name])
			require.Equal(t, serviceTypes.ExamRefusalMessage(err.Error()) != "", true)
			require.Equal(t, []string{"PACS"}, orthanc.lastQuery().ModalityIDs, "compared with the PACS of the tenant's ingestion jobs")
			require.Empty(t, fixture.plans)
			require.Empty(t, fixture.quota.reserved)
			require.Empty(t, fixture.command.retrieved, "the automatic candidate was marked retrieved")
			require.Empty(t, fixture.dispatchCalls)
		})
	}
}

// Second review, major 4. A stopped job may name a modality that is gone:
// it is not a source of the tenant's exams, and does not make every run on
// an exam no PACS lists "still being retrieved".
func TestAViewerRunIsNotComparedWithTheModalityOfAStoppedJob(t *testing.T) {
	fixture, orthanc := gatedViewerRunFixture(t, wholeExam)
	fixture.query.jobs = append(fixture.query.jobs,
		entity.InferenceIngestionJob{ID: "old", TenantID: "tenant-a", DICOMModality: "OLD_PACS", Status: entity.InferenceIngestionJobStatusStopped},
		entity.InferenceIngestionJob{ID: "paused", TenantID: "tenant-a", DICOMModality: "PACS_B", Status: entity.InferenceIngestionJobStatusPausedForDeploy},
	)

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	<-fixture.dispatchCalls
	require.Equal(t, []string{"PACS", "PACS_B"}, orthanc.lastQuery().ModalityIDs)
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

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, fixture.dispatchCalls)
	})
}

// Ruling 3(d): a run on a finished upload of the tenant is unchanged. The
// gate is told the upload stands alone, and the run starts at once.
func TestAViewerRunOnAFinishedUploadStartsAtOnce(t *testing.T) {
	fixture, orthanc := gatedViewerRunFixture(t, orthancAPITypes.StudyStoredFacts{
		LocalSeries: 1, LocalInstances: 4, Upload: orthancAPITypes.UploadFinished,
	})

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	<-fixture.dispatchCalls
	require.True(t, orthanc.lastQuery().UploadStandsAlone)
}

// STOW-RS has no last request: an upload is finished once no request was
// accepted for a short time. A run asked right after the last request waits
// that time and starts; one asked between two requests starts nothing.
func TestAViewerRunOnAnUploadWhoseLastRequestJustEnded(t *testing.T) {
	previous := uploadSettlePoll
	uploadSettlePoll = time.Millisecond
	t.Cleanup(func() { uploadSettlePoll = previous })
	upload := func(state orthancAPITypes.StudyUploadState) orthancAPITypes.StudyStoredFacts {
		return orthancAPITypes.StudyStoredFacts{LocalSeries: 1, LocalInstances: 4, Stable: true, Upload: state}
	}
	require.Equal(t, examUploadUnderWay, decideExamCompleteness(upload(orthancAPITypes.UploadSettling)).Reason,
		"not accepted as a copy at rest: a request may follow")

	t.Run("no request follows: the run waits and starts", func(t *testing.T) {
		fixture, orthanc := gatedViewerRunFixture(t, upload(orthancAPITypes.UploadSettling))
		orthanc.facts = append(orthanc.facts, upload(orthancAPITypes.UploadSettling), upload(orthancAPITypes.UploadFinished))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		<-fixture.dispatchCalls
	})

	t.Run("another request follows: nothing starts", func(t *testing.T) {
		fixture, orthanc := gatedViewerRunFixture(t, upload(orthancAPITypes.UploadSettling))
		orthanc.facts = append(orthanc.facts, upload(orthancAPITypes.UploadUnderWay))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyStillBeingUploaded)
		require.Empty(t, fixture.dispatchCalls)
	})

	t.Run("it never settles: refused after the settle time", func(t *testing.T) {
		settle := orthancEntity.UploadSettleAfter
		orthancEntity.UploadSettleAfter = 20 * time.Millisecond
		t.Cleanup(func() { orthancEntity.UploadSettleAfter = settle })
		fixture, _ := gatedViewerRunFixture(t, upload(orthancAPITypes.UploadSettling))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyStillBeingUploaded)
		require.Empty(t, fixture.dispatchCalls)
	})
}

func TestAViewerRunOnAnExamThatIsNotStoredKeepsItsCode(t *testing.T) {
	fixture, _ := gatedViewerRunFixture(t, nothingStored)

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.EqualError(t, err, apiError.StudyNotAvailableLocally)
}

// The re-dispatch of an execution that was never sent goes through the gate
// (review blocker 3): a retrieved candidate is not enough.
// Third review, major 5: an execution that was never sent is claimed like
// any other before the recovery sends it.
func TestAnOrphanedExecutionIsNotSentWhileTheViewerRunsItsModel(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	fixture := newRecoveryFixture(t)
	fixture.service.OrthancCommandServiceInterface = &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{wholeExam}}
	runs := fixture.service.InferenceProcessingRunRepositoryInterface.(*recoveryRunRepository)
	runs.viewerRunsModel = true

	require.Zero(t, fixture.cycle(t))
	require.Empty(t, fixture.dispatched)
	require.False(t, liveStudyServiceDispatches.isLive(fixture.key))

	runs.viewerRunsModel = false
	require.Equal(t, 1, fixture.cycle(t))
	<-fixture.dispatched
	close(fixture.release)
	require.Eventually(t, func() bool { return !liveStudyServiceDispatches.isLive(fixture.key) }, 5*time.Second, time.Millisecond)
}

// Fourth review, major 2: nor while another path holds its claim.
func TestAnOrphanedExecutionClaimedByAnotherPathIsNotSent(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	fixture := newRecoveryFixture(t)
	fixture.service.OrthancCommandServiceInterface = &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{wholeExam}}
	runs := fixture.service.InferenceProcessingRunRepositoryInterface.(*recoveryRunRepository)
	runs.claimedElsewhere = true

	require.Zero(t, fixture.cycle(t))
	require.Empty(t, fixture.dispatched)
	require.False(t, liveStudyServiceDispatches.isLive(fixture.key))

	// The claim ended, or expired: the next pass sends it and ends its own.
	runs.claimedElsewhere = false
	require.Equal(t, 1, fixture.cycle(t))
	<-fixture.dispatched
	close(fixture.release)
	require.Eventually(t, func() bool { return !liveStudyServiceDispatches.isLive(fixture.key) }, 5*time.Second, time.Millisecond)
	require.Len(t, runs.finished, 1)
}

func TestAnOrphanedExecutionIsNotSentAgainOnAnExamThatIsNotComplete(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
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

// Fifth review, major 4. The move of a series the PACS announces with more
// images than it sends fails after its attempts. The candidate fails, no
// model is started, and its error says what is missing, in counts, instead
// of the move's error alone.
func TestAFailedMoveOfAShortSeriesSaysWhatIsMissing(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, shortExam)
	fixture.service.OrthancQueryServiceInterface = &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
		ID: "move-1", State: string(orthancAPITypes.JobFailure), ErrorDetails: "Failure Reported (0xc000)",
	}}}

	fixture.workerPass()

	stored := fixture.stored()
	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, stored.Status)
	require.Contains(t, trimmedPointerValue(stored.LastRetrievalError), "Series incomplete on the PACS: announced 10 images, stored 9")
	fixture.requireNoModelStarted()

	// Said too while other moves of the exam still run; not said for a move
	// that stored nothing of its series (it failed for another reason).
	for name, tc := range map[string]struct {
		change func(*orthancAPITypes.StudyStoredFacts)
		said   bool
	}{
		"other moves still run": {func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }, true},
		"nothing of the series stored": {func(f *orthancAPITypes.StudyStoredFacts) {
			f.IncompleteStored, f.LocalInstances = 0, 20
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			facts := shortExam
			tc.change(&facts)
			fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, facts)
			waiting := fixture.stored()
			waiting.OrthancJobIDs = []string{"move-1"}
			fixture.state.candidates[waiting.ID] = waiting
			fixture.service.OrthancQueryServiceInterface = &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
				ID: "move-1", State: string(orthancAPITypes.JobFailure), ErrorDetails: "Failure Reported (0xc000)",
			}}}

			fixture.workerPass()

			require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.stored().Status)
			failure := trimmedPointerValue(fixture.stored().LastRetrievalError)
			require.Equal(t, tc.said, strings.Contains(failure, "Series incomplete on the PACS: announced 10 images"), failure)
		})
	}
}
