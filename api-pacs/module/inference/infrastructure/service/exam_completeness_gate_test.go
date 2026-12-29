package service

import (
	"context"
	"errors"
	"sync"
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

// gateOrthanc is the PACS and the local store as the gate sees them.
// facts are answered in turn, the last one for good; a retrieval that ends
// well makes the store hold afterRetrieve.
type gateOrthanc struct {
	orthancApplication.OrthancCommandServiceInterface
	mu            sync.Mutex
	facts         []orthancAPITypes.StudyStoredFacts
	factsErr      error
	factsCalls    int
	sources       []string
	retrieves     int
	retrieveErr   error
	afterRetrieve *orthancAPITypes.StudyStoredFacts
	// arriving: the store received an image just before each look.
	arriving bool
}

func (orthanc *gateOrthanc) StudyStoredFacts(_ context.Context, data orthancServiceTypes.RetrieveModalityStudyBySeries) (orthancAPITypes.StudyStoredFacts, error) {
	orthanc.mu.Lock()
	defer orthanc.mu.Unlock()
	orthanc.factsCalls++
	orthanc.sources = append(orthanc.sources, data.ModalityID)
	if orthanc.factsErr != nil {
		return orthancAPITypes.StudyStoredFacts{}, orthanc.factsErr
	}
	facts := orthanc.facts[0]
	if len(orthanc.facts) > 1 {
		orthanc.facts = orthanc.facts[1:]
	}
	if orthanc.arriving {
		facts.LastUpdate = time.Now()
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

// Facts of an exam of three series, as the provider reports them.
func storedFacts(change func(*orthancAPITypes.StudyStoredFacts)) orthancAPITypes.StudyStoredFacts {
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: 3, LocalSeries: 3, LocalInstances: 30,
		LastUpdate: time.Now().Add(-time.Hour),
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
	// The same, while a move of the exam (the viewer's, another candidate's) is under way.
	partExamMoving = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalSeries, facts.LocalInstances, facts.MovesActive = 2, 1, 10, true
	})
	// The PACS announces the series without image counts.
	examUncounted = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.Uncounted = 3 })
	// An upload, or a study pushed here: no PACS has it.
	uploadedExam  = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.PACSSource, facts.Series = false, 0 })
	nothingStored = storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
		facts.Missing, facts.LocalSeries, facts.LocalInstances, facts.LastUpdate = 3, 0, 0, time.Time{}
	})
)

// Every announced series has enough images, the last one stored a moment ago (inbound C-STORE).
func arrivingExam() orthancAPITypes.StudyStoredFacts {
	return storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) { facts.LastUpdate = time.Now() })
}

type gateFixture struct {
	t          *testing.T
	service    *InferenceCommandService
	state      *realtimeWorklistE2EState
	orthanc    *gateOrthanc
	dispatcher *guardedProcessingDispatcher
	dispatched chan serviceTypes.DispatchStudyRequest
	job        entity.InferenceIngestionJob
	candidate  entity.InferenceIngestionCandidate
}

// newGateFixture is one exam with one candidate of a running ingestion job,
// in the given status. gate is the switch.
func newGateFixture(t *testing.T, gate bool, status entity.InferenceIngestionCandidateStatus, facts ...orthancAPITypes.StudyStoredFacts) *gateFixture {
	t.Helper()
	if gate {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	} else {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	}
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "1")
	examRecounts.forget("tenant-a\x00" + gateStudy)
	t.Cleanup(func() { examRecounts.forget("tenant-a\x00" + gateStudy) })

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
	dispatcher := &guardedProcessingDispatcher{
		dispatchCall: dispatched, response: serviceTypes.DispatchStudyResponse{JobID: "study-job-a"},
		echoManualCorrelation: true,
	}
	// The store as the decision made before the gate reads it: an image is stored, or none.
	stored := len(facts) > 0 && facts[0].LocalInstances > 0
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface:         state,
		InferenceCommandRepositoryInterface:       state,
		InferenceProcessingRunRepositoryInterface: state,
		InferenceQuotaManagerInterface:            &recordingInferenceQuotaManager{},
		OrthancAPIInterface:                       &manualReprocessOrthancAPI{local: stored},
		OrthancCommandServiceInterface:            orthanc,
		OrthancQueryServiceInterface: &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
			ID: "move-1", State: string(orthancAPITypes.JobSuccess),
		}}},
		ProcessingDispatcherInterface: dispatcher,
		StudyServiceDispatchSemaphore: make(chan struct{}, 1),
	}
	configureReadyInferenceContainer(service)
	return &gateFixture{
		t: t, service: service, state: state, orthanc: orthanc, dispatcher: dispatcher,
		dispatched: dispatched, job: job, candidate: candidate,
	}
}

func (fixture *gateFixture) status() entity.InferenceIngestionCandidateStatus {
	return fixture.state.candidates[fixture.candidate.ID].Status
}

func (fixture *gateFixture) requireModelsStarted() serviceTypes.DispatchStudyRequest {
	fixture.t.Helper()
	select {
	case request := <-fixture.dispatched:
		return request
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("the models were not started")
		return serviceTypes.DispatchStudyRequest{}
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

// The ingestion runner's shortcut for a candidate that stopped changing on the PACS.
func (fixture *gateFixture) runnerShortcut() {
	fixture.service.finishOrQueueStableCandidate(context.Background(), fixture.job, fixture.state.candidates[fixture.candidate.ID])
}

// One pass of the retrieval worker over the candidate.
func (fixture *gateFixture) workerPass() {
	fixture.t.Helper()
	require.NoError(fixture.t, fixture.service.retrieveQueuedIngestionCandidate(
		context.Background(), fixture.job, fixture.state.candidates[fixture.candidate.ID]))
}

func (fixture *gateFixture) reprocess() (serviceTypes.CreateStudyProcessingRunResult, error) {
	userID := "user-a"
	return fixture.service.CreateManualStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: gateStudy, UserID: &userID,
	})
}

// --- the rule ---

func TestGateRule(t *testing.T) {
	const key = "tenant-a\x00rule"
	now := time.Now()
	window := 20 * time.Second
	old := now.Add(-time.Hour)
	facts := func(change func(*orthancAPITypes.StudyStoredFacts)) orthancAPITypes.StudyStoredFacts {
		value := orthancAPITypes.StudyStoredFacts{PACSSource: true, Series: 3, LocalSeries: 3, LocalInstances: 30, LastUpdate: old}
		if change != nil {
			change(&value)
		}
		return value
	}
	for name, tc := range map[string]struct {
		facts    orthancAPITypes.StudyStoredFacts
		options  examGateOptions
		complete bool
		reason   examIncompleteReason
		waits    bool
	}{
		"every announced series stored, no move, stable": {facts: facts(nil), complete: true},
		"nothing stored": {
			facts:  facts(func(f *orthancAPITypes.StudyStoredFacts) { f.LocalInstances, f.LocalSeries, f.Missing = 0, 0, 3 }),
			reason: examNotStored,
		},
		"a series short of its announced images": {
			facts: facts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing = 1 }), reason: examImagesMissing,
		},
		"a series short while a move is under way": {
			facts:  facts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing, f.MovesActive = 1, true }),
			reason: examMoveUnderWay, waits: true,
		},
		"every series stored but a move is under way": {
			facts: facts(func(f *orthancAPITypes.StudyStoredFacts) { f.MovesActive = true }), reason: examMoveUnderWay, waits: true,
		},
		"an image arrived within the window": {
			facts:  facts(func(f *orthancAPITypes.StudyStoredFacts) { f.LastUpdate = now.Add(-5 * time.Second) }),
			reason: examStillArriving, waits: true,
		},
		"an upload, stable": {
			facts:    facts(func(f *orthancAPITypes.StudyStoredFacts) { f.PACSSource, f.Series = false, 0 }),
			complete: true,
		},
		"an upload whose last image just arrived": {
			facts: facts(func(f *orthancAPITypes.StudyStoredFacts) {
				f.PACSSource, f.Series, f.LastUpdate = false, 0, now.Add(-time.Second)
			}),
			reason: examStillArriving, waits: true,
		},
		"an upload while a move of it is under way": {
			facts: facts(func(f *orthancAPITypes.StudyStoredFacts) {
				f.PACSSource, f.Series, f.MovesActive = false, 0, true
			}),
			reason: examMoveUnderWay, waits: true,
		},
		"no image counts from the PACS: not on the first look": {
			facts: facts(func(f *orthancAPITypes.StudyStoredFacts) { f.Uncounted = 2 }), reason: examAwaitingRecount, waits: true,
		},
		"the mover found nothing missing although the counts differ: not on the first look": {
			facts:   facts(func(f *orthancAPITypes.StudyStoredFacts) { f.Missing = 1 }),
			options: examGateOptions{moverFoundNothingMissing: true}, reason: examAwaitingRecount, waits: true,
		},
	} {
		examRecounts.forget(key)
		decision := decideExamCompleteness(tc.facts, key, now, window, tc.options)
		require.Equal(t, tc.complete, decision.Complete, name)
		require.Equal(t, tc.reason, decision.Reason, name)
		require.Equal(t, tc.waits, decision.waits(), name)
		require.False(t, decision.NotVerifiable, name)
	}
	examRecounts.forget(key)
}

// Without image counts the stored count must be seen twice, a window apart,
// and the decision says that the PACS could not confirm it.
func TestGateRuleWithoutImageCountsNeedsTheSameCountTwice(t *testing.T) {
	const key = "tenant-a\x00recount"
	examRecounts.forget(key)
	defer examRecounts.forget(key)
	window := 20 * time.Second
	start := time.Now()
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: 2, Uncounted: 2, LocalSeries: 2, LocalInstances: 12, LastUpdate: start.Add(-time.Hour),
	}
	decide := func(after time.Duration) examDecision {
		return decideExamCompleteness(facts, key, start.Add(after), window, examGateOptions{})
	}

	first := decide(0)
	require.Equal(t, examAwaitingRecount, first.Reason)
	require.Equal(t, window, first.RetryIn)
	require.Equal(t, examAwaitingRecount, decide(10*time.Second).Reason, "the window is not over")

	facts.LocalInstances = 14
	require.Equal(t, examAwaitingRecount, decide(25*time.Second).Reason, "another count starts the window again")
	require.Equal(t, examAwaitingRecount, decide(40*time.Second).Reason)

	whole := decide(46 * time.Second)
	require.True(t, whole.Complete)
	require.True(t, whole.NotVerifiable)
}

// A store that does not say when it last received an image is trusted on two equal counts only.
func TestGateRuleWithoutLastUpdateNeedsTheSameCountTwice(t *testing.T) {
	const key = "tenant-a\x00no-last-update"
	examRecounts.forget(key)
	defer examRecounts.forget(key)
	start := time.Now()
	facts := orthancAPITypes.StudyStoredFacts{PACSSource: true, Series: 1, LocalSeries: 1, LocalInstances: 4}

	require.Equal(t, examAwaitingRecount, decideExamCompleteness(facts, key, start, time.Minute, examGateOptions{}).Reason)
	whole := decideExamCompleteness(facts, key, start.Add(61*time.Second), time.Minute, examGateOptions{})
	require.True(t, whole.Complete)
	require.False(t, whole.NotVerifiable, "the PACS counts were compared")
}

// A last-image time ahead of the clock (a store on another clock) is not
// taken as "arriving for ever": it is unknown, and two equal counts decide.
func TestGateRuleDoesNotTrustALastUpdateInTheFuture(t *testing.T) {
	const key = "tenant-a\x00future"
	examRecounts.forget(key)
	defer examRecounts.forget(key)
	start := time.Now()
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: 1, LocalSeries: 1, LocalInstances: 4, LastUpdate: start.Add(5 * time.Hour),
	}
	window := 20 * time.Second

	require.Equal(t, examAwaitingRecount, decideExamCompleteness(facts, key, start, window, examGateOptions{}).Reason)
	require.True(t, decideExamCompleteness(facts, key, start.Add(21*time.Second), window, examGateOptions{}).Complete)
}

func TestGateSettings(t *testing.T) {
	for value, enabled := range map[string]bool{"": true, "true": true, "1": true, "nonsense": true, "false": false, "0": false, " FALSE ": false} {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", value)
		require.Equal(t, enabled, examCompleteGateEnabled(), "%q", value)
	}
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "")
	require.Equal(t, 20*time.Second, examStableWindow())
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "45")
	require.Equal(t, 45*time.Second, examStableWindow())
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "-3")
	require.Equal(t, 20*time.Second, examStableWindow())
	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "")
	require.Equal(t, 2*time.Hour, examGateMaxWait())
	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "30")
	require.Equal(t, 30*time.Minute, examGateMaxWait())

	require.Equal(t, "PACS", examSource(entity.InferenceIngestionJob{DICOMModality: " PACS "}))
	require.Empty(t, examSource(entity.InferenceIngestionJob{DICOMModality: viewerIngestionJobSource}), "a viewer job has no PACS")
}

// --- sequence 1: another candidate's retrieval failed or timed out part-way ---

// The exam is partly stored and nothing is moving. Before the gate the next
// candidate of the exam was taken as retrieved and its models ran.
func TestSequence1WorkerShortcutAfterAnotherCandidatesFailedRetrieval(t *testing.T) {
	t.Run("before the gate: models ran on the part that is stored", func(t *testing.T) {
		fixture := newGateFixture(t, false, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		require.Zero(t, fixture.orthanc.retrieves)
		fixture.requireModelsStarted()
	})

	t.Run("the missing series are retrieved first, then the models run", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
		fixture.orthanc.afterRetrieve = &wholeExam
		fixture.workerPass()
		require.Equal(t, 1, fixture.orthanc.retrieves)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		fixture.requireModelsStarted()
	})

	t.Run("the retrieval ends and the exam is still short: failed, no model", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
		fixture.workerPass()
		require.Equal(t, 1, fixture.orthanc.retrieves)
		candidate := fixture.state.candidates[fixture.candidate.ID]
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, candidate.Status)
		require.Contains(t, *candidate.LastRetrievalError, "Series incomplete after retrieve")
		require.Empty(t, fixture.state.runs)
		fixture.requireNoModelStarted()
	})

	t.Run("the retrieval cannot be started: failed, no model", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
		fixture.orthanc.retrieveErr = errors.New(apiError.OrthancError)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.status())
		fixture.requireNoModelStarted()
	})
}

func TestSequence1RunnerShortcutOnAPartlyStoredExam(t *testing.T) {
	t.Run("before the gate: taken as retrieved", func(t *testing.T) {
		fixture := newGateFixture(t, false, entity.InferenceIngestionCandidateStatusStable, partExam)
		fixture.runnerShortcut()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		fixture.requireModelsStarted()
	})

	t.Run("queued for retrieval, no model", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusStable, partExam)
		fixture.runnerShortcut()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		require.Empty(t, fixture.state.runs)
		fixture.requireNoModelStarted()
	})
}

// --- sequence 2: the viewer retrieves the exam, or a modality pushes it, meanwhile ---

func TestSequence2AMoveOfTheExamIsUnderWay(t *testing.T) {
	for name, pass := range map[string]func(*gateFixture){
		"runner": (*gateFixture).runnerShortcut,
		"worker": (*gateFixture).workerPass,
	} {
		status := entity.InferenceIngestionCandidateStatusStable
		if name == "worker" {
			status = entity.InferenceIngestionCandidateStatusRetrievalQueued
		}
		t.Run(name+" before the gate: models ran while series were arriving", func(t *testing.T) {
			fixture := newGateFixture(t, false, status, partExamMoving)
			pass(fixture)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
			fixture.requireModelsStarted()
		})
		t.Run(name+": the candidate waits in the retrieval queue; no second move, no model", func(t *testing.T) {
			fixture := newGateFixture(t, true, status, partExamMoving)
			pass(fixture)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
			require.Zero(t, fixture.orthanc.retrieves, "the move under way is not doubled")
			require.Empty(t, fixture.state.runs)
			fixture.requireNoModelStarted()
		})
	}

	t.Run("once the move has ended and the exam is whole, the next pass starts the models", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExamMoving, wholeExam)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		require.Zero(t, fixture.orthanc.retrieves)
		fixture.requireModelsStarted()
	})
}

// Images pushed by C-STORE: no move is known, the last image is seconds old.
func TestSequence2ImagesStillArrivingByStore(t *testing.T) {
	t.Run("the worker waits for the store to be quiet, then starts the models", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam(), arrivingExam(), wholeExam)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		require.Zero(t, fixture.orthanc.retrieves)
		fixture.requireModelsStarted()
	})

	t.Run("images keep arriving: the candidate stays queued, no model", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, arrivingExam())
		fixture.orthanc.arriving = true
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()
	})

	t.Run("the runner queues it rather than taking it as retrieved", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusStable, arrivingExam())
		fixture.runnerShortcut()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()
	})
}

// A candidate does not wait for ever: past the limit it fails, which the work list shows.
func TestACandidateThatWaitedTooLongFails(t *testing.T) {
	fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExamMoving)
	t.Setenv("EXAM_COMPLETE_MAX_WAIT_MINUTES", "30")
	queuedAt := time.Now().Add(-31 * time.Minute)
	candidate := fixture.state.candidates[fixture.candidate.ID]
	candidate.RetrievalQueuedAt = &queuedAt
	fixture.state.candidates[candidate.ID] = candidate

	fixture.workerPass()

	failed := fixture.state.candidates[candidate.ID]
	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, failed.Status)
	require.Contains(t, *failed.LastRetrievalError, "Series incomplete after retrieve")
	require.Contains(t, *failed.LastRetrievalError, string(examMoveUnderWay))
	fixture.requireNoModelStarted()
}

// --- sequence 3: the PACS announces series without image counts ---

func TestSequence3ThePACSGivesNoImageCounts(t *testing.T) {
	t.Run("before the gate: any stored image was enough", func(t *testing.T) {
		fixture := newGateFixture(t, false, entity.InferenceIngestionCandidateStatusRetrievalQueued, examUncounted)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
	})

	t.Run("the runner does not take it as retrieved on the first look", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusStable, examUncounted)
		fixture.runnerShortcut()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()
	})

	t.Run("the same count a window later: models run, recorded as not verifiable", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, examUncounted)
		started := time.Now()
		fixture.workerPass()
		require.GreaterOrEqual(t, time.Since(started), time.Second, "the window was waited")
		candidate := fixture.state.candidates[fixture.candidate.ID]
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, candidate.Status)
		require.JSONEq(t, examNotVerifiableDetails, *candidate.LastRetrievalErrorDetails)
		require.Zero(t, fixture.orthanc.retrieves)
		fixture.requireModelsStarted()
	})

	t.Run("the count changes meanwhile: the candidate stays queued", func(t *testing.T) {
		growing := []orthancAPITypes.StudyStoredFacts{}
		for count := 10; count < 40; count++ {
			count := count
			growing = append(growing, storedFacts(func(facts *orthancAPITypes.StudyStoredFacts) {
				facts.Uncounted, facts.LocalInstances = 3, count
			}))
		}
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, growing...)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()
	})
}

// The PACS announces more images than it lists image by image: the mover
// finds nothing to move. The exam is not failed for ever; it passes on a
// stable local copy and is recorded as not verifiable.
func TestTheMoverFindsNothingMissingAlthoughTheCountsDiffer(t *testing.T) {
	fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
	fixture.orthanc.retrieveErr = errors.New(apiError.DuplicateRecord)

	fixture.workerPass()

	candidate := fixture.state.candidates[fixture.candidate.ID]
	require.Equal(t, 1, fixture.orthanc.retrieves)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, candidate.Status)
	require.JSONEq(t, examNotVerifiableDetails, *candidate.LastRetrievalErrorDetails)
	fixture.requireModelsStarted()
}

// --- sequence 4: manual reprocess of a partly stored exam ---

func TestSequence4ManualReprocessOfAPartlyStoredExam(t *testing.T) {
	for name, facts := range map[string]orthancAPITypes.StudyStoredFacts{
		"after a failed retrieval":         partExam,
		"while the viewer retrieves it":    partExamMoving,
		"while images arrive by store":     arrivingExam(),
		"without image counts, first look": examUncounted,
	} {
		t.Run("before the gate, "+name+": every model ran at once", func(t *testing.T) {
			fixture := newGateFixture(t, false, entity.InferenceIngestionCandidateStatusFailed, facts)
			_, err := fixture.reprocess()
			require.NoError(t, err)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
			fixture.requireModelsStarted()
		})

		t.Run(name+": the run is created, the exam is queued for retrieval, no model starts", func(t *testing.T) {
			fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusFailed, facts)
			fixture.orthanc.arriving = name == "while images arrive by store"
			result, err := fixture.reprocess()
			require.NoError(t, err)
			require.True(t, result.Created)
			require.Len(t, result.Executions, 1)
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusPending, fixture.state.executions[result.Executions[0].ID].Status)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
			require.Equal(t, []string{"PACS"}, fixture.orthanc.sources, "one comparison with the job's PACS")
			fixture.requireNoModelStarted()
		})
	}

	t.Run("the worker then retrieves what is missing and starts the run's models", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusFailed, partExam)
		fixture.orthanc.afterRetrieve = &wholeExam
		result, err := fixture.reprocess()
		require.NoError(t, err)
		fixture.requireNoModelStarted()

		fixture.workerPass()

		require.Equal(t, 1, fixture.orthanc.retrieves)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		request := fixture.requireModelsStarted()
		require.Equal(t, result.Run.ID, trimmedPointerValue(request.ProcessingRunID))
		require.Equal(t, serviceTypes.DispatchStudyIntentManualReprocess, request.DispatchIntent)
	})

	t.Run("the exam cannot be compared with the PACS: queued, no model", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusFailed, partExam)
		fixture.orthanc.factsErr = errors.New(apiError.OrthancError)
		_, err := fixture.reprocess()
		require.NoError(t, err)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()
	})
}

// --- a complete exam: nothing changes ---

func TestACompleteExamBehavesAsBeforeTheGate(t *testing.T) {
	for _, gate := range []bool{false, true} {
		name := "gate on"
		if !gate {
			name = "gate off"
		}
		t.Run(name+": the runner takes it as retrieved and the models run", func(t *testing.T) {
			fixture := newGateFixture(t, gate, entity.InferenceIngestionCandidateStatusStable, wholeExam)
			fixture.runnerShortcut()
			candidate := fixture.state.candidates[fixture.candidate.ID]
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, candidate.Status)
			require.Equal(t, "local", *candidate.LastRetrievalState)
			require.Nil(t, candidate.LastRetrievalErrorDetails)
			require.Zero(t, fixture.orthanc.retrieves)
			fixture.requireModelsStarted()
			if gate {
				require.Equal(t, 1, fixture.orthanc.factsCalls, "one comparison for the decision")
			}
		})

		t.Run(name+": the worker takes it as retrieved without a retrieval", func(t *testing.T) {
			fixture := newGateFixture(t, gate, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
			fixture.workerPass()
			candidate := fixture.state.candidates[fixture.candidate.ID]
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, candidate.Status)
			require.Equal(t, "local", *candidate.LastRetrievalState)
			require.Zero(t, fixture.orthanc.retrieves)
			fixture.requireModelsStarted()
		})

		t.Run(name+": an exam that is not stored is retrieved, then the models run", func(t *testing.T) {
			fixture := newGateFixture(t, gate, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
			fixture.orthanc.afterRetrieve = &wholeExam
			fixture.service.OrthancAPIInterface = &manualReprocessOrthancAPI{localResponses: []bool{false, true}}
			fixture.workerPass()
			candidate := fixture.state.candidates[fixture.candidate.ID]
			require.Equal(t, 1, fixture.orthanc.retrieves)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, candidate.Status)
			require.Equal(t, []string{"move-1"}, []string(candidate.OrthancJobIDs))
			fixture.requireModelsStarted()
		})

		t.Run(name+": a manual reprocess starts the models at once", func(t *testing.T) {
			fixture := newGateFixture(t, gate, entity.InferenceIngestionCandidateStatusRetrieved, wholeExam)
			result, err := fixture.reprocess()
			require.NoError(t, err)
			require.True(t, result.Created)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
			request := fixture.requireModelsStarted()
			require.Equal(t, result.Run.ID, trimmedPointerValue(request.ProcessingRunID))
		})

		t.Run(name+": a manual reprocess of an exam that is not stored queues its retrieval", func(t *testing.T) {
			fixture := newGateFixture(t, gate, entity.InferenceIngestionCandidateStatusFailed, nothingStored)
			_, err := fixture.reprocess()
			require.NoError(t, err)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
			fixture.requireNoModelStarted()
		})
	}
}

// --- exams with no PACS source ---

func TestAnUploadedExamIsJudgedOnTheLocalStoreAlone(t *testing.T) {
	t.Run("stored and quiet: a manual reprocess starts the models at once", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrieved, uploadedExam)
		_, err := fixture.reprocess()
		require.NoError(t, err)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		fixture.requireModelsStarted()
	})

	t.Run("its last file a moment ago: the worker waits the window, asks no PACS for images, then starts the models", func(t *testing.T) {
		fresh := uploadedExam
		fresh.LastUpdate = time.Now().Add(time.Second)
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusFailed, fresh, fresh, uploadedExam)
		_, err := fixture.reprocess()
		require.NoError(t, err)
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		fixture.requireNoModelStarted()

		fixture.workerPass()

		require.Zero(t, fixture.orthanc.retrieves, "an upload is never asked of the PACS")
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.status())
		fixture.requireModelsStarted()
	})

	t.Run("a viewer job has no PACS: the store alone is read", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, uploadedExam)
		fixture.job.DICOMModality = viewerIngestionJobSource
		decision, err := fixture.service.examCompleteness(context.Background(), "tenant-a", examSource(fixture.job), gateStudy, examGateOptions{})
		require.NoError(t, err)
		require.True(t, decision.Complete)
		require.Equal(t, []string{""}, fixture.orthanc.sources)
	})
}

// --- the PACS or the store does not answer ---

func TestAnExamThatCannotBeJudgedIsNeitherDispatchedNorFailed(t *testing.T) {
	t.Run("runner: the candidate stays as it is", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusStable, wholeExam)
		fixture.orthanc.factsErr = errors.New(apiError.OrthancError)
		fixture.runnerShortcut()
		require.Equal(t, entity.InferenceIngestionCandidateStatusStable, fixture.status())
		fixture.requireNoModelStarted()
	})

	t.Run("worker, an exam with stored images: stays queued", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, wholeExam)
		fixture.orthanc.factsErr = errors.New(apiError.OrthancError)
		fixture.workerPass()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.status())
		require.Zero(t, fixture.orthanc.retrieves)
		fixture.requireNoModelStarted()
	})

	t.Run("worker, an exam with no stored image: its retrieval is tried, and fails as before", func(t *testing.T) {
		fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
		fixture.orthanc.factsErr = errors.New(apiError.OrthancError)
		fixture.orthanc.retrieveErr = errors.New(apiError.OrthancError)
		fixture.workerPass()
		require.Equal(t, 1, fixture.orthanc.retrieves)
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.status())
	})
}

// --- two candidates of one exam ---

// Two models wait for one partly stored exam and the worker and the runner
// decide for them at the same time: neither is taken as retrieved, and the
// counts kept for exams without image counts are safe to share.
func TestTwoCandidatesOfOneExamDecidedAtOnce(t *testing.T) {
	fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, examUncounted)
	t.Setenv("EXAM_COMPLETE_STABLE_SECONDS", "3600")
	other := fixture.candidate
	other.ID, other.IngestionJobID, other.Status = "candidate-b", "job-b", entity.InferenceIngestionCandidateStatusStable
	otherJob := fixture.job
	otherJob.ID, otherJob.ModelName = "job-b", "OtherModel"
	fixture.state.candidates[other.ID] = other
	fixture.state.jobs[otherJob.ID] = otherJob

	var group sync.WaitGroup
	decisions := make([]examDecision, 16)
	for index := range decisions {
		group.Add(1)
		go func() {
			defer group.Done()
			decisions[index], _ = fixture.service.examCompleteness(context.Background(), "tenant-a", "PACS", gateStudy, examGateOptions{})
		}()
	}
	group.Wait()
	for _, decision := range decisions {
		require.False(t, decision.Complete)
		require.Equal(t, examAwaitingRecount, decision.Reason)
	}

	// One after the other, as the worker and the runner run: the second
	// candidate does not pass because the first was just looked at.
	fixture.workerPass()
	fixture.service.finishOrQueueStableCandidate(context.Background(), otherJob, fixture.state.candidates[other.ID])
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.state.candidates[fixture.candidate.ID].Status)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.state.candidates[other.ID].Status)
	require.Empty(t, fixture.state.runs)
	fixture.requireNoModelStarted()
}

// Sequence 1 with both candidates: the first one's retrieval fails part-way,
// the worker turns to the second in the same pass.
func TestTheSecondCandidateDoesNotRunOnWhatTheFirstOnesFailedRetrievalLeft(t *testing.T) {
	fixture := newGateFixture(t, true, entity.InferenceIngestionCandidateStatusRetrievalQueued, partExam)
	other := fixture.candidate
	other.ID, other.IngestionJobID = "candidate-b", "job-b"
	otherJob := fixture.job
	otherJob.ID, otherJob.ModelName = "job-b", "OtherModel"
	fixture.state.candidates[other.ID] = other
	fixture.state.jobs[otherJob.ID] = otherJob
	fixture.service.OrthancQueryServiceInterface = &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
		ID: "move-1", State: string(orthancAPITypes.JobFailure), ErrorDescription: "Series incomplete after retrieve",
	}}}

	fixture.workerPass()
	require.NoError(t, fixture.service.retrieveQueuedIngestionCandidate(context.Background(), otherJob, fixture.state.candidates[other.ID]))

	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.state.candidates[fixture.candidate.ID].Status)
	require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, fixture.state.candidates[other.ID].Status)
	require.Equal(t, 2, fixture.orthanc.retrieves, "each candidate asked for the missing series")
	require.Empty(t, fixture.state.runs)
	fixture.requireNoModelStarted()
}
