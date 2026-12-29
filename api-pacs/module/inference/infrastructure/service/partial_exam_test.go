package service

import (
	apiError "api-pacs/internal/errors"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// The facts of DeepCORO-JEPA as the owner gave them: four coronary views,
// or after five minutes without a new series whatever is there, one at least.
var coronaryFacts = map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": map[string]interface{}{
	"minimum_series": float64(4), "eligible_views": []interface{}{"Left Coronary", "Right Coronary"},
	"timeout_seconds": float64(300), "minimum_series_after_timeout": float64(1),
}}}

func TestThePartialExamRuleIsReadFromTheModelFacts(t *testing.T) {
	requirements := func(value map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"input_requirements": value}
	}
	block := func(value map[string]interface{}) map[string]interface{} {
		return requirements(map[string]interface{}{"partial_exam": value})
	}
	for name, tc := range map[string]struct {
		facts map[string]interface{}
		rule  *partialExamRule
	}{
		"no facts":              {nil, nil},
		"no input requirements": {map[string]interface{}{"intended_use": "x"}, nil},
		"the whole rule": {coronaryFacts, &partialExamRule{
			MinimumSeries: 4, EligibleViews: []string{"Left Coronary", "Right Coronary"}, Timeout: 5 * time.Minute, MinimumAfterTimeout: 1}},
		"a minimum and a view, without a timeout": {block(map[string]interface{}{
			"minimum_series": float64(2), "eligible_views": []interface{}{"Left Coronary"}}),
			&partialExamRule{MinimumSeries: 2, EligibleViews: []string{"Left Coronary"}}},
		"a minimum alone counts any series": {block(map[string]interface{}{"minimum_series": float64(2)}), &partialExamRule{MinimumSeries: 2}},
		// Not a block: the whole exam, and nothing to report.
		"a minimum outside the block is not the fact": {requirements(map[string]interface{}{"minimum_series": float64(2)}), nil},
	} {
		t.Run(name, func(t *testing.T) {
			rule, problem := readPartialExamRule(tc.facts)
			require.Equal(t, tc.rule, rule)
			require.Empty(t, problem)
		})
	}
}

// A block the validator of the facts would refuse is never read as a looser
// rule: the model waits for the whole exam.
func TestAMalformedPartialExamBlockMeansTheWholeExam(t *testing.T) {
	whole := func(changes map[string]interface{}) map[string]interface{} {
		value := map[string]interface{}{
			"minimum_series": float64(4), "eligible_views": []interface{}{"Left Coronary", "Right Coronary"},
			"timeout_seconds": float64(300), "minimum_series_after_timeout": float64(1),
		}
		for key, change := range changes {
			if change == nil {
				delete(value, key)
			} else {
				value[key] = change
			}
		}
		return map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": value}}
	}
	require.NotNil(t, parsePartialExamRule(whole(nil)), "the block these cases start from is a rule")
	for name, facts := range map[string]map[string]interface{}{
		"not an object":                          {"input_requirements": map[string]interface{}{"partial_exam": float64(4)}},
		"an unknown key":                         whole(map[string]interface{}{"minimum_views": float64(2)}),
		"a misspelt key":                         whole(map[string]interface{}{"eligible_view": []interface{}{"Left Coronary"}}),
		"no minimum":                             whole(map[string]interface{}{"minimum_series": nil}),
		"zero is not a minimum":                  whole(map[string]interface{}{"minimum_series": float64(0)}),
		"a fraction is not a number":             whole(map[string]interface{}{"minimum_series": 4.5}),
		"text is not a number":                   whole(map[string]interface{}{"minimum_series": "4"}),
		"views that are not a list":              whole(map[string]interface{}{"eligible_views": "Left Coronary"}),
		"an empty list of views":                 whole(map[string]interface{}{"eligible_views": []interface{}{}}),
		"a view that is not a name":              whole(map[string]interface{}{"eligible_views": []interface{}{"Left Coronary", float64(2)}}),
		"a view with spaces around it":           whole(map[string]interface{}{"eligible_views": []interface{}{" Left Coronary"}}),
		"a view named twice":                     whole(map[string]interface{}{"eligible_views": []interface{}{"Left Coronary", "Left Coronary"}}),
		"a timeout without its minimum":          whole(map[string]interface{}{"minimum_series_after_timeout": nil}),
		"a minimum after timeout without it":     whole(map[string]interface{}{"timeout_seconds": nil}),
		"a timeout of zero":                      whole(map[string]interface{}{"timeout_seconds": float64(0)}),
		"a timeout that is text":                 whole(map[string]interface{}{"timeout_seconds": "300"}),
		"after the timeout: zero":                whole(map[string]interface{}{"minimum_series_after_timeout": float64(0)}),
		"after the timeout: the minimum itself":  whole(map[string]interface{}{"minimum_series_after_timeout": float64(4)}),
		"after the timeout: above the minimum":   whole(map[string]interface{}{"minimum_series_after_timeout": float64(9)}),
		"after the timeout: a fraction":          whole(map[string]interface{}{"minimum_series_after_timeout": 1.5}),
		"a minimum of one cannot have a timeout": whole(map[string]interface{}{"minimum_series": float64(1)}),
		// study-service refuses more: such a rule could never be sent.
		"a minimum above a thousand": whole(map[string]interface{}{"minimum_series": float64(1001)}),
		"more than sixteen views": whole(map[string]interface{}{"eligible_views": []interface{}{
			"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16", "17"}}),
	} {
		t.Run(name, func(t *testing.T) {
			rule, problem := readPartialExamRule(facts)
			require.Nil(t, rule)
			require.NotEmpty(t, problem)
		})
	}
}

// The model with such a block waits for the whole exam, and the log says
// why once for the model version, not at every pass.
func TestAMalformedBlockIsReportedOnce(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	partialExamRules.Clear()
	partialExamRuleProblems.Clear()
	t.Cleanup(func() { partialExamRules.Clear(); partialExamRuleProblems.Clear() })
	previous := partialExamRuleLifetime
	partialExamRuleLifetime = 0 // read at every call
	t.Cleanup(func() { partialExamRuleLifetime = previous })
	var logged bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(writer) })
	service := &InferenceCommandService{PartialExamRuns: &fakePartialRuns{}, ModelFacts: func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		return map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": map[string]interface{}{
			"minimum_series": float64(4), "timeout_seconds": float64(300)}}}, nil
	}}
	job := entity.InferenceIngestionJob{ContainerID: "container-1", ModelName: "DeepCORO-JEPA", ModelVersion: "2.3.1"}

	for pass := 0; pass < 3; pass++ {
		require.Nil(t, service.partialExamRuleOf(context.Background(), job))
	}

	require.Equal(t, 1, strings.Count(logged.String(), "cannot be followed"), logged.String())
	require.Contains(t, logged.String(), "timeout_seconds and minimum_series_after_timeout come together")
}

func TestWhenAPartialRunMayBeSent(t *testing.T) {
	rule := *parsePartialExamRule(coronaryFacts)
	quiet := partialExamState{Unchanged: 5 * time.Minute, Quiet: true}
	with := func(state partialExamState, change func(*partialExamState)) partialExamState {
		change(&state)
		return state
	}
	for name, tc := range map[string]struct {
		complete, announced int
		state               partialExamState
		origin              string
		minimum             int
	}{
		"four of six complete: early":                      {4, 6, partialExamState{}, "early", 4},
		"three of six: waits":                              {3, 6, partialExamState{}, "", 0},
		"three of six, quiet for the timeout: timeout run": {3, 6, quiet, "timeout", 1},
		"none complete, quiet: nothing to run on":          {0, 6, quiet, "", 0},
		"quiet for less than the timeout":                  {3, 6, with(quiet, func(s *partialExamState) { s.Unchanged -= time.Second }), "", 0},
		// The timeout is for an exam that stopped arriving.
		"no new complete series, but the exam is arriving":    {3, 6, with(quiet, func(s *partialExamState) { s.Quiet = false }), "", 0},
		"the exam is given up: what is there is run now":      {3, 6, partialExamState{Closing: true}, "timeout", 1},
		"given up with nothing complete":                      {0, 6, partialExamState{Closing: true}, "", 0},
		"nothing of the model's input is missing: waits":      {6, 6, quiet, "", 0},
		"an early run was made: no second, no timeout either": {5, 6, with(quiet, func(s *partialExamState) { s.Early = true }), "", 0},
		"a timeout run was made: no second":                   {3, 6, with(quiet, func(s *partialExamState) { s.Timeout, s.TimeoutSeries = true, 2 }), "", 0},
		"after a timeout run, the minimum is met with more":   {4, 6, partialExamState{Timeout: true, TimeoutSeries: 2}, "early", 4},
		"after a timeout run on as many series: nothing new":  {4, 6, partialExamState{Timeout: true, TimeoutSeries: 4}, "", 0},
		"deferred with these series: not asked again":         {4, 6, partialExamState{DeferredEarly: 4}, "", 0},
		"deferred, then one more series: asked again":         {5, 6, partialExamState{DeferredEarly: 4}, "early", 4},
		"deferred early, quiet: the timeout run is its own":   {4, 6, with(quiet, func(s *partialExamState) { s.DeferredEarly = 4 }), "timeout", 1},
		"deferred timeout run with these series: not again":   {3, 6, with(quiet, func(s *partialExamState) { s.DeferredTimeout = 3 }), "", 0},
		"a run could not be sent: no other is tried":          {5, 6, with(quiet, func(s *partialExamState) { s.Failed = true }), "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			origin, minimum, ok := decidePartialRun(rule, tc.complete, tc.announced, tc.state)
			require.Equal(t, tc.origin, origin)
			require.Equal(t, tc.minimum, minimum)
			require.Equal(t, tc.origin != "", ok)
		})
	}
	t.Run("a rule without a timeout never runs below its minimum", func(t *testing.T) {
		for _, state := range []partialExamState{{Unchanged: 24 * time.Hour, Quiet: true}, {Closing: true}} {
			_, _, ok := decidePartialRun(partialExamRule{MinimumSeries: 2}, 1, 6, state)
			require.False(t, ok)
		}
	})
}

// An exam of the fixture's modality with some series wholly stored, in
// order; the others are partly stored. other adds series of another
// modality that are not stored.
func partialExam(complete, announced, other int) orthancAPITypes.StudyStoredFacts {
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: announced + other, AnnouncedSeries: announced + other, Announced: 10 * (announced + other),
		LocalSeries: announced, LocalInstances: 10*complete + 3*(announced-complete), Missing: announced - complete + other, Stable: true,
	}
	for index := range announced {
		series := orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("1.2.826.0.1.3680043.8.498.99990001000%d", index+1), Modality: "US",
			Announced: 10, Counted: true, Stored: 3,
		}
		if index < complete {
			series.Stored, series.Complete = 10, true
		}
		facts.SeriesFacts = append(facts.SeriesFacts, series)
	}
	for index := range other {
		facts.SeriesFacts = append(facts.SeriesFacts, orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("1.2.826.0.1.3680043.8.498.99990001009%d", index+1), Modality: "SR", Announced: 10, Counted: true,
		})
	}
	if facts.Missing == 0 {
		facts.LocalSeries = announced + other
	}
	return facts
}

// fakePartialRuns is the store of migration 000035 in memory. The status of
// a record's execution is read where the other fakes keep it.
type fakePartialRuns struct {
	mu        sync.Mutex
	runs      []repositoryTypes.PartialExamRun
	abandoned map[string]bool
	// unchanged is what NotePartialExamProgress answers; noted counts its calls.
	unchanged time.Duration
	noted     []int
	// settled counts the states set after a dispatch; calls every call.
	settled, calls int
	execution      func(run repositoryTypes.PartialExamRun) (status string, skip string)
	recordErr      error
}

func (store *fakePartialRuns) RecordPartialExamRun(_ context.Context, run repositoryTypes.PartialExamRun) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	if store.recordErr != nil {
		return store.recordErr
	}
	for index, stored := range store.runs {
		if stored.ProcessingRunID == run.ProcessingRunID && stored.CandidateID == run.CandidateID && stored.ModelName == run.ModelName {
			store.runs[index] = run
			delete(store.abandoned, run.ProcessingRunID)
			return nil
		}
	}
	store.runs = append(store.runs, run)
	return nil
}

func (store *fakePartialRuns) SetPartialExamRunState(_ context.Context, _, processingRunID, candidateID, modelName, state string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	store.settled++
	for index, stored := range store.runs {
		if stored.ProcessingRunID != processingRunID || stored.CandidateID != candidateID || stored.ModelName != modelName {
			continue
		}
		if state == "" {
			store.runs = append(store.runs[:index], store.runs[index+1:]...)
		} else {
			store.runs[index].State = state
		}
		break
	}
	return nil
}

func (store *fakePartialRuns) ListPartialExamRuns(_ context.Context, _, candidateID, modelName string) ([]repositoryTypes.PartialExamRun, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	listed := []repositoryTypes.PartialExamRun{}
	for _, run := range store.runs {
		if run.CandidateID != candidateID || run.ModelName != modelName {
			continue
		}
		run.Abandoned = store.abandoned[run.ProcessingRunID] && run.State == repositoryTypes.PartialExamStateClaimed
		if store.execution != nil {
			run.ExecutionStatus, run.SkipReasonCode = store.execution(run)
		}
		listed = append(listed, run)
	}
	return listed, nil
}

func (store *fakePartialRuns) NotePartialExamProgress(_ context.Context, _, _, _ string, completeSeries int) (time.Duration, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	store.noted = append(store.noted, completeSeries)
	return store.unchanged, nil
}

// states lists the records as "origin state", oldest first.
func (store *fakePartialRuns) states() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	states := []string{}
	for _, run := range store.runs {
		states = append(states, run.Origin+" "+run.State)
	}
	return states
}

type partialFixture struct {
	*gateFixture
	store     *fakePartialRuns
	factsRead int
	// pass is held while a pass of the worker runs: the test's store is
	// not made for two writers, so what a dispatch writes is written after
	// the pass that started it.
	pass *sync.RWMutex
}

// workerPass is one pass of the worker on the fixture's candidate.
func (fixture *partialFixture) workerPass() {
	fixture.t.Helper()
	fixture.pass.Lock()
	defer fixture.pass.Unlock()
	fixture.gateFixture.workerPass()
}

// dispatcherAfterThePass sends once the pass that asked has ended.
type dispatcherAfterThePass struct {
	*guardedProcessingDispatcher
	pass *sync.RWMutex
}

func (dispatcher dispatcherAfterThePass) DispatchStudy(ctx context.Context, request serviceTypes.DispatchStudyRequest) (serviceTypes.DispatchStudyResponse, error) {
	dispatcher.pass.RLock()
	dispatcher.pass.RUnlock() //nolint:staticcheck // waits for the pass, holds nothing
	return dispatcher.guardedProcessingDispatcher.DispatchStudy(ctx, request)
}

func newPartialFixture(t *testing.T, modelFacts map[string]interface{}, exam orthancAPITypes.StudyStoredFacts) *partialFixture {
	t.Helper()
	partialExamRules.Clear()
	t.Cleanup(partialExamRules.Clear)
	fixture := &partialFixture{gateFixture: newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, exam), store: &fakePartialRuns{}, pass: &sync.RWMutex{}}
	if dispatcher, ok := fixture.service.ProcessingDispatcherInterface.(*guardedProcessingDispatcher); ok {
		fixture.service.ProcessingDispatcherInterface = dispatcherAfterThePass{guardedProcessingDispatcher: dispatcher, pass: fixture.pass}
	}
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		fixture.factsRead++
		return modelFacts, nil
	}
	fixture.store.execution = func(run repositoryTypes.PartialExamRun) (string, string) {
		for _, execution := range fixture.state.executions {
			if trimmedPointerValue(execution.ProcessingRunID) == run.ProcessingRunID && execution.CandidateID == run.CandidateID {
				skip := ""
				if execution.SkipReasonCode != nil {
					skip = string(*execution.SkipReasonCode)
				}
				return string(execution.Status), skip
			}
		}
		return "", ""
	}
	fixture.service.PartialExamRuns = fixture.store
	return fixture
}

// exam is what the store and the PACS say from now on.
func (fixture *partialFixture) exam(facts orthancAPITypes.StudyStoredFacts) {
	fixture.orthanc.mu.Lock()
	defer fixture.orthanc.mu.Unlock()
	fixture.orthanc.facts = []orthancAPITypes.StudyStoredFacts{facts}
}

// sent waits for one dispatch, for its claim to be completed and, for a run
// on a partial exam, for its record to say what became of it.
func (fixture *partialFixture) sent() serviceTypes.DispatchStudyRequest {
	fixture.t.Helper()
	fixture.state.claimMu.Lock()
	before := len(fixture.state.sentClaims)
	fixture.state.claimMu.Unlock()
	fixture.store.mu.Lock()
	settled := fixture.store.settled
	fixture.store.mu.Unlock()
	var request serviceTypes.DispatchStudyRequest
	select {
	case request = <-fixture.dispatched:
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("nothing was sent")
	}
	require.Eventually(fixture.t, func() bool {
		fixture.state.claimMu.Lock()
		defer fixture.state.claimMu.Unlock()
		return len(fixture.state.sentClaims) > before
	}, 2*time.Second, time.Millisecond)
	if request.PartialExam != nil {
		require.Eventually(fixture.t, func() bool {
			fixture.store.mu.Lock()
			defer fixture.store.mu.Unlock()
			return fixture.store.settled > settled
		}, 2*time.Second, time.Millisecond)
	}
	return request
}

// endRun ends the active run of the exam with its executions in status.
func (fixture *partialFixture) endRun(status entity.InferenceIngestionProcessingJobStatus, skip *entity.InferenceIngestionProcessingJobSkipReasonCode) {
	fixture.t.Helper()
	for id, run := range fixture.state.runs {
		if run.Phase == entity.InferenceIngestionProcessingRunPhaseTerminal {
			continue
		}
		run.Phase = entity.InferenceIngestionProcessingRunPhaseTerminal
		fixture.state.runs[id] = run
		for executionID, execution := range fixture.state.executions {
			if trimmedPointerValue(execution.ProcessingRunID) == id {
				execution.Status, execution.SkipReasonCode = status, skip
				fixture.state.executions[executionID] = execution
			}
		}
	}
}

var (
	completed = entity.InferenceIngestionProcessingJobStatusCompleted
	notMet    = entity.InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet
)

// The model runs once its minimum is met, on the wholly stored series only,
// and again on the complete exam.
func TestAModelRunsOnAPartialExamOnceItsMinimumIsMetAndAgainOnTheCompleteExam(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(3, 6, 0))

	fixture.workerPass()
	fixture.requireNoModelStarted()

	fixture.exam(partialExam(4, 6, 0))
	fixture.workerPass()
	early := fixture.sent()
	require.NotNil(t, early.PartialExam)
	require.Equal(t, []string{
		"1.2.826.0.1.3680043.8.498.999900010001", "1.2.826.0.1.3680043.8.498.999900010002",
		"1.2.826.0.1.3680043.8.498.999900010003", "1.2.826.0.1.3680043.8.498.999900010004",
	}, early.PartialExam.SeriesInstanceUIDs, "a partly stored series is never sent")
	require.Equal(t, 4, early.PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"Left Coronary", "Right Coronary"}, early.PartialExam.EligibleViews)
	require.Empty(t, early.SeriesInstanceUIDs, "they are not series a user picked")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "the candidate keeps waiting for the exam")
	require.Equal(t, []string{"early sent"}, fixture.store.states())
	recorded := fixture.store.runs[0]
	require.Equal(t, *early.ProcessingRunID, recorded.ProcessingRunID)
	require.Equal(t, []int{4, 6, 4}, []int{recorded.CompleteSeries, recorded.AnnouncedSeries, recorded.MinimumSeries}, "what the run was based on, in counts")

	// One early run: more series, or the same pass again, send nothing.
	fixture.endRun(completed, nil)
	fixture.exam(partialExam(5, 6, 0))
	fixture.store.unchanged = time.Hour
	fixture.workerPass()
	fixture.workerPass()
	fixture.requireNoModelStarted()

	// The exam is complete.
	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	final := fixture.sent()
	require.Nil(t, final.PartialExam, "the run on the complete exam is the ordinary one: it plans the phases")
	require.NotEqual(t, *early.ProcessingRunID, *final.ProcessingRunID)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	require.Equal(t, []string{"early sent"}, fixture.store.states(), "the run on the complete exam is not one on a partial exam")

	fixture.workerPass()
	fixture.requireNoModelStarted()
}

// Review B1: whatever the run on the partial exam was, the complete exam is
// run. Also when it has the very series the partial run had: the series a
// PACS did not count, and the procedure phases, are read by that run alone.
func TestTheCompleteExamIsAlwaysRun(t *testing.T) {
	for name, end := range map[string]func(*partialFixture){
		"the partial run gave a result": func(fixture *partialFixture) { fixture.endRun(completed, nil) },
		"the partial run failed": func(fixture *partialFixture) {
			fixture.endRun(entity.InferenceIngestionProcessingJobStatusFailed, nil)
		},
		"study-service did not start the partial run": func(fixture *partialFixture) {
			fixture.endRun(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// What is missing is of another modality: the complete exam has
			// no more series for the model than the partial run had.
			fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 5, 1))
			fixture.workerPass()
			require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
			end(fixture)

			fixture.exam(partialExam(4, 4, 0))
			fixture.workerPass()

			require.Nil(t, fixture.sent().PartialExam)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
			require.Len(t, fixture.state.runs, 2)
		})
	}
}

// Review B2: a run on the partial exam that could not be sent is not tried
// at every pass (each try is a run the work list shows), and the complete
// exam is run all the same.
func TestAPartialRunThatCouldNotBeSentIsNotTriedAgainAndTheCompleteExamIsRun(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	dispatcher := fixture.service.ProcessingDispatcherInterface.(dispatcherAfterThePass).guardedProcessingDispatcher
	refused := &DispatchStudyHTTPError{StatusCode: http.StatusBadRequest}
	dispatcher.dispatchErrors = []error{refused, refused, refused, refused}

	fixture.workerPass()
	require.Eventually(t, func() bool { return slices.Equal(fixture.store.states(), []string{"early failed"}) }, 2*time.Second, time.Millisecond)
	select {
	case <-fixture.dispatched:
	default:
	}
	runs := len(fixture.state.runs)

	fixture.exam(partialExam(5, 6, 0))
	fixture.workerPass()
	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Len(t, fixture.state.runs, runs, "no run is made at each pass")

	fixture.endRun(entity.InferenceIngestionProcessingJobStatusFailed, nil)
	dispatcher.dispatchErrors = nil
	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	require.Nil(t, fixture.sent().PartialExam)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
}

// Review B2: the process stopped between the claim of a run on the partial
// exam and its dispatch. The execution it left waiting is sent: as a run on
// the partial exam while the exam is not complete, as the run on the
// complete exam once it is. Nothing waits for ever.
func TestARunThatWasClaimedAndNeverSentIsSentAfterARestart(t *testing.T) {
	stopped := func(t *testing.T) *partialFixture {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
		plan, err := fixture.service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
			TenantID: "tenant-a", StudyInstanceUID: gateStudy, OnlyCandidateID: fixture.candidate.ID,
		})
		require.NoError(t, err)
		require.NoError(t, fixture.store.RecordPartialExamRun(context.Background(), repositoryTypes.PartialExamRun{
			TenantID: "tenant-a", StudyInstanceUID: gateStudy, ProcessingRunID: plan.Run.ID, CandidateID: fixture.candidate.ID,
			ModelName: fixture.job.ModelName, Origin: "early", State: "claimed", CompleteSeries: 4, AnnouncedSeries: 6, MinimumSeries: 4,
		}))
		return fixture
	}
	t.Run("just claimed: another pass sends nothing, and the complete exam waits", func(t *testing.T) {
		fixture := stopped(t)
		fixture.workerPass()
		fixture.exam(partialExam(6, 6, 0))
		fixture.workerPass()
		fixture.requireNoModelStarted()
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
		require.Len(t, fixture.state.runs, 1)
	})
	t.Run("the exam is still partial", func(t *testing.T) {
		fixture := stopped(t)
		fixture.store.abandoned = map[string]bool{fixture.store.runs[0].ProcessingRunID: true}

		fixture.workerPass()

		require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
		require.Len(t, fixture.state.runs, 1, "the run that was left is the one that is sent")
		require.Equal(t, []string{"early sent"}, fixture.store.states())
	})
	t.Run("the exam is complete", func(t *testing.T) {
		fixture := stopped(t)
		fixture.store.abandoned = map[string]bool{fixture.store.runs[0].ProcessingRunID: true}
		fixture.exam(partialExam(6, 6, 0))

		fixture.workerPass()

		require.Nil(t, fixture.sent().PartialExam, "the whole exam is sent")
		require.Len(t, fixture.state.runs, 1)
		require.Empty(t, fixture.store.states(), "it is not a run on a partial exam")
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	})
}

func TestAModelWithoutTheFactWaitsForTheWholeExam(t *testing.T) {
	for name, facts := range map[string]map[string]interface{}{
		"no fact": {"intended_use": "x"}, "facts cannot be read": nil,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPartialFixture(t, facts, partialExam(5, 6, 0))
			fixture.store.unchanged = time.Hour

			fixture.workerPass()

			fixture.requireNoModelStarted()
			require.Empty(t, fixture.state.runs)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)
		})
	}
}

// The rule has its own switch, off by default: without it, and without the
// gate, the facts are not read, the tables are not touched, nothing is sent
// and the complete exam is run as on a build without the rule.
func TestWithTheSwitchOffEveryModelWaitsForTheWholeExam(t *testing.T) {
	for name, env := range map[string][2]string{
		"the switch is not set":    {"true", ""},
		"the switch is off":        {"true", "false"},
		"the gate is off":          {"false", "true"},
		"the switch is not a bool": {"true", "yes please"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPartialFixture(t, coronaryFacts, partialExam(5, 6, 0))
			fixture.store.unchanged = time.Hour
			candidate := fixture.stored()
			t.Setenv("EXAM_COMPLETE_GATE_ENABLED", env[0])
			t.Setenv("PARTIAL_EXAM_ENABLED", env[1])

			require.False(t, partialExamEnabled())
			require.Nil(t, fixture.service.partialExamRuleOf(context.Background(), fixture.job))
			started, err := fixture.service.startPartialRun(context.Background(), fixture.job, candidate, true)
			require.NoError(t, err)
			require.False(t, started)
			wait, err := fixture.service.partialRunHoldsTheExam(context.Background(), fixture.job, candidate)
			require.NoError(t, err)
			require.False(t, wait)
			require.Empty(t, fixture.service.partialResultNote(context.Background(), fixture.job, candidate))

			require.Zero(t, fixture.factsRead)
			require.Zero(t, fixture.store.calls, "the tables of the rule are not touched")
			fixture.requireNoModelStarted()
		})
	}
	t.Run("the default is off", func(t *testing.T) {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
		require.NoError(t, os.Unsetenv("PARTIAL_EXAM_ENABLED"))
		require.False(t, partialExamEnabled())
	})
	t.Run("with the switch off the worker waits and then runs the complete exam", func(t *testing.T) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(5, 6, 0))
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")
		fixture.workerPass()
		fixture.requireNoModelStarted()
		fixture.exam(partialExam(6, 6, 0))
		fixture.workerPass()
		require.Nil(t, fixture.sent().PartialExam)
		require.Zero(t, fixture.store.calls)
	})
}

// Fewer series than the minimum, and none completes for the time the facts
// give: the model runs on what is there. Once, and the early run may follow
// when the minimum is met after all.
func TestAfterTheTimeoutAModelRunsOnTheSeriesThatAreThere(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(2, 6, 0))

	fixture.store.unchanged = 299 * time.Second
	fixture.workerPass()
	fixture.requireNoModelStarted()

	fixture.store.unchanged = 300 * time.Second
	fixture.workerPass()
	timeout := fixture.sent()
	require.Len(t, timeout.PartialExam.SeriesInstanceUIDs, 2)
	require.Equal(t, 1, timeout.PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"timeout sent"}, fixture.store.states())

	fixture.endRun(completed, nil)
	fixture.store.unchanged = time.Hour
	fixture.workerPass()
	fixture.exam(partialExam(3, 6, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()

	fixture.exam(partialExam(4, 6, 0))
	fixture.workerPass()
	require.Equal(t, 4, fixture.sent().PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"timeout sent", "early sent"}, fixture.store.states())

	fixture.endRun(completed, nil)
	fixture.exam(partialExam(5, 6, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()
}

// Review M5: the timeout is for an exam that stopped arriving. While a move
// is sent or waiting, a series is being moved, or the store has not come to
// rest, it does not fire, however long ago the last series was completed.
func TestTheTimeoutDoesNotFireWhileTheExamIsArriving(t *testing.T) {
	for name, arriving := range map[string]func(*orthancAPITypes.StudyStoredFacts){
		"a move is sent or waiting":       func(facts *orthancAPITypes.StudyStoredFacts) { facts.MovesActive = true },
		"the store has not come to rest":  func(facts *orthancAPITypes.StudyStoredFacts) { facts.Stable = false },
		"a series of the model is moving": func(facts *orthancAPITypes.StudyStoredFacts) { facts.SeriesFacts[3].Moving = true },
	} {
		t.Run(name, func(t *testing.T) {
			exam := partialExam(2, 6, 0)
			arriving(&exam)
			fixture := newPartialFixture(t, coronaryFacts, exam)
			fixture.store.unchanged = time.Hour

			fixture.workerPass()
			fixture.requireNoModelStarted()
			require.Empty(t, fixture.state.runs)

			fixture.exam(partialExam(2, 6, 0))
			fixture.workerPass()
			require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 2)
		})
	}
}

// Review M5: an exam that is being uploaded, or that cannot be compared
// with its PACS now, is not read: nothing is sent, and the time without a
// new series is not started over (nor started) by a look that saw nothing.
func TestAnExamThatCannotBeReadSendsNothingAndKeepsItsClock(t *testing.T) {
	t.Run("an upload is under way", func(t *testing.T) {
		exam := partialExam(5, 6, 0)
		exam.Upload = orthancAPITypes.UploadUnderWay
		fixture := newPartialFixture(t, coronaryFacts, exam)
		fixture.store.unchanged = time.Hour

		started, err := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), false)

		require.NoError(t, err)
		require.False(t, started)
		require.Empty(t, fixture.store.noted)
		fixture.requireNoModelStarted()
	})
	t.Run("the PACS cannot be asked", func(t *testing.T) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(5, 6, 0))
		fixture.orthanc.factsErr = errors.New("PACS_UNAVAILABLE")

		started, _ := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), false)

		require.False(t, started)
		require.Empty(t, fixture.store.noted, "a look that saw nothing does not count as no series")
		fixture.requireNoModelStarted()
	})
	t.Run("no series is described", func(t *testing.T) {
		exam := partialExam(5, 6, 0)
		exam.SeriesFacts = nil
		fixture := newPartialFixture(t, coronaryFacts, exam)

		started, err := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), false)

		require.NoError(t, err)
		require.False(t, started)
		require.Empty(t, fixture.store.noted)
	})
}

// Review M4: the retrieval failed, or the exam waited the longest time
// allowed: no run on the complete exam will follow. A model whose facts
// give a timeout runs now on what is there, and the candidate's error says
// that its result is based on a partial exam.
func TestWhenTheExamIsGivenUpTheModelRunsOnWhatIsThere(t *testing.T) {
	t.Run("the move failed", func(t *testing.T) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(2, 6, 0))
		fixture.service.OrthancQueryServiceInterface = &manualRetrievalOrthancQuery{jobs: []orthancAPITypes.GetJobResponse{{
			ID: "move-1", State: string(orthancAPITypes.JobFailure), ErrorDetails: "Failure Reported (0xc000)",
		}}}

		fixture.workerPass()

		request := fixture.sent()
		require.Len(t, request.PartialExam.SeriesInstanceUIDs, 2)
		require.Equal(t, 1, request.PartialExam.MinimumEligibleViews)
		stored := fixture.stored()
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, stored.Status)
		require.Contains(t, trimmedPointerValue(stored.LastRetrievalError), "its result is based on a partial exam")
		require.Contains(t, trimmedPointerValue(stored.LastRetrievalError), "(2 of 6 series)")
	})
	t.Run("the exam waited the longest time allowed", func(t *testing.T) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(2, 6, 0))
		candidate := fixture.stored()
		long := time.Now().Add(-examGateMaxWait() - time.Minute)
		candidate.RetrievalQueuedAt = &long
		fixture.state.candidates[candidate.ID] = candidate

		fixture.workerPass()

		require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 2)
		stored := fixture.stored()
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, stored.Status)
		require.Contains(t, trimmedPointerValue(stored.LastRetrievalError), "its result is based on a partial exam")
	})
	t.Run("a model without a timeout in its facts does not run below its minimum", func(t *testing.T) {
		facts := map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": map[string]interface{}{"minimum_series": float64(4)}}}
		fixture := newPartialFixture(t, facts, partialExam(2, 6, 0))
		candidate := fixture.stored()
		long := time.Now().Add(-examGateMaxWait() - time.Minute)
		candidate.RetrievalQueuedAt = &long
		fixture.state.candidates[candidate.ID] = candidate

		fixture.workerPass()

		fixture.requireNoModelStarted()
		require.NotContains(t, trimmedPointerValue(fixture.stored().LastRetrievalError), "partial exam")
	})
}

// study-service read the series and found too few views the model takes:
// the run did not start. It is not a failure and not a run: the same series
// are not sent again, one more series is; after three such runs the model
// waits for the whole exam.
func TestARunStudyServiceDidNotStartForWantOfViewsIsAskedAgainWithMoreSeries(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 9, 0))
	fixture.workerPass()
	fixture.sent()
	fixture.endRun(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)

	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Equal(t, []string{"early deferred"}, fixture.store.states())
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "not failed")

	fixture.exam(partialExam(5, 9, 0))
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 5)
	require.Equal(t, []string{"early deferred", "early sent"}, fixture.store.states())

	fixture.endRun(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)
	fixture.exam(partialExam(6, 9, 0))
	fixture.workerPass()
	fixture.sent()
	fixture.endRun(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)

	fixture.exam(partialExam(7, 9, 0))
	fixture.workerPass()
	fixture.exam(partialExam(8, 9, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Len(t, fixture.state.runs, 3, "not a new run for each new series, for ever")

	fixture.exam(partialExam(9, 9, 0))
	fixture.workerPass()
	require.Nil(t, fixture.sent().PartialExam)
}

// The exam completes while the early run is still the active run of the
// exam: the run on the complete exam waits for it, and is not lost.
func TestTheRunOnTheCompleteExamWaitsForTheEarlyRunToEnd(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.workerPass()
	fixture.sent()

	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status)

	fixture.endRun(completed, nil)
	fixture.workerPass()
	require.Nil(t, fixture.sent().PartialExam)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
}

// The run on the complete exam waits for a partial run of the run that is
// active, and for no other: the partial run of a run that ended holds
// nothing of the next one (a reprocess asked meanwhile), which would
// otherwise wait for itself.
func TestAPartialRunOfARunThatEndedDoesNotHoldTheNextRun(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
	fixture.endRun(completed, nil)

	// A reprocess is asked: a new run, active, with the model's execution.
	_, err := fixture.reprocess()
	require.NoError(t, err)
	require.Len(t, fixture.state.runs, 2)
	fixture.exam(partialExam(6, 6, 0))
	retrievalNotBefore.Clear()
	fixture.workerPass()

	require.Nil(t, fixture.sent().PartialExam, "the run on the complete exam was held by the partial run of the run before")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
}

// A series a move still works on is not sent, wholly stored or not; and
// while the viewer runs the model, no partial run is made.
func TestAPartialRunLeavesOutMovingSeriesAndWaitsForAViewerRun(t *testing.T) {
	moving := partialExam(5, 6, 0)
	moving.SeriesFacts[4].Moving = true
	fixture := newPartialFixture(t, coronaryFacts, moving)
	fixture.state.viewerRunsModel = map[string]bool{fixture.job.ModelName: true}
	fixture.state.viewerRunsModelBeforePlan = true

	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Empty(t, fixture.state.runs)

	fixture.state.viewerRunsModel = nil
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
}

// The record is written before anything is sent: a run whose record cannot
// be written is not sent, and its claim is given back.
func TestARunThatCannotBeRecordedIsNotSent(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.store.recordErr = errors.New("DATABASE_ERROR")

	started, err := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), false)

	require.EqualError(t, err, "DATABASE_ERROR")
	require.False(t, started)
	fixture.requireNoModelStarted()
	require.Empty(t, fixture.state.sentClaims)
}

// Review M8: the facts are read from the container the model runs in now
// (the registration), not from the one the job was created with; and a read
// the caller abandoned is not kept as "no rule".
func TestTheRuleIsReadFromTheModelsCurrentContainer(t *testing.T) {
	fixture, _ := partialViewerFixture(t, coronaryFacts, partialAngiogram(4, 6))
	var asked []string
	fixture.service.ModelFacts = func(ctx context.Context, job entity.InferenceIngestionJob) (map[string]interface{}, error) {
		asked = append(asked, job.ContainerID)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return coronaryFacts, nil
	}
	// The registration was deployed again, in another container.
	registration := &fixture.query.models[0]
	registration.Deployment = &entity.InferenceModelDeployment{
		ContainerID: registration.ContainerID, ImageReference: registration.DockerImage, ArtifactModelID: "deepcoro-jepa", ModelVersion: "1.3.0",
	}
	job := entity.InferenceIngestionJob{
		TenantID: "tenant-a", ModelID: "registration-1", ContainerID: "container-of-an-older-deployment", ModelName: "DeepCORO-JEPA", ModelVersion: "1.3.0",
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Nil(t, fixture.service.partialExamRuleOf(cancelled, job))
	rule := fixture.service.partialExamRuleOf(context.Background(), job)

	require.NotNil(t, rule, "the abandoned read was not kept: %v", asked)
	require.Equal(t, []string{"container-1", "container-1"}, asked)

	job.ModelID = "a-registration-that-is-gone"
	require.Nil(t, fixture.service.partialExamRuleOf(context.Background(), job), "no current container: the whole exam")
}

// Review M6: a run on a partial exam that study-service did not start is
// the status of the exam for whoever has it open, and a notification (bell,
// toast) for nobody: the model will run on a fuller exam.
func TestARunThatWasNotStartedOnAPartialExamNotifiesNobody(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.workerPass()
	request := fixture.sent()
	skipped := entity.InferenceIngestionProcessingJob{
		CandidateID: fixture.candidate.ID, ModelName: fixture.job.ModelName,
		Status: entity.InferenceIngestionProcessingJobStatusSkipped, SkipReasonCode: &notMet,
	}
	transition := repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
		Run:       entity.InferenceIngestionProcessingRun{ID: *request.ProcessingRunID, TenantID: "tenant-a", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
		Execution: skipped,
	}

	require.True(t, fixture.service.deferredPartialRun(context.Background(), transition))

	other := transition
	other.Run.ID = "the-run-on-the-complete-exam"
	require.False(t, fixture.service.deferredPartialRun(context.Background(), other), "a run on the whole exam notifies as before")
	done := transition
	done.Execution.Status, done.Execution.SkipReasonCode = completed, nil
	require.False(t, fixture.service.deferredPartialRun(context.Background(), done), "a result notifies as before")
	asked := transition
	asked.Run.RunTrigger = entity.InferenceIngestionProcessingRunTriggerViewerRequest
	require.False(t, fixture.service.deferredPartialRun(context.Background(), asked), "the user who asked is told")
	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	require.False(t, fixture.service.deferredPartialRun(context.Background(), transition))

	quiet := serviceTypes.WorklistNotification{Trigger: entity.InferenceIngestionProcessingRunTriggerAuto, Audience: serviceTypes.WorklistNotificationAudience{Resolved: true}}
	require.False(t, quiet.ShouldNotify(serviceTypes.WorklistNotificationViewer{UserID: "admin-a", IsAdmin: true}))
}

// The run detail, the history, the latest results and the work list of an
// exam say which results are based on a partial exam, in counts; nothing is
// said, or read, with the switch off.
func TestTheResultOfARunOnAPartialExamSaysSo(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	marks := &partialMarks{marks: []repositoryTypes.PartialExamMark{
		{StudyInstanceUID: gateStudy, ProcessingRunID: "run-early", CandidateID: "candidate-a", ModelName: "EchoModel", Origin: "early", CompleteSeries: 4, AnnouncedSeries: 6, MinimumSeries: 4},
	}}
	service := &InferenceQueryService{PartialExamMarks: marks}
	require.Nil(t, (&InferenceQueryService{}).partialExamMarks(context.Background(), "tenant-a", []string{gateStudy}))

	results := service.partialExamResults(context.Background(), "tenant-a", gateStudy)

	require.Equal(t, []serviceTypes.PartialExamResult{{ModelName: "EchoModel", Stage: "early", CompleteSeries: 4, AnnouncedSeries: 6, MinimumSeries: 4}},
		results["run-early"])
	require.Empty(t, results["run-final"], "the run on the complete exam carries no mark")
	require.Equal(t, [][]string{{gateStudy}}, marks.asked)
	encoded, err := json.Marshal(serviceTypes.ProcessingRunDetail{PartialExam: results["run-early"]})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"partialExam":[{"modelName":"EchoModel","stage":"early","completeSeries":4,"announcedSeries":6,"minimumSeries":4}]`)
	plain, err := json.Marshal(serviceTypes.ProcessingRunDetail{})
	require.NoError(t, err)
	require.NotContains(t, string(plain), "partialExam")
	// The latest result of a model and the work list row carry it too.
	latest, err := json.Marshal(serviceTypes.StudyLatestModelResult{PartialExam: &results["run-early"][0]})
	require.NoError(t, err)
	require.Contains(t, string(latest), `"partialExam":{"modelName":"EchoModel","stage":"early","completeSeries":4,"announcedSeries":6,"minimumSeries":4}`)
	row, err := json.Marshal(serviceTypes.WorklistStudyStatus{PartialExam: true})
	require.NoError(t, err)
	require.Contains(t, string(row), `"partialExam":true`)
	for _, unmarked := range []interface{}{serviceTypes.StudyLatestModelResult{}, serviceTypes.WorklistStudyStatus{}} {
		plain, err = json.Marshal(unmarked)
		require.NoError(t, err)
		require.NotContains(t, string(plain), "partialExam")
	}

	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	require.Empty(t, service.partialExamResults(context.Background(), "tenant-a", gateStudy))
	require.Len(t, marks.asked, 1, "not read with the switch off")
}

type partialMarks struct {
	marks []repositoryTypes.PartialExamMark
	asked [][]string
}

func (repository *partialMarks) ListPartialExamMarks(_ context.Context, _ string, studies []string) ([]repositoryTypes.PartialExamMark, error) {
	repository.asked = append(repository.asked, studies)
	return repository.marks, nil
}

// An exam of the viewer fixture's modality, some series wholly stored.
func partialAngiogram(complete, announced int) orthancAPITypes.StudyStoredFacts {
	facts := partialExam(complete, announced, 0)
	for index := range facts.SeriesFacts {
		facts.SeriesFacts[index].Modality = "XA"
	}
	return facts
}

func partialViewerFixture(t *testing.T, modelFacts map[string]interface{}, exam orthancAPITypes.StudyStoredFacts) (*viewerRunFixture, *fakePartialRuns) {
	t.Helper()
	partialExamRules.Clear()
	t.Cleanup(partialExamRules.Clear)
	fixture, _ := gatedViewerRunFixture(t, exam)
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	store := &fakePartialRuns{}
	fixture.service.PartialExamRuns = store
	fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.noted = append(store.noted, -1) // a read of the facts
		return modelFacts, nil
	}
	return fixture, store
}

// A run a user starts without picking series follows the model's rule: on
// an exam that is not complete it is sent on the wholly stored series when
// there are as many as the model needs, and it is recorded as a run on a
// partial exam (review B3: its result is marked like that of any other).
func TestAViewerRunWithoutPickedSeriesFollowsTheModelsRule(t *testing.T) {
	fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(4, 6))

	result, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	request := <-fixture.dispatchCalls
	require.NotNil(t, request.PartialExam)
	require.Len(t, request.PartialExam.SeriesInstanceUIDs, 4, "the wholly stored series, and no other")
	require.Equal(t, 4, request.PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"Left Coronary", "Right Coronary"}, request.PartialExam.EligibleViews)
	require.Empty(t, request.SeriesInstanceUIDs, "not series the user picked: no phase is asked for them")
	require.Equal(t, []string{"viewer sent"}, store.states())
	recorded := store.runs[0]
	require.Equal(t, result.Run.ID, recorded.ProcessingRunID)
	require.Equal(t, result.Execution.CandidateID, recorded.CandidateID)
	require.Equal(t, []int{4, 6, 4}, []int{recorded.CompleteSeries, recorded.AnnouncedSeries, recorded.MinimumSeries})
}

// A run whose record cannot be written is not sent: its result could not
// be marked.
func TestAViewerRunOnAPartialExamThatCannotBeRecordedIsNotSent(t *testing.T) {
	fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(4, 6))
	store.recordErr = errors.New("DATABASE_ERROR")

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.EqualError(t, err, "DATABASE_ERROR")
	require.Empty(t, fixture.dispatchCalls)
}

func TestAViewerRunIsRefusedWithTheSeriesNeededAndStored(t *testing.T) {
	fixture, _ := partialViewerFixture(t, coronaryFacts, partialAngiogram(3, 6))

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	var refusal *serviceTypes.NotEnoughSeriesStoredError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, serviceTypes.NotEnoughSeriesStoredError{Needed: 4, Stored: 3}, *refusal)
	require.EqualError(t, err, "NOT_ENOUGH_SERIES_STORED")
	require.Empty(t, fixture.plans)
	require.Empty(t, fixture.dispatchCalls)
}

// Review M7: the last image landed between the look that refused the run
// and the look that counts the series: the exam is complete, and the run
// goes on as a run on the whole exam instead of a refusal.
func TestAViewerRunOnAnExamThatBecameCompleteMeanwhileIsARunOnTheWholeExam(t *testing.T) {
	fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(3, 6))
	orthanc := fixture.service.OrthancCommandServiceInterface.(*gateOrthanc)
	orthanc.facts = []orthancAPITypes.StudyStoredFacts{partialAngiogram(3, 6), partialAngiogram(6, 6)}

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	request := <-fixture.dispatchCalls
	require.Nil(t, request.PartialExam)
	require.Empty(t, store.states(), "not a run on a partial exam")
}

// Review M7: the run is for one modality. Series of another modality the
// model also takes are neither counted towards its minimum nor sent.
func TestAViewerRunCountsTheSeriesOfTheModalityItIsFor(t *testing.T) {
	exam := partialAngiogram(3, 6)
	for index := range 2 {
		exam.SeriesFacts = append(exam.SeriesFacts, orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("1.2.826.0.1.3680043.8.498.99990001008%d", index+1), Modality: "US",
			Announced: 10, Counted: true, Stored: 10, Complete: true,
		})
	}
	fixture, _ := partialViewerFixture(t, coronaryFacts, exam)
	fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).info.SupportedDicomModalities = []string{"XA", "US"}
	input := viewerRunInput()
	input.Modality = "XA"

	_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

	var refusal *serviceTypes.NotEnoughSeriesStoredError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, serviceTypes.NotEnoughSeriesStoredError{Needed: 4, Stored: 3}, *refusal, "the two series of the other modality are not counted")
	require.Empty(t, fixture.dispatchCalls)
}

// A model without the fact, and a run on picked series, are refused as
// before on an exam that is not complete; the timeout is not for a run a
// user asks.
func TestAViewerRunOfAModelWithoutTheFactAndARunOnPickedSeriesAreAsBefore(t *testing.T) {
	t.Run("no fact", func(t *testing.T) {
		fixture, _ := partialViewerFixture(t, nil, partialAngiogram(5, 6))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, fixture.plans)
	})
	t.Run("the switch is off", func(t *testing.T) {
		fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(5, 6))
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, store.noted, "the facts are not read")
		require.Zero(t, store.calls)
	})
	t.Run("picked series that are not all stored", func(t *testing.T) {
		exam := partialAngiogram(5, 6)
		fixture, store := partialViewerFixture(t, coronaryFacts, exam)
		input := viewerRunInput()
		input.SeriesInstanceUIDs, input.RunPhase = []string{exam.SeriesFacts[5].SeriesInstanceUID}, "diagnostic"

		_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, store.noted, "the rule is for a run without picked series")
	})
	t.Run("an upload under way is not a partial exam", func(t *testing.T) {
		exam := partialAngiogram(5, 6)
		exam.Upload = orthancAPITypes.UploadUnderWay
		fixture, store := partialViewerFixture(t, coronaryFacts, exam)

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyStillBeingUploaded)
		require.Empty(t, store.noted, "refused before the model and its facts are asked")
	})
}
