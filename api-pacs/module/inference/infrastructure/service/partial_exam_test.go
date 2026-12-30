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
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/dockerinference"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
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
		reason              string
		minimum             int
	}{
		"four of six complete: early":                      {4, 6, partialExamState{}, "early", 4},
		"three of six: waits":                              {3, 6, partialExamState{}, "", 0},
		"three of six, quiet for the timeout: timeout run": {3, 6, quiet, "timeout", 1},
		"none complete, quiet: nothing to run on":          {0, 6, quiet, "", 0},
		"quiet for less than the timeout":                  {3, 6, with(quiet, func(s *partialExamState) { s.Unchanged -= time.Second }), "", 0},
		// The timeout is for an exam that stopped arriving.
		"no new complete series, but the exam is arriving":    {3, 6, with(quiet, func(s *partialExamState) { s.Quiet = false }), "", 0},
		"the exam is given up: what is there is run now":      {3, 6, partialExamState{Closing: true}, "closing", 1},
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
			reason, minimum, ok := decidePartialRun(rule, tc.complete, tc.announced, tc.state)
			require.Equal(t, tc.reason, reason)
			require.Equal(t, tc.minimum, minimum)
			require.Equal(t, tc.reason != "", ok)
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

// fakePartialRuns is the store of migration 000035 in memory. It keeps
// nothing of a run but what the real one keeps: the coverage an execution
// took when it was sent. Everything else is read from the executions.
type fakePartialRuns struct {
	mu sync.Mutex
	// all lists every execution there is (those of the fixture).
	all func() []entity.InferenceIngestionProcessingJob
	// taken: the coverage an execution took at its dispatch, by run,
	// candidate and model.
	taken map[string]entity.ExamCoverage
	// unchanged is what NotePartialExamProgress answers; noted counts its calls.
	unchanged time.Duration
	noted     []int
	calls     int
	// writes counts the coverages given to an execution.
	writes  int
	takeErr error
	// standingErr is what PartialRunStanding answers, when set.
	standingErr error
	// rules: the block kept of a container, with the version it was read from.
	rules map[string][2]string
}

func partialExecutionKey(runID, candidateID, modelName string) string {
	return runID + "/" + candidateID + "/" + modelName
}

// coverageOf is what the execution says now. The caller holds the lock.
func (store *fakePartialRuns) coverageOf(execution entity.InferenceIngestionProcessingJob) *entity.ExamCoverage {
	if taken, ok := store.taken[partialExecutionKey(trimmedPointerValue(execution.ProcessingRunID), execution.CandidateID, execution.ModelName)]; ok {
		return &taken
	}
	return execution.ExamCoverage
}

func (store *fakePartialRuns) TakeExecutionExamCoverage(_ context.Context, _, processingRunID, candidateID, modelName string, proposed entity.ExamCoverage, fillEmpty bool) (*entity.ExamCoverage, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	if store.takeErr != nil {
		return nil, store.takeErr
	}
	for _, execution := range store.all() {
		if trimmedPointerValue(execution.ProcessingRunID) != processingRunID || execution.CandidateID != candidateID || execution.ModelName != modelName {
			continue
		}
		stored := store.coverageOf(execution)
		if stored.IsUnknown() || (stored == nil && fillEmpty) {
			if store.taken == nil {
				store.taken = map[string]entity.ExamCoverage{}
			}
			store.taken[partialExecutionKey(processingRunID, candidateID, modelName)] = proposed
			store.writes++
			return &proposed, nil
		}
		return stored, nil
	}
	if !fillEmpty {
		return nil, nil
	}
	return nil, errors.New(apiError.MissingRecord)
}

// PartialRunStanding is the rule of the work list read, on the fixture's
// executions: the other runs of the exam, on a part of it or not.
func (store *fakePartialRuns) PartialRunStanding(_ context.Context, _, _, processingRunID string) (bool, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	if store.standingErr != nil {
		return false, false, store.standingErr
	}
	onAPart, gave := map[string]bool{}, map[string]bool{}
	for _, execution := range store.all() {
		runID := trimmedPointerValue(execution.ProcessingRunID)
		if runID == processingRunID {
			continue
		}
		coverage := store.coverageOf(execution)
		part := entity.IsPartialExamRunID(runID) || (coverage.IsProvisional() &&
			!(coverage.IsUnknown() && execution.Status == entity.InferenceIngestionProcessingJobStatusPending))
		onAPart[runID] = onAPart[runID] || part
		gave[runID] = gave[runID] || execution.Status == entity.InferenceIngestionProcessingJobStatusCompleted
	}
	whole, partialResult := false, false
	for runID, part := range onAPart {
		whole = whole || !part
		partialResult = partialResult || (part && gave[runID])
	}
	return whole, partialResult, nil
}

func (store *fakePartialRuns) ListPartialExamExecutions(_ context.Context, _, candidateID, modelName string) ([]repositoryTypes.PartialExamExecution, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	executions := store.all()
	slices.SortFunc(executions, func(a, b entity.InferenceIngestionProcessingJob) int { return a.CreatedAt.Compare(b.CreatedAt) })
	listed := []repositoryTypes.PartialExamExecution{}
	for _, execution := range executions {
		runID := trimmedPointerValue(execution.ProcessingRunID)
		if execution.CandidateID != candidateID || execution.ModelName != modelName || !entity.IsPartialExamRunID(runID) {
			continue
		}
		skip := ""
		if execution.SkipReasonCode != nil {
			skip = string(*execution.SkipReasonCode)
		}
		listed = append(listed, repositoryTypes.PartialExamExecution{
			ExecutionID: execution.ID, ProcessingRunID: runID, ExamCoverage: store.coverageOf(execution),
			Status: string(execution.Status), SkipReasonCode: skip, Sent: execution.StudyServiceJobID != nil,
		})
	}
	return listed, nil
}

func (store *fakePartialRuns) WholeExamExecutionExists(_ context.Context, _, _, modelName string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	for _, execution := range store.all() {
		coverage := store.coverageOf(execution)
		if execution.ModelName != modelName || entity.IsPartialExamRunID(trimmedPointerValue(execution.ProcessingRunID)) ||
			(coverage.IsProvisional() && !coverage.IsUnknown()) {
			continue
		}
		switch execution.Status {
		case entity.InferenceIngestionProcessingJobStatusPending, entity.InferenceIngestionProcessingJobStatusQueued,
			entity.InferenceIngestionProcessingJobStatusRunning, entity.InferenceIngestionProcessingJobStatusCompleted:
			return true, nil
		}
	}
	return false, nil
}

func (store *fakePartialRuns) PartialExamJobIDs(_ context.Context, _, _, modelName string) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	jobIDs := []string{}
	for _, execution := range store.all() {
		if execution.ModelName == modelName && execution.StudyServiceJobID != nil && store.coverageOf(execution).IsProvisional() {
			jobIDs = append(jobIDs, *execution.StudyServiceJobID)
		}
	}
	return jobIDs, nil
}

func (store *fakePartialRuns) NotePartialExamProgress(_ context.Context, _, _, _ string, completeSeries int) (time.Duration, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	store.noted = append(store.noted, completeSeries)
	return store.unchanged, nil
}

func (store *fakePartialRuns) SavePartialExamRule(_ context.Context, containerID, modelVersion string, block []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	if store.rules == nil {
		store.rules = map[string][2]string{}
	}
	store.rules[containerID] = [2]string{modelVersion, string(block)}
	return nil
}

func (store *fakePartialRuns) LoadPartialExamRule(_ context.Context, containerID string) (string, []byte, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.calls++
	kept, found := store.rules[containerID]
	return kept[0], []byte(kept[1]), found, nil
}

// touched is the number of calls made to the store.
func (store *fakePartialRuns) touched() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.calls
}

// coverageDispatcher is study-service as the contract has it: every run it
// is sent is a job of its own, and its answer says the coverage it was
// sent. In a worker fixture it sends once the pass that asked has ended:
// the fixture's state is not made for two writers.
type coverageDispatcher struct {
	*guardedProcessingDispatcher
	pass *sync.RWMutex
	mu   sync.Mutex
	jobs int
	// answer changes what study-service answers.
	answer func(request serviceTypes.DispatchStudyRequest, response serviceTypes.DispatchStudyResponse) serviceTypes.DispatchStudyResponse
}

func (dispatcher *coverageDispatcher) DispatchStudy(ctx context.Context, request serviceTypes.DispatchStudyRequest) (serviceTypes.DispatchStudyResponse, error) {
	if dispatcher.pass != nil {
		dispatcher.pass.RLock()
		dispatcher.pass.RUnlock() //nolint:staticcheck // waits for the pass, holds nothing
	}
	response, err := dispatcher.guardedProcessingDispatcher.DispatchStudy(ctx, request)
	if err != nil {
		return response, err
	}
	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	dispatcher.jobs++
	response.JobID = fmt.Sprintf("study-job-%d", dispatcher.jobs)
	response.ExamCoverage = request.ExamCoverage
	if dispatcher.answer != nil {
		response = dispatcher.answer(request, response)
	}
	return response, nil
}

type partialFixture struct {
	received int // dispatches that sent() has returned
	*gateFixture
	store      *fakePartialRuns
	dispatcher *coverageDispatcher
	factsRead  int
	// pass is held while a pass of the worker runs.
	pass *sync.RWMutex
}

// workerPass is one pass of the worker on the fixture's candidate.
func (fixture *partialFixture) workerPass() {
	fixture.t.Helper()
	fixture.pass.Lock()
	defer fixture.pass.Unlock()
	fixture.gateFixture.workerPass()
}

func newPartialFixture(t *testing.T, modelFacts map[string]interface{}, exam orthancAPITypes.StudyStoredFacts) *partialFixture {
	t.Helper()
	partialExamRules.Clear()
	t.Cleanup(partialExamRules.Clear)
	fixture := &partialFixture{gateFixture: newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, exam), store: &fakePartialRuns{}, pass: &sync.RWMutex{}}
	fixture.dispatcher = &coverageDispatcher{
		guardedProcessingDispatcher: fixture.service.ProcessingDispatcherInterface.(*guardedProcessingDispatcher), pass: fixture.pass,
	}
	fixture.service.ProcessingDispatcherInterface = fixture.dispatcher
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	t.Setenv("PARTIAL_EXAM_AUTOMATIC_RUNS", "true")
	fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		fixture.factsRead++
		return modelFacts, nil
	}
	fixture.store.all = func() []entity.InferenceIngestionProcessingJob {
		executions := make([]entity.InferenceIngestionProcessingJob, 0, len(fixture.state.executions))
		for _, execution := range fixture.state.executions {
			executions = append(executions, execution)
		}
		return executions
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

// sent waits for one dispatch and for its claim to be completed.
func (fixture *partialFixture) sent() serviceTypes.DispatchStudyRequest {
	fixture.t.Helper()
	var request serviceTypes.DispatchStudyRequest
	select {
	case request = <-fixture.dispatched:
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("nothing was sent")
	}
	// Counted over the whole test: the claim may be completed before this is called.
	fixture.received++
	require.Eventually(fixture.t, func() bool {
		fixture.state.claimMu.Lock()
		defer fixture.state.claimMu.Unlock()
		return len(fixture.state.sentClaims) >= fixture.received
	}, 2*time.Second, time.Millisecond)
	return request
}

// notSent waits for one dispatch that study-service refused, and for its
// claim to be given back.
func (fixture *partialFixture) notSent() serviceTypes.DispatchStudyRequest {
	fixture.t.Helper()
	var request serviceTypes.DispatchStudyRequest
	select {
	case request = <-fixture.dispatched:
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("nothing was tried")
	}
	require.Eventually(fixture.t, func() bool {
		fixture.state.claimMu.Lock()
		defer fixture.state.claimMu.Unlock()
		return len(fixture.state.claims) == len(fixture.state.sentClaims)
	}, 2*time.Second, time.Millisecond)
	return request
}

// endRuns ends the runs of the exam that are open, with their executions in status.
func (fixture *partialFixture) endRuns(status entity.InferenceIngestionProcessingJobStatus, skip *entity.InferenceIngestionProcessingJobSkipReasonCode) {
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

// partialRuns lists the runs on a part of the exam as "reason read/announced", oldest first.
func (fixture *partialFixture) partialRuns() []string {
	fixture.t.Helper()
	executions, err := fixture.store.ListPartialExamExecutions(context.Background(), "tenant-a", fixture.candidate.ID, fixture.job.ModelName)
	require.NoError(fixture.t, err)
	listed := []string{}
	for _, execution := range executions {
		listed = append(listed, fmt.Sprintf("%s %d/%d", execution.ExamCoverage.Reason, *execution.ExamCoverage.SeriesRead, *execution.ExamCoverage.SeriesAnnounced))
	}
	return listed
}

// executionOfRun is the one execution of a run, as stored, with the
// coverage it took at its dispatch.
func (fixture *partialFixture) executionOfRun(runID string) entity.InferenceIngestionProcessingJob {
	fixture.t.Helper()
	for _, execution := range fixture.state.executions {
		if trimmedPointerValue(execution.ProcessingRunID) == runID {
			fixture.store.mu.Lock()
			execution.ExamCoverage = fixture.store.coverageOf(execution)
			fixture.store.mu.Unlock()
			return execution
		}
	}
	fixture.t.Fatalf("run %s has no execution", runID)
	return entity.InferenceIngestionProcessingJob{}
}

func seriesCount(n int) *int { return &n }

func partialCoverage(read, announced int, reason string) *entity.ExamCoverage {
	return &entity.ExamCoverage{Kind: entity.ExamCoveragePartial, SeriesRead: &read, SeriesAnnounced: &announced, Reason: reason}
}

var (
	completed    = entity.InferenceIngestionProcessingJobStatusCompleted
	notMet       = entity.InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet
	wholeCovered = entity.ExamCoverage{Kind: entity.ExamCoverageWhole, Reason: entity.ExamCoverageReasonCompleteExam}
)

// The one rule of finality (review: every lost answer, restart or surface
// that was not listed made a result final). Nothing stored: made with the
// rule off, final as before. Anything stored that does not say "whole",
// readable or not: provisional.
func TestAResultIsFinalOnlyIfItsExecutionSaysWhole(t *testing.T) {
	var none *entity.ExamCoverage
	require.False(t, none.IsProvisional(), "made with the rule off")
	require.False(t, (&entity.ExamCoverage{Kind: "whole", Reason: "complete_exam"}).IsProvisional())
	for _, provisional := range []*entity.ExamCoverage{
		entity.UnknownExamCoverage(), partialCoverage(4, 6, "early"), {Kind: "Whole"}, {Kind: ""}, {Kind: "complete"},
	} {
		require.True(t, provisional.IsProvisional(), "%+v", provisional)
	}
	// What cannot be read from the database is not taken for a whole exam.
	for _, stored := range []string{`{"kind":"whole "}`, `{}`, `null`, `[]`, `not json`, `{"kind":"partial"}`} {
		var read entity.ExamCoverage
		require.NoError(t, read.Scan([]byte(stored)))
		require.True(t, read.IsProvisional(), stored)
	}
	var read entity.ExamCoverage
	require.NoError(t, read.Scan(`{"kind":"whole","series_read":null,"series_announced":null,"reason":"complete_exam"}`))
	require.Equal(t, wholeCovered, read)
	stored, err := (*partialCoverage(4, 6, "early")).Value()
	require.NoError(t, err)
	require.JSONEq(t, `{"kind":"partial","series_read":4,"series_announced":6,"reason":"early"}`, stored.(string))

	// What a result is shown with: the execution is the record, and a job
	// that says it ran on a part of the exam is provisional even when the
	// execution says nothing (it was made with the rule off) or is missing.
	whole := wholeCovered
	partialJob := &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "early"}
	require.Nil(t, entity.ShownExamCoverage(nil, nil))
	require.True(t, entity.ShownExamCoverage(nil, partialJob).IsProvisional())
	require.True(t, entity.ShownExamCoverage(&whole, partialJob).IsProvisional())
	require.True(t, entity.ShownExamCoverage(partialCoverage(4, 6, "early"), &entity.ExamCoverageWire{Kind: "whole"}).IsProvisional(), "the execution is the record")
	require.True(t, entity.ShownExamCoverage(entity.UnknownExamCoverage(), nil).IsProvisional())
	require.True(t, entity.ShownExamCoverage(nil, &entity.ExamCoverageWire{Kind: "?"}).IsProvisional())
	require.False(t, entity.ShownExamCoverage(&whole, &entity.ExamCoverageWire{Kind: "whole"}).IsProvisional())
	require.False(t, entity.ShownExamCoverage(nil, &entity.ExamCoverageWire{Kind: "whole"}).IsProvisional())

	// An execution is born provisional while the rule is on, and without
	// anything while it is off.
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	require.True(t, examCoverageAtBirth().IsUnknown())
	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	require.Nil(t, examCoverageAtBirth())
}

// The model runs once its minimum is met, on the wholly stored series only,
// as a run of its own; and the complete exam is run as a new run and a new
// job, whatever became of the first.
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
	require.Equal(t, &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "early"}, early.ExamCoverage,
		"study-service is told what the run is sent of its exam")
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "the candidate keeps waiting for the exam")

	// Review B2: a run of its own, with the one model, that is not the
	// exam's study-wide run.
	earlyRun := fixture.state.runs[*early.ProcessingRunID]
	require.True(t, earlyRun.IsPartialExam())
	require.Equal(t, entity.InferenceIngestionProcessingRunTriggerAuto, earlyRun.RunTrigger)
	require.Equal(t, serviceTypes.DispatchStudyIntentManualReprocess, early.DispatchIntent, "sent as the run of its own execution")
	require.Equal(t, fixture.executionOfRun(earlyRun.ID).ID, *early.ProcessingExecutionID)
	_, err := fixture.state.SelectActiveProcessingRun(context.Background(), "tenant-a", gateStudy)
	require.EqualError(t, err, apiError.MissingRecord, "the exam has no study-wide run yet")
	require.Equal(t, []string{"early 4/6"}, fixture.partialRuns())

	// One early run: more series, or the same pass again, send nothing.
	fixture.endRuns(completed, nil)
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
	require.Equal(t, &entity.ExamCoverageWire{Kind: "whole", Reason: "complete_exam"}, final.ExamCoverage)
	require.NotEqual(t, serviceTypes.DispatchStudyIntentManualReprocess, final.DispatchIntent, "the automatic run of the exam")
	require.NotEqual(t, *early.ProcessingRunID, *final.ProcessingRunID)
	require.False(t, entity.IsPartialExamRunID(*final.ProcessingRunID))
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
	require.Equal(t, []string{"early 4/6"}, fixture.partialRuns(), "the run on the complete exam is not one on a partial exam")
	// Two jobs, each with the coverage of its run, stored on its execution.
	earlyExecution, finalExecution := fixture.executionOfRun(*early.ProcessingRunID), fixture.executionOfRun(*final.ProcessingRunID)
	require.NotEqual(t, *earlyExecution.StudyServiceJobID, *finalExecution.StudyServiceJobID)
	require.Equal(t, partialCoverage(4, 6, "early"), earlyExecution.ExamCoverage)
	require.Equal(t, &wholeCovered, finalExecution.ExamCoverage)

	fixture.workerPass()
	fixture.requireNoModelStarted()
}

// Review B1: a run on a part of the exam says so from the moment it
// exists, in the row that creates it. Whatever is lost afterwards (the
// answer of study-service, the process, a callback that comes before the
// answer is recorded), it never reads as a run on the whole exam.
func TestARunOnAPartialExamSaysSoBeforeAnythingIsSent(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	// study-service did not take the run: nothing came back.
	fixture.dispatcher.dispatchErrors = []error{&DispatchStudyHTTPError{StatusCode: http.StatusBadRequest}}

	fixture.workerPass()
	request := fixture.notSent()

	stored := fixture.state.executions[fixture.executionOfRun(*request.ProcessingRunID).ID]
	require.Equal(t, partialCoverage(4, 6, "early"), stored.ExamCoverage, "written with the execution, not after its dispatch")
	require.True(t, stored.ExamCoverage.IsProvisional())
	fixture.store.mu.Lock()
	require.Empty(t, fixture.store.taken, "nothing was written beside the execution")
	fixture.store.mu.Unlock()

	// The execution of a run on the whole exam is provisional until it is
	// sent, and takes its coverage once.
	plan, err := fixture.state.CreateProcessingRunPlan(context.Background(), repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-whole", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
		Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
			ID: "execution-whole", CandidateID: fixture.candidate.ID, ModelName: fixture.job.ModelName, ExamCoverage: examCoverageAtBirth(),
		}},
	})
	require.NoError(t, err)
	require.True(t, plan.Executions[0].ExamCoverage.IsProvisional())
	coverage, _, err := fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, "run-whole", dispatchSelection{})
	require.NoError(t, err)
	require.Equal(t, &wholeCovered, coverage)
	// Said once: what an execution was sent is never changed afterwards.
	again, err := fixture.store.TakeExecutionExamCoverage(context.Background(), "tenant-a", "run-whole", fixture.candidate.ID, fixture.job.ModelName, *partialCoverage(1, 2, "timeout"), true)
	require.NoError(t, err)
	require.Equal(t, &wholeCovered, again)
	// Series a user picked are a run on what was asked: whole.
	picked, _, err := fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, "run-whole", dispatchSelection{SeriesInstanceUIDs: []string{"1.2.3"}})
	require.NoError(t, err)
	require.Equal(t, &wholeCovered, picked, "already taken")

	// An execution is never sent as another kind of run than it was
	// planned as, and never without its coverage.
	_, _, err = fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, "run-whole",
		dispatchSelection{PartialExam: &serviceTypes.PartialExamDispatch{SeriesInstanceUIDs: []string{"1.2.3"}}})
	require.ErrorIs(t, err, errExamCoverageMismatch)
	_, _, err = fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, *request.ProcessingRunID, dispatchSelection{})
	require.ErrorIs(t, err, errExamCoverageMismatch, "a run planned on a part of the exam is not sent as a run on the whole of it")
	fixture.store.takeErr = errors.New(apiError.DatabaseError)
	_, _, err = fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, "run-whole", dispatchSelection{})
	require.ErrorContains(t, err, apiError.DatabaseError)
}

// Review B2: whatever the run on the partial exam was, and while it still
// runs, the complete exam is run: as a new run, never waiting for the
// first, and as a new job.
func TestTheCompleteExamIsAlwaysRun(t *testing.T) {
	for name, end := range map[string]func(*partialFixture){
		"the partial run gave a result": func(fixture *partialFixture) { fixture.endRuns(completed, nil) },
		"the partial run failed": func(fixture *partialFixture) {
			fixture.endRuns(entity.InferenceIngestionProcessingJobStatusFailed, nil)
		},
		"study-service did not start the partial run": func(fixture *partialFixture) {
			fixture.endRuns(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)
		},
		"the partial run is still running": func(*partialFixture) {},
	} {
		t.Run(name, func(t *testing.T) {
			// What is missing is of another modality: the complete exam has
			// no more series for the model than the partial run had.
			fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 5, 1))
			fixture.workerPass()
			early := fixture.sent()
			require.Len(t, early.PartialExam.SeriesInstanceUIDs, 4)
			end(fixture)

			fixture.exam(partialExam(4, 4, 0))
			fixture.workerPass()

			final := fixture.sent()
			require.Nil(t, final.PartialExam)
			require.Equal(t, "whole", final.ExamCoverage.Kind)
			require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
			require.Len(t, fixture.state.runs, 2)
			require.NotEqual(t, *fixture.executionOfRun(*early.ProcessingRunID).StudyServiceJobID, *fixture.executionOfRun(*final.ProcessingRunID).StudyServiceJobID)
		})
	}
}

// Review B2: the job that answers the run on the whole exam is checked to
// be that run's: of the kind that was sent, and not the job of a run on a
// part of the exam (a study-service that answered with a job it already
// had). Otherwise the run is not recorded as sent.
func TestTheRunOnTheWholeExamIsNeverTheJobOfARunOnAPartOfIt(t *testing.T) {
	whole := &entity.ExamCoverageWire{Kind: "whole", Reason: "complete_exam"}
	partial := &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "early"}
	request := serviceTypes.DispatchStudyRequest{ExamCoverage: whole}
	for name, tc := range map[string]struct {
		request  serviceTypes.DispatchStudyRequest
		response serviceTypes.DispatchStudyResponse
		refused  bool
	}{
		"its own job": {request, serviceTypes.DispatchStudyResponse{JobID: "job-2", ExamCoverage: whole}, false},
		"the job of the run on a part of the exam":   {request, serviceTypes.DispatchStudyResponse{JobID: " job-1 ", ExamCoverage: whole}, true},
		"a job that says it ran on a part":           {request, serviceTypes.DispatchStudyResponse{JobID: "job-2", ExamCoverage: partial}, true},
		"a study-service that says nothing":          {request, serviceTypes.DispatchStudyResponse{JobID: "job-2"}, true},
		"a partial run answered as a whole one":      {serviceTypes.DispatchStudyRequest{ExamCoverage: partial}, serviceTypes.DispatchStudyResponse{JobID: "job-2", ExamCoverage: whole}, true},
		"a partial run, its own job":                 {serviceTypes.DispatchStudyRequest{ExamCoverage: partial}, serviceTypes.DispatchStudyResponse{JobID: "job-1", ExamCoverage: partial}, false},
		"nothing was sent about the exam (rule off)": {serviceTypes.DispatchStudyRequest{}, serviceTypes.DispatchStudyResponse{JobID: "job-1"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateExamCoverageResponse(tc.request, tc.response, []string{"job-1"})
			if tc.refused {
				require.ErrorIs(t, err, errExamCoverageCorrelation)
			} else {
				require.NoError(t, err)
			}
		})
	}

	// In the worker: study-service answers the whole exam with the job of
	// the partial run. The execution is not given that job.
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.workerPass()
	early := fixture.sent()
	partialJob := *fixture.executionOfRun(*early.ProcessingRunID).StudyServiceJobID
	fixture.dispatcher.mu.Lock()
	fixture.dispatcher.answer = func(_ serviceTypes.DispatchStudyRequest, response serviceTypes.DispatchStudyResponse) serviceTypes.DispatchStudyResponse {
		response.JobID = partialJob
		return response
	}
	fixture.dispatcher.mu.Unlock()
	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	final := fixture.notSent()

	require.Equal(t, "whole", final.ExamCoverage.Kind)
	execution := fixture.executionOfRun(*final.ProcessingRunID)
	require.Nil(t, execution.StudyServiceJobID, "the job of the partial run was not taken for the run on the whole exam")
	require.NotEqual(t, entity.InferenceIngestionProcessingJobStatusQueued, execution.Status)
}

// A run on the partial exam that could not be sent is not tried at every
// pass (each try is a run the history shows), and the complete exam is run
// all the same.
func TestAPartialRunThatCouldNotBeSentIsNotTriedAgainAndTheCompleteExamIsRun(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	refused := &DispatchStudyHTTPError{StatusCode: http.StatusBadRequest}
	fixture.dispatcher.dispatchErrors = []error{refused, refused, refused, refused}

	fixture.workerPass()
	fixture.notSent()
	runs := len(fixture.state.runs)

	fixture.exam(partialExam(5, 6, 0))
	fixture.workerPass()
	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Len(t, fixture.state.runs, runs, "no run is made at each pass")

	fixture.dispatcher.dispatchErrors = nil
	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	require.Equal(t, "whole", fixture.sent().ExamCoverage.Kind)
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, fixture.stored().Status)
}

// The process stopped between the plan of a run on the partial exam and its
// dispatch. The execution it left is never sent again (the series it
// counted are not kept, and it must not go out as a run on the whole
// exam): it is closed once no dispatch can still hold it, a new run is
// planned on the exam as it is then, and the complete exam never waits.
func TestARunOnAPartialExamThatWasNeverSentIsClosedAndPlannedAgain(t *testing.T) {
	stopped := func(t *testing.T) (*partialFixture, entity.InferenceIngestionProcessingRun, entity.InferenceIngestionProcessingJob) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
		runID, err := entity.NewPartialExamRunID()
		require.NoError(t, err)
		plan, err := fixture.state.CreateProcessingRunPlan(context.Background(), repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
			Run: repositoryTypes.CreateInferenceIngestionProcessingRun{
				ID: runID, TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
				Phase: entity.InferenceIngestionProcessingRunPhaseQueued,
			},
			Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
				ID: "execution-left", CandidateID: fixture.candidate.ID, ModelName: fixture.job.ModelName, ExamCoverage: partialCoverage(4, 6, "early"),
			}},
		})
		require.NoError(t, err)
		return fixture, plan.Run, plan.Executions[0]
	}
	t.Run("while it may still be sent, no second run is planned", func(t *testing.T) {
		fixture, _, _ := stopped(t)
		fixture.workerPass()
		fixture.requireNoModelStarted()
		require.Len(t, fixture.state.runs, 1)
	})
	t.Run("the reconciliation never sends it, and closes it after a while", func(t *testing.T) {
		fixture, run, execution := stopped(t)
		config := configuredProcessingReconciliation()
		recovery := func(age time.Duration) orphanedExecutionRecoveryResult {
			return fixture.service.redispatchOrphanedExecution(run, fixture.stored(), execution, execution.UpdatedAt.Add(age), config)
		}
		young := recovery(time.Minute)
		require.False(t, young.Started || young.ShouldClose, young.Reason)
		// Also on an exam that is complete by then, with a candidate that
		// was retrieved: it is not the run on the whole exam.
		retrieved := fixture.stored()
		retrieved.Status = entity.InferenceIngestionCandidateStatusRetrieved
		late := fixture.service.redispatchOrphanedExecution(run, retrieved, execution, execution.UpdatedAt.Add(max(config.PendingStaleAfter, partialRunNeverSentAfter)+time.Minute), config)
		require.False(t, late.Started)
		require.True(t, late.ShouldClose, late.Reason)
		require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan, late.SkipReason)
		fixture.requireNoModelStarted()
	})
	t.Run("once closed it counts for nothing: the run is planned again", func(t *testing.T) {
		fixture, _, _ := stopped(t)
		neverRan := entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan
		fixture.endRuns(entity.InferenceIngestionProcessingJobStatusSkipped, &neverRan)

		fixture.workerPass()

		require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
		require.Len(t, fixture.state.runs, 2)
	})
	t.Run("the complete exam does not wait for it", func(t *testing.T) {
		fixture, _, _ := stopped(t)
		fixture.exam(partialExam(6, 6, 0))

		fixture.workerPass()

		final := fixture.sent()
		require.Nil(t, final.PartialExam)
		require.Equal(t, "whole", final.ExamCoverage.Kind)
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
// gate, the facts are not read, the tables are not touched, no execution is
// given a coverage, study-service is told nothing of one, and the complete
// exam is run as on a build without the rule.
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
			require.Nil(t, examCoverageAtBirth())
			require.Nil(t, fixture.service.partialExamRuleOf(context.Background(), fixture.job))
			require.False(t, partialExamAutomaticRunsEnabled())
			require.Equal(t, partialExamRuleUnknown, fixture.service.modelPartialExamRule(context.Background(), fixture.job.ContainerID, fixture.job.ModelVersion))
			started, err := fixture.service.startPartialRun(context.Background(), fixture.job, candidate, true)
			require.NoError(t, err)
			require.False(t, started)
			require.Empty(t, fixture.service.partialResultNote(context.Background(), fixture.job, candidate))
			coverage, partialJobs, err := fixture.service.examCoverageForDispatch(context.Background(), candidate, fixture.job, "run-a", dispatchSelection{})
			require.NoError(t, err)
			require.Nil(t, coverage)
			require.Nil(t, partialJobs)
			_, _, err = fixture.service.examCoverageForDispatch(context.Background(), candidate, fixture.job, "run-a",
				dispatchSelection{PartialExam: &serviceTypes.PartialExamDispatch{SeriesInstanceUIDs: []string{"1.2.3"}}})
			require.ErrorIs(t, err, errExamCoverageMismatch, "nothing is sent on a part of an exam with the switch off")

			require.Zero(t, fixture.factsRead)
			require.Zero(t, fixture.store.writes, "nothing is written on an execution that has no coverage")
			require.Empty(t, fixture.store.noted)
			require.Empty(t, fixture.store.rules)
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
		// A study-service of before: its answer says nothing of a coverage.
		fixture.dispatcher.answer = func(_ serviceTypes.DispatchStudyRequest, response serviceTypes.DispatchStudyResponse) serviceTypes.DispatchStudyResponse {
			response.ExamCoverage = nil
			return response
		}
		fixture.workerPass()
		fixture.requireNoModelStarted()
		fixture.exam(partialExam(6, 6, 0))
		fixture.workerPass()
		request := fixture.sent()
		require.Nil(t, request.PartialExam)
		require.Nil(t, request.ExamCoverage)
		encoded, err := json.Marshal(request)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "exam_coverage", "the request is the one of a build without the rule")
		require.Nil(t, fixture.executionOfRun(*request.ProcessingRunID).ExamCoverage)
		require.Zero(t, fixture.store.writes, "nothing is written")
		require.Empty(t, fixture.store.noted)
		require.Empty(t, fixture.store.rules)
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
	require.Equal(t, "timeout", timeout.ExamCoverage.Reason)
	require.Equal(t, []string{"timeout 2/6"}, fixture.partialRuns())

	fixture.endRuns(completed, nil)
	fixture.store.unchanged = time.Hour
	fixture.workerPass()
	fixture.exam(partialExam(3, 6, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()

	fixture.exam(partialExam(4, 6, 0))
	fixture.workerPass()
	require.Equal(t, 4, fixture.sent().PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"timeout 2/6", "early 4/6"}, fixture.partialRuns())

	fixture.endRuns(completed, nil)
	fixture.exam(partialExam(5, 6, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()
}

// The timeout is for an exam that stopped arriving. While a move is sent or
// waiting, a series is being moved, or the store has not come to rest, it
// does not fire, however long ago the last series was completed.
func TestTheTimeoutDoesNotFireWhileTheExamIsArriving(t *testing.T) {
	for name, arriving := range map[string]func(*orthancAPITypes.StudyStoredFacts){
		"a move is sent or waiting":       func(facts *orthancAPITypes.StudyStoredFacts) { facts.MovesActive = true },
		"the store has not come to rest":  func(facts *orthancAPITypes.StudyStoredFacts) { facts.Stable = false },
		"a series of the model is moving": func(facts *orthancAPITypes.StudyStoredFacts) { facts.SeriesFacts[3].Moving = true },
		// Review: some PACS leave the modality out of a series they
		// announce. Such a series may be one of the model's.
		"a series whose modality the PACS did not say is moving": func(facts *orthancAPITypes.StudyStoredFacts) {
			facts.SeriesFacts[3].Modality, facts.SeriesFacts[3].Moving = "", true
		},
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

// Review: a series that is not wholly stored and has no modality is counted
// with the model's: the exam is never said to be nearer to complete than it
// is. A wholly stored series of another modality is not the model's, and a
// job of several modalities counts the one the exam has.
func TestTheSeriesAModelCanTakeOfAnExam(t *testing.T) {
	exam := partialExam(4, 5, 1)
	exam.SeriesFacts[4].Modality = ""
	series := modelSeriesOf(exam, []string{"US"})
	require.Len(t, series.Complete, 4)
	require.Equal(t, 5, series.Announced, "the series without a modality is counted as announced")
	exam.SeriesFacts[4].Moving = true
	require.True(t, modelSeriesOf(exam, []string{"US"}).Moving)
	exam.SeriesFacts[0].Modality = "" // wholly stored: it has the modality of its images, and is not read without it
	require.Len(t, modelSeriesOf(exam, []string{"US"}).Complete, 3)
	// No modality named: every series is the model's.
	require.Equal(t, 6, modelSeriesOf(exam, nil).Announced)

	job := entity.InferenceIngestionJob{Modalities: []string{"XA", "US"}}
	modalities, one := partialRunModalities(job, entity.InferenceIngestionCandidate{ModalitiesInStudy: stringPointer("SR\\US")})
	require.True(t, one)
	require.Equal(t, []string{"US"}, modalities)
	_, one = partialRunModalities(job, entity.InferenceIngestionCandidate{ModalitiesInStudy: stringPointer("CT")})
	require.False(t, one, "no one modality to count: no run on a partial exam")
	modalities, one = partialRunModalities(entity.InferenceIngestionJob{Modalities: []string{"XA"}}, entity.InferenceIngestionCandidate{})
	require.True(t, one)
	require.Equal(t, []string{"XA"}, modalities)

	// In the worker: a job of two modalities on an exam of one of them
	// counts and sends the series of that one.
	exam = partialExam(4, 6, 0)
	for index := range 2 {
		exam.SeriesFacts = append(exam.SeriesFacts, orthancAPITypes.SeriesStoredFacts{
			SeriesInstanceUID: fmt.Sprintf("1.2.826.0.1.3680043.8.498.99990001007%d", index+1), Modality: "XA",
			Announced: 10, Counted: true, Stored: 10, Complete: true,
		})
	}
	fixture := newPartialFixture(t, coronaryFacts, exam)
	fixture.job.Modalities = []string{"XA", "US"}
	fixture.state.jobs[fixture.job.ID] = fixture.job
	candidate := fixture.stored()
	candidate.ModalitiesInStudy = stringPointer("US")
	fixture.state.candidates[candidate.ID] = candidate
	fixture.workerPass()
	request := fixture.sent()
	require.Len(t, request.PartialExam.SeriesInstanceUIDs, 4, "the two series of the other modality are not sent")
	require.Equal(t, seriesCount(6), request.ExamCoverage.SeriesAnnounced)
}

// An exam that is being uploaded, or that cannot be compared with its PACS
// now, is not read: nothing is sent, and the time without a new series is
// not started over (nor started) by a look that saw nothing.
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

// The retrieval failed, or the exam waited the longest time allowed: no run
// on the complete exam will follow. A model whose facts give a timeout runs
// now on what is there, and the candidate's error says that a run on a part
// of the exam was started and that its result, if any, is provisional. It
// does not say that a result exists (review: the run may give none).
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
		require.Equal(t, &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(2), SeriesAnnounced: seriesCount(6), Reason: "closing"}, request.ExamCoverage)
		stored := fixture.stored()
		require.Equal(t, entity.InferenceIngestionCandidateStatusFailed, stored.Status)
		note := trimmedPointerValue(stored.LastRetrievalError)
		require.Contains(t, note, "A run of EchoModel on the part of the exam that is stored (2 of 6 series) was started: its result, if it gives one, is provisional.")
		require.NotContains(t, note, "ran on the part")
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
		require.Contains(t, trimmedPointerValue(stored.LastRetrievalError), "its result, if it gives one, is provisional")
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
		require.NotContains(t, trimmedPointerValue(fixture.stored().LastRetrievalError), "part of the exam")
	})
}

// What the error of a closed candidate says of the runs on a part of its
// exam: a result only of a run that gave one, nothing of a run that failed
// or that study-service did not start.
func TestTheNoteOfAClosedCandidateSaysOnlyWhatIsSo(t *testing.T) {
	note := func(status entity.InferenceIngestionProcessingJobStatus, skip *entity.InferenceIngestionProcessingJobSkipReasonCode) string {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
		fixture.workerPass()
		fixture.sent()
		fixture.endRuns(status, skip)
		return fixture.service.partialResultNote(context.Background(), fixture.job, fixture.stored())
	}
	require.Equal(t, " EchoModel ran on the part of the exam that is stored (4 of 6 series): its result is provisional.", note(completed, nil))
	require.Contains(t, note(entity.InferenceIngestionProcessingJobStatusRunning, nil), "was started: its result, if it gives one, is provisional.")
	require.Empty(t, note(entity.InferenceIngestionProcessingJobStatusFailed, nil))
	require.Empty(t, note(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet))
	require.Empty(t, note(entity.InferenceIngestionProcessingJobStatusCancelled, nil))

	// A run that gave a result, and a later one that is still running.
	fixture := newPartialFixture(t, coronaryFacts, partialExam(2, 6, 0))
	fixture.store.unchanged = time.Hour
	fixture.workerPass()
	fixture.sent()
	fixture.endRuns(completed, nil)
	fixture.exam(partialExam(4, 6, 0))
	fixture.workerPass()
	fixture.sent()
	both := fixture.service.partialResultNote(context.Background(), fixture.job, fixture.stored())
	require.Contains(t, both, "EchoModel ran on the part of the exam that is stored (2 of 6 series): its result is provisional.")
	require.Contains(t, both, "A run of EchoModel on the part of the exam that is stored (4 of 6 series) was started")
}

// study-service read the series and found too few views the model takes:
// the run did not start. It is not a failure and not a run: the same series
// are not sent again, one more series is; after three such runs the model
// waits for the whole exam. All of it is read from the executions.
func TestARunStudyServiceDidNotStartForWantOfViewsIsAskedAgainWithMoreSeries(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 9, 0))
	fixture.workerPass()
	fixture.sent()
	fixture.endRuns(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)

	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, fixture.stored().Status, "not failed")

	fixture.exam(partialExam(5, 9, 0))
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 5)
	require.Equal(t, []string{"early 4/9", "early 5/9"}, fixture.partialRuns())

	fixture.endRuns(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)
	fixture.exam(partialExam(6, 9, 0))
	fixture.workerPass()
	fixture.sent()
	fixture.endRuns(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet)

	fixture.exam(partialExam(7, 9, 0))
	fixture.workerPass()
	fixture.exam(partialExam(8, 9, 0))
	fixture.workerPass()
	fixture.requireNoModelStarted()
	require.Len(t, fixture.state.runs, 3, "not a new run for each new series, for ever")

	fixture.exam(partialExam(9, 9, 0))
	fixture.workerPass()
	require.Equal(t, "whole", fixture.sent().ExamCoverage.Kind)
}

// A series a move still works on is not sent, wholly stored or not; while
// the viewer runs the model, no partial run is made; nor once the model has
// a run on the whole exam (a reprocess asked meanwhile).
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
	_, err := fixture.state.CreateProcessingRunPlan(context.Background(), repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-whole", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerManualReprocess},
		Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
			ID: "execution-whole", CandidateID: "candidate-other", ModelName: fixture.job.ModelName, ExamCoverage: examCoverageAtBirth(),
		}},
	})
	require.NoError(t, err)
	// It gave its result: the exam has no open run, and a result of the
	// model on the whole of it.
	wholeRun, wholeExecution := fixture.state.runs["run-whole"], fixture.state.executions["execution-whole"]
	wholeRun.Phase, wholeExecution.Status = entity.InferenceIngestionProcessingRunPhaseTerminal, completed
	fixture.state.runs["run-whole"], fixture.state.executions["execution-whole"] = wholeRun, wholeExecution
	started, err := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), false)
	require.NoError(t, err)
	require.False(t, started, "the model has a result on the whole exam")
	fixture.requireNoModelStarted()

	delete(fixture.state.executions, "execution-whole")
	delete(fixture.state.runs, "run-whole")
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
}

// The facts are read from the container the model runs in now (the
// registration), not from the one the job was created with; and a read the
// caller abandoned is not kept as "no rule".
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
	partialExamRules.Clear()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Nil(t, fixture.service.partialExamRuleOf(cancelled, job))
	rule := fixture.service.partialExamRuleOf(context.Background(), job)

	require.NotNil(t, rule, "the abandoned read was not kept: %v", asked)
	require.Equal(t, []string{"container-1", "container-1"}, asked)

	job.ModelID = "a-registration-that-is-gone"
	require.Nil(t, fixture.service.partialExamRuleOf(context.Background(), job), "no current container: the whole exam")
}

// Review: a container that sleeps between exams answers nothing about its
// facts. The rule read last from that container and version stands: from
// memory, and after a restart of api-pacs from the record kept of it.
func TestTheRuleOfAModelIsKnownWhileItsContainerSleeps(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(3, 6, 0))
	awake := true
	fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		if !awake {
			return nil, errors.New("the container is stopped")
		}
		return coronaryFacts, nil
	}
	ctx := context.Background()
	require.NotNil(t, fixture.service.partialExamRuleOf(ctx, fixture.job))
	require.Contains(t, fixture.store.rules[fixture.job.ContainerID][1], `"minimum_series":4`, "kept for later")
	require.Equal(t, fixture.job.ModelVersion, fixture.store.rules[fixture.job.ContainerID][0])

	// The container sleeps, and what was read is due to be read again.
	awake = false
	key := partialExamRuleKey(fixture.job.ContainerID, fixture.job.ModelVersion)
	known, _ := partialExamRules.Load(key)
	expired := known.(cachedPartialExamRule)
	expired.at = time.Now().Add(-2 * partialExamRuleLifetime)
	partialExamRules.Store(key, expired)
	// From memory, also when the record could not be kept.
	record := fixture.store.rules[fixture.job.ContainerID]
	delete(fixture.store.rules, fixture.job.ContainerID)
	rule := fixture.service.partialExamRuleOf(ctx, fixture.job)
	require.NotNil(t, rule, "the rule read last stands")
	require.Equal(t, 4, rule.MinimumSeries)
	fixture.store.rules[fixture.job.ContainerID] = record

	// api-pacs restarted: nothing in memory, the record is read.
	partialExamRules.Clear()
	rule = fixture.service.partialExamRuleOf(ctx, fixture.job)
	require.NotNil(t, rule)
	require.Equal(t, 4, rule.MinimumSeries)
	require.Equal(t, partialExamRuleKnown, fixture.service.modelPartialExamRule(ctx, fixture.job.ContainerID, fixture.job.ModelVersion))
	// And the model runs on its partial exam while its container sleeps.
	partialExamRules.Clear()
	fixture.exam(partialExam(4, 6, 0))
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)

	// A record of another version of the model is not this model's rule; a
	// model that was never read has none; one that has no rule is known
	// to have none.
	partialExamRules.Clear()
	kept := fixture.store.rules[fixture.job.ContainerID]
	fixture.store.rules[fixture.job.ContainerID] = [2]string{"0.9.0", kept[1]}
	require.Nil(t, fixture.service.partialExamRuleOf(ctx, fixture.job))
	partialExamRules.Clear()
	delete(fixture.store.rules, fixture.job.ContainerID)
	require.Nil(t, fixture.service.partialExamRuleOf(ctx, fixture.job))
	require.Equal(t, partialExamRuleUnknown, fixture.service.modelPartialExamRule(ctx, fixture.job.ContainerID, fixture.job.ModelVersion))
	fixture.store.rules[fixture.job.ContainerID] = [2]string{fixture.job.ModelVersion, "null"}
	require.Equal(t, partialExamRuleNone, fixture.service.modelPartialExamRule(ctx, fixture.job.ContainerID, fixture.job.ModelVersion))
}

type withStudyWideRun struct{ *realtimeWorklistE2EState }

func (withStudyWideRun) SelectLatestStudyWideProcessingRun(context.Context, string, string) (entity.InferenceIngestionProcessingRun, error) {
	return entity.InferenceIngestionProcessingRun{ID: "run-whole", TenantID: "tenant-a", StudyInstanceUID: gateStudy}, nil
}

// What the work list hears of a run on a part of an exam: its coverage,
// with every event. A run that study-service did not start is a status and
// a notification for nobody, and never replaces an earlier result; once the
// exam has its study-wide run, the row is that run's and a run on a part
// of the exam says nothing more (review: a late provisional result
// replaced the final one on the work list).
func TestWhatTheWorkListHearsOfARunOnAPartialExam(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.workerPass()
	request := fixture.sent()
	run := fixture.state.runs[*request.ProcessingRunID]
	execution := fixture.executionOfRun(run.ID)
	ctx := context.Background()
	transition := func(status entity.InferenceIngestionProcessingJobStatus, skip *entity.InferenceIngestionProcessingJobSkipReasonCode) repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult {
		changed := execution
		changed.Status, changed.SkipReasonCode = status, skip
		return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{Run: run, Execution: changed}
	}

	publish, notify := fixture.service.partialRunIsAnnounced(ctx, transition(completed, nil))
	require.True(t, publish && notify)
	publish, notify = fixture.service.partialRunIsAnnounced(ctx, transition(entity.InferenceIngestionProcessingJobStatusSkipped, &notMet))
	require.True(t, publish)
	require.False(t, notify, "the model will run on a fuller exam: nobody is told")

	// The coverage goes with the event of a result, as the work list read
	// gives it: an execution that has none yet says nothing of one.
	require.Nil(t, worklistExamCoverage(run, transition(entity.InferenceIngestionProcessingJobStatusRunning, nil).Execution))
	require.Equal(t, partialCoverage(4, 6, "early"), worklistExamCoverage(run, transition(completed, nil).Execution))
	bare := transition(completed, nil).Execution
	bare.ExamCoverage = nil
	require.True(t, worklistExamCoverage(run, bare).IsProvisional(), "a run on a part of the exam is never less than provisional")
	wholeRun := entity.InferenceIngestionProcessingRun{ID: "run-whole"}
	wholeExecution := entity.InferenceIngestionProcessingJob{Status: entity.InferenceIngestionProcessingJobStatusRunning, ExamCoverage: entity.UnknownExamCoverage()}
	require.Nil(t, worklistExamCoverage(wholeRun, wholeExecution), "no result yet: nothing is said of one")
	wholeExecution.Status, wholeExecution.ExamCoverage = completed, &wholeCovered
	require.Equal(t, &wholeCovered, worklistExamCoverage(wholeRun, wholeExecution))
	encoded, err := json.Marshal(serviceTypes.WorklistNotification{ExamCoverage: partialCoverage(4, 6, "early")})
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"examCoverage":{"kind":"partial","seriesRead":4,"seriesAnnounced":6,"reason":"early"}`)
	plain, err := json.Marshal(serviceTypes.WorklistNotification{})
	require.NoError(t, err)
	require.NotContains(t, string(plain), "examCoverage")

	// A second run, that study-service did not start, after one that gave
	// a result: the row keeps the result.
	fixture.endRuns(completed, nil)
	fixture.exam(partialExam(5, 6, 0))
	second, err := fixture.state.CreateProcessingRunPlan(ctx, repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "partial-exam-second", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
		Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
			ID: "execution-second", CandidateID: fixture.candidate.ID, ModelName: fixture.job.ModelName, ExamCoverage: partialCoverage(1, 6, "timeout"),
		}},
	})
	require.NoError(t, err)
	deferred := second.Executions[0]
	deferred.Status, deferred.SkipReasonCode = entity.InferenceIngestionProcessingJobStatusSkipped, &notMet
	publish, _ = fixture.service.partialRunIsAnnounced(ctx, repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{Run: second.Run, Execution: deferred})
	require.False(t, publish, "the result of the first run stays on the row")

	// A run that was never sent and is closed tells nobody anything.
	neverRan := entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan
	_, notify = fixture.service.partialRunIsAnnounced(ctx, transition(entity.InferenceIngestionProcessingJobStatusSkipped, &neverRan))
	require.False(t, notify)

	// What the other runs are cannot be read: nothing goes out.
	fixture.store.standingErr = errors.New(apiError.DatabaseError)
	publish, notify = fixture.service.partialRunIsAnnounced(ctx, transition(completed, nil))
	require.False(t, publish || notify)
	fixture.store.standingErr = nil

	// Without the store of the rule: the exam's study-wide run decides, as before.
	store := fixture.service.PartialExamRuns
	fixture.service.PartialExamRuns = nil
	publish, _ = fixture.service.partialRunIsAnnounced(ctx, transition(completed, nil))
	require.True(t, publish)
	fixture.service.InferenceProcessingRunRepositoryInterface = withStudyWideRun{fixture.state}
	publish, notify = fixture.service.partialRunIsAnnounced(ctx, transition(completed, nil))
	require.False(t, publish || notify, "a result on a part of the exam does not replace the run on the whole of it")
	fixture.service.PartialExamRuns = store
}

// Review B2 major 1: the live event follows the rule the work list is read
// with. A run on a part of the exam is one by its coverage too (a run asked
// from the viewer has an ordinary run id), and it says nothing once the
// exam has a run that is not on a part of it, study-wide or asked from the
// viewer.
func TestTheLiveWorkListNeverReplacesARunOnTheWholeExamByOneOnAPartOfIt(t *testing.T) {
	viewerRun := entity.InferenceIngestionProcessingRun{ID: "viewer-run", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest}
	execution := func(status entity.InferenceIngestionProcessingJobStatus, coverage *entity.ExamCoverage) entity.InferenceIngestionProcessingJob {
		return entity.InferenceIngestionProcessingJob{Status: status, ExamCoverage: coverage}
	}
	pending, running := entity.InferenceIngestionProcessingJobStatusPending, entity.InferenceIngestionProcessingJobStatusRunning
	require.True(t, onAPartOfTheExam(viewerRun, execution(running, partialCoverage(4, 6, "viewer"))), "a viewer run on a part of the exam")
	require.True(t, onAPartOfTheExam(entity.InferenceIngestionProcessingRun{ID: "partial-exam-1"}, execution(pending, nil)))
	require.False(t, onAPartOfTheExam(viewerRun, execution(pending, entity.UnknownExamCoverage())), "not sent yet: not known to be on a part")
	require.True(t, onAPartOfTheExam(viewerRun, execution(completed, entity.UnknownExamCoverage())), "sent without a coverage of its own: provisional")
	require.False(t, onAPartOfTheExam(viewerRun, execution(completed, &wholeCovered)))
	require.False(t, onAPartOfTheExam(viewerRun, execution(completed, nil)), "made with the rule off")

	for name, other := range map[string]repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		"the exam's study-wide run, not sent yet": {
			Run:        repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-whole", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
			Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{ID: "execution-whole", CandidateID: "candidate-whole", ModelName: "EchoModel", ExamCoverage: entity.UnknownExamCoverage()}},
		},
		"a viewer run on the whole exam": {
			Run:        repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "viewer-whole", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest},
			Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{ID: "execution-viewer-whole", CandidateID: "candidate-viewer", ModelName: "EchoModel", ExamCoverage: &wholeCovered}},
		},
		"a result of before the rule": {
			Run:        repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-before", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
			Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{ID: "execution-before", CandidateID: "candidate-before", ModelName: "EchoModel"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
			fixture.workerPass()
			request := fixture.sent()
			run := fixture.state.runs[*request.ProcessingRunID]
			partial := fixture.executionOfRun(run.ID)
			partial.Status = completed
			transition := repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{Run: run, Execution: partial}
			publish, _ := fixture.service.partialRunIsAnnounced(context.Background(), transition)
			require.True(t, publish, "the exam has no other run")

			_, err := fixture.state.CreateProcessingRunPlan(context.Background(), other)
			require.NoError(t, err)

			publish, notify := fixture.service.partialRunIsAnnounced(context.Background(), transition)
			require.False(t, publish || notify, "the row of the exam is the other run's")
			// And so for a run on a part of the exam asked from the viewer.
			viewerPartial := repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
				Run: viewerRun, Execution: execution(completed, partialCoverage(4, 6, "viewer")),
			}
			require.True(t, onAPartOfTheExam(viewerPartial.Run, viewerPartial.Execution))
			publish, notify = fixture.service.partialRunIsAnnounced(context.Background(), viewerPartial)
			require.False(t, publish || notify)
			// The event itself: nothing goes out for the viewer's run on a
			// part of the exam; a run on the whole exam is announced.
			published := &recordingWorklistNotificationPublisher{}
			fixture.service.WorklistNotificationPublisherInterface = published
			fixture.service.publishCommittedWorklistNotification(context.Background(), viewerPartial)
			require.Empty(t, published.notifications)
			viewerWhole := viewerPartial
			viewerWhole.Execution.ExamCoverage = &wholeCovered
			fixture.service.publishCommittedWorklistNotification(context.Background(), viewerWhole)
			require.Len(t, published.notifications, 1)
			require.Equal(t, &wholeCovered, published.notifications[0].ExamCoverage)
		})
	}
}

// Review B2 blocker 1, at dispatch: what an execution is sent of its exam
// does not depend on the switch as it is now. One that was created while
// the switch was on takes "whole" when it is sent on the complete exam
// after the switch was turned off, and is never sent on a part of an exam
// as a whole one; one that has no coverage is given none, and nothing is
// written for it.
func TestAnExecutionBornWhileTheSwitchWasOnIsSentByTheSameRuleAfterItIsTurnedOff(t *testing.T) {
	born := func(t *testing.T, coverage *entity.ExamCoverage) *partialFixture {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(6, 6, 0))
		_, err := fixture.state.CreateProcessingRunPlan(context.Background(), repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
			Run: repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-born-on", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto},
			Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
				ID: "execution-born-on", CandidateID: fixture.candidate.ID, ModelName: fixture.job.ModelName, ExamCoverage: coverage,
			}},
		})
		require.NoError(t, err)
		return fixture
	}
	send := func(fixture *partialFixture, selection dispatchSelection) (*entity.ExamCoverage, error) {
		coverage, _, err := fixture.service.examCoverageForDispatch(context.Background(), fixture.stored(), fixture.job, "run-born-on", selection)
		return coverage, err
	}
	onAPart := dispatchSelection{PartialExam: &serviceTypes.PartialExamDispatch{SeriesInstanceUIDs: []string{"1.2.3"}}}

	t.Run("the switch is turned off: it takes whole, once", func(t *testing.T) {
		fixture := born(t, entity.UnknownExamCoverage())
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")
		coverage, err := send(fixture, dispatchSelection{})
		require.NoError(t, err)
		require.Equal(t, &wholeCovered, coverage, "sent as a run on the whole exam, and recorded so")
		require.Equal(t, 1, fixture.store.writes)
		require.False(t, fixture.store.coverageOf(fixture.executionOfRun("run-born-on")).IsProvisional())
		_, err = send(fixture, onAPart)
		require.ErrorIs(t, err, errExamCoverageMismatch)
	})
	t.Run("the switch is turned off: never sent on a part of the exam as a whole one", func(t *testing.T) {
		fixture := born(t, entity.UnknownExamCoverage())
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")
		_, err := send(fixture, onAPart)
		require.ErrorIs(t, err, errExamCoverageMismatch)
	})
	t.Run("the gate is turned off too: sent as before the rule, and it stays provisional", func(t *testing.T) {
		fixture := born(t, entity.UnknownExamCoverage())
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
		coverage, err := send(fixture, dispatchSelection{})
		require.NoError(t, err)
		require.Nil(t, coverage, "nothing here knows that the exam is complete")
		require.True(t, fixture.store.coverageOf(fixture.executionOfRun("run-born-on")).IsProvisional())
	})
	t.Run("an execution without coverage is given none with the switch off", func(t *testing.T) {
		fixture := born(t, nil)
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")
		coverage, err := send(fixture, dispatchSelection{})
		require.NoError(t, err)
		require.Nil(t, coverage)
		require.Zero(t, fixture.store.writes)
		require.Nil(t, fixture.store.coverageOf(fixture.executionOfRun("run-born-on")))
	})
}

type claimRefused struct{ *realtimeWorklistE2EState }

func (claimRefused) ClaimExecutionForDispatch(context.Context, repositoryTypes.ClaimExecutionForDispatch) error {
	return errors.New(apiError.RunAlreadyActive)
}

// Review B2 major 5: a run on a part of the exam that was planned and
// cannot be sent (a viewer run of the model slipped in) is closed at once.
// It does not hold the model for 15 minutes, nor read as a run that was
// started.
func TestARunOnAPartialExamThatCannotBeSentIsClosedAtOnce(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(4, 6, 0))
	fixture.service.InferenceProcessingRunRepositoryInterface = claimRefused{fixture.state}

	fixture.workerPass()

	fixture.requireNoModelStarted()
	require.Len(t, fixture.state.runs, 1)
	var execution entity.InferenceIngestionProcessingJob
	for runID := range fixture.state.runs {
		require.True(t, entity.IsPartialExamRunID(runID))
		execution = fixture.executionOfRun(runID)
	}
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, execution.Status)
	require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan, *execution.SkipReasonCode)
	require.Empty(t, fixture.service.partialResultNote(context.Background(), fixture.job, fixture.stored()), "no run was started")

	// It counts for nothing: the next pass plans the run again and sends it.
	fixture.service.InferenceProcessingRunRepositoryInterface = fixture.state
	fixture.workerPass()
	require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 4)
}

// Review B2 major 3: the rule of a model is read and kept whenever its
// container is found awake for a dispatch, so it is known the next time an
// exam arrives while the container sleeps; and a viewer run asks a
// container that is running (a new deployment, a model no automatic job
// uses) instead of refusing for ever. A stopped container is never started
// for this.
func TestTheRuleIsKeptWheneverTheContainerIsAwake(t *testing.T) {
	t.Run("a dispatch on the whole exam keeps the rule", func(t *testing.T) {
		fixture := newPartialFixture(t, coronaryFacts, partialExam(6, 6, 0))
		fixture.workerPass()
		require.Nil(t, fixture.sent().PartialExam)
		require.Contains(t, fixture.store.rules[fixture.job.ContainerID][1], `"minimum_series":4`, "read while the container was awake")
		require.Equal(t, 1, fixture.factsRead)
	})
	t.Run("a viewer run asks a running container it knows nothing of", func(t *testing.T) {
		fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(4, 6))
		delete(store.rules, "container-1")
		fixture.service.ContainerRunning = func(_ context.Context, containerID string) bool { return containerID == "container-1" }

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		require.NotNil(t, (<-fixture.dispatchCalls).PartialExam)
		require.Contains(t, store.rules["container-1"][1], `"minimum_series":4`, "and keeps what it read")
	})
	t.Run("a stopped container is not asked", func(t *testing.T) {
		fixture, store := partialViewerFixture(t, coronaryFacts, withoutVideos(partialAngiogram(4, 6)))
		delete(store.rules, "container-1")
		fixture.service.ContainerRunning = func(context.Context, string) bool { return false }

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, store.noted, "its facts were not asked")
		require.Empty(t, fixture.plans)
	})
}

// The time a model waits is the one its facts give, whatever it is: no
// number of seconds is the code's own. The clock is the time for which the
// number of wholly stored series has not changed (it starts over at each
// newly completed series: NotePartialExamProgress, on PostgreSQL in
// TestPartialExamAgainstPostgreSQL), on an exam that stopped arriving.
func TestTheTimeAModelWaitsIsTheOneOfItsFacts(t *testing.T) {
	for _, seconds := range []int{60, 240, 300, 900} {
		facts := map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": map[string]interface{}{
			"minimum_series": float64(4), "timeout_seconds": float64(seconds), "minimum_series_after_timeout": float64(1),
		}}}
		wait := time.Duration(seconds) * time.Second
		rule, problem := readPartialExamRule(facts)
		require.Empty(t, problem)
		require.Equal(t, wait, rule.Timeout)
		quiet := partialExamState{Quiet: true}
		quiet.Unchanged = wait - time.Second
		_, _, ok := decidePartialRun(*rule, 2, 6, quiet)
		require.False(t, ok, "one second short of %d s", seconds)
		quiet.Unchanged = wait
		reason, minimum, ok := decidePartialRun(*rule, 2, 6, quiet)
		require.True(t, ok, "%d s", seconds)
		require.Equal(t, []interface{}{entity.ExamCoverageReasonTimeout, 1}, []interface{}{reason, minimum})

		// In the worker: the clock is asked with the number of complete
		// series of each pass, and what it answers is compared with the facts.
		fixture := newPartialFixture(t, facts, partialExam(2, 6, 0))
		fixture.store.unchanged = wait - time.Second
		fixture.workerPass()
		fixture.requireNoModelStarted()
		fixture.exam(partialExam(3, 6, 0))
		fixture.store.unchanged = 0 // a series completed: the clock started over
		fixture.workerPass()
		fixture.requireNoModelStarted()
		fixture.store.unchanged = wait
		fixture.workerPass()
		require.Len(t, fixture.sent().PartialExam.SeriesInstanceUIDs, 3)
		require.Equal(t, []int{2, 3, 3}, fixture.store.noted)
	}
}

// An exam that is being given up is read with the minimum of the timeout,
// also when it has as many series as the early run needs (review B2 minor).
func TestAnExamBeingGivenUpIsReadWithTheMinimumOfTheTimeout(t *testing.T) {
	rule, _ := readPartialExamRule(coronaryFacts)
	reason, minimum, ok := decidePartialRun(*rule, rule.MinimumSeries, 6, partialExamState{Closing: true})
	require.True(t, ok)
	require.Equal(t, entity.ExamCoverageReasonClosing, reason)
	require.Equal(t, rule.MinimumAfterTimeout, minimum)
}

// An exam of the viewer fixture's modality, some series wholly stored.
func partialAngiogram(complete, announced int) orthancAPITypes.StudyStoredFacts {
	facts := partialExam(complete, announced, 0)
	for index := range facts.SeriesFacts {
		facts.SeriesFacts[index].Modality = "XA"
	}
	return facts
}

// partialViewerFixture: the model's rule is known (it was read on an
// earlier pass of the worker, and kept).
func partialViewerFixture(t *testing.T, modelFacts map[string]interface{}, exam orthancAPITypes.StudyStoredFacts) (*viewerRunFixture, *fakePartialRuns) {
	t.Helper()
	partialExamRules.Clear()
	t.Cleanup(partialExamRules.Clear)
	fixture, _ := gatedViewerRunFixture(t, exam)
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	store := &fakePartialRuns{rules: map[string][2]string{}}
	if modelFacts != nil {
		store.rules["container-1"] = [2]string{"1.3.0", string(partialExamBlock(modelFacts))}
	}
	store.all = func() []entity.InferenceIngestionProcessingJob {
		executions := []entity.InferenceIngestionProcessingJob{}
		for _, plan := range fixture.plans {
			runID := plan.Run.ID
			for _, planned := range plan.Executions {
				executions = append(executions, entity.InferenceIngestionProcessingJob{
					ID: planned.ID, ProcessingRunID: &runID, CandidateID: planned.CandidateID, ModelName: planned.ModelName,
					Status: entity.InferenceIngestionProcessingJobStatusPending, ExamCoverage: planned.ExamCoverage,
				})
			}
		}
		return executions
	}
	fixture.service.PartialExamRuns = store
	fixture.service.ProcessingDispatcherInterface = &coverageDispatcher{guardedProcessingDispatcher: fixture.service.ProcessingDispatcherInterface.(*guardedProcessingDispatcher)}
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
// there are as many as the model needs, and its execution says so from the
// row that creates it (review B3).
func TestAViewerRunWithoutPickedSeriesFollowsTheModelsRule(t *testing.T) {
	fixture, _ := partialViewerFixture(t, coronaryFacts, partialAngiogram(4, 6))

	result, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	request := <-fixture.dispatchCalls
	require.NotNil(t, request.PartialExam)
	require.Len(t, request.PartialExam.SeriesInstanceUIDs, 4, "the wholly stored series, and no other")
	require.Equal(t, 4, request.PartialExam.MinimumEligibleViews)
	require.Equal(t, []string{"Left Coronary", "Right Coronary"}, request.PartialExam.EligibleViews)
	require.Empty(t, request.SeriesInstanceUIDs, "not series the user picked: no phase is asked for them")
	require.Equal(t, &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "viewer"}, request.ExamCoverage)
	require.Len(t, fixture.plans, 1)
	require.Equal(t, result.Run.ID, fixture.plans[0].Run.ID)
	require.Equal(t, partialCoverage(4, 6, "viewer"), fixture.plans[0].Executions[0].ExamCoverage, "stored with the execution")
}

// A viewer run on an exam that is complete, or on picked series, is born
// provisional like any execution and is sent as a run on the whole exam.
func TestAViewerRunOnACompleteExamIsARunOnTheWholeExam(t *testing.T) {
	fixture, _ := partialViewerFixture(t, coronaryFacts, partialAngiogram(6, 6))

	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

	require.NoError(t, err)
	request := <-fixture.dispatchCalls
	require.Nil(t, request.PartialExam)
	require.Equal(t, &entity.ExamCoverageWire{Kind: "whole", Reason: "complete_exam"}, request.ExamCoverage)
	require.True(t, fixture.plans[0].Executions[0].ExamCoverage.IsUnknown(), "provisional until it is sent")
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

// Review: a viewer run that will be refused for its exam wakes no
// container. Whether the model has a rule is known without asking it; a
// model that is not known to have one is refused unasked, unless the exam is
// an angiogram with a video stored (growing_exam.go).
func TestAViewerRunRefusedForItsExamDoesNotWakeTheModel(t *testing.T) {
	for name, known := range map[string]func(*fakePartialRuns){
		"the model was never read":           func(store *fakePartialRuns) { delete(store.rules, "container-1") },
		"the model is known to have no rule": func(store *fakePartialRuns) { store.rules["container-1"] = [2]string{"1.3.0", "null"} },
	} {
		t.Run(name, func(t *testing.T) {
			fixture, store := partialViewerFixture(t, coronaryFacts, withoutVideos(partialAngiogram(5, 6)))
			known(store)
			// Its container is stopped: it is not started to be asked.
			fixture.service.ContainerRunning = func(context.Context, string) bool { return false }
			// The model would not answer: it is not asked about itself.
			fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).err = errors.New(apiError.InferenceModelUnavailable)

			_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

			require.EqualError(t, err, apiError.StudyNotCompleteLocally)
			require.Empty(t, store.noted, "nor for its facts")
			require.Empty(t, fixture.plans)
		})
	}
}

// The last image landed between the look that refused the run and the look
// that counts the series: the exam is complete, and the run goes on as a
// run on the whole exam instead of a refusal. So does a run whose modality
// is wholly stored when what is missing is of another one.
func TestAViewerRunOnAnExamThatBecameCompleteMeanwhileIsARunOnTheWholeExam(t *testing.T) {
	t.Run("the exam became complete", func(t *testing.T) {
		fixture, _ := partialViewerFixture(t, coronaryFacts, partialAngiogram(3, 6))
		orthanc := fixture.service.OrthancCommandServiceInterface.(*gateOrthanc)
		orthanc.facts = []orthancAPITypes.StudyStoredFacts{partialAngiogram(3, 6), partialAngiogram(6, 6)}

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		request := <-fixture.dispatchCalls
		require.Nil(t, request.PartialExam)
		require.Equal(t, "whole", request.ExamCoverage.Kind)
	})
	t.Run("every series of the run's modality is stored", func(t *testing.T) {
		exam := partialExam(3, 3, 2)
		for index := range 3 {
			exam.SeriesFacts[index].Modality = "XA"
		}
		fixture, _ := partialViewerFixture(t, coronaryFacts, exam)

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err, "three series, fewer than the minimum of a partial exam, are the whole of what the model takes")
		request := <-fixture.dispatchCalls
		require.Nil(t, request.PartialExam)
		require.Equal(t, "whole", request.ExamCoverage.Kind)
	})
}

// The run is for one modality. Series of another modality the model also
// takes are neither counted towards its minimum nor sent.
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

// withoutVideos is the exam with its series of another modality: none is a
// video that a run on a growing angiogram could read.
func withoutVideos(facts orthancAPITypes.StudyStoredFacts) orthancAPITypes.StudyStoredFacts {
	for index := range facts.SeriesFacts {
		facts.SeriesFacts[index].Modality = "SR"
	}
	return facts
}

// A model without the fact runs on the stored videos of a growing angiogram
// (growing_exam.go), and its result is never said to be of the whole exam. A
// run on picked series is refused as before; the timeout is not for a run a
// user asks.
func TestAViewerRunOfAModelWithoutTheFactAndARunOnPickedSeries(t *testing.T) {
	noRule := map[string]interface{}{"intended_use": "x"}
	t.Run("no fact", func(t *testing.T) {
		fixture, _ := partialViewerFixture(t, noRule, partialAngiogram(5, 6))

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		request := <-fixture.dispatchCalls
		require.Len(t, request.PartialExam.SeriesInstanceUIDs, 5)
		require.Equal(t, 1, request.PartialExam.MinimumEligibleViews)
		require.Equal(t, "partial", request.ExamCoverage.Kind)
	})
	// Only a model whose facts were read and have no rule runs on whatever
	// is stored. One that could not be asked, or whose rule cannot be read,
	// is refused as before, and its container is not started.
	malformed := map[string]interface{}{"input_requirements": map[string]interface{}{"partial_exam": map[string]interface{}{"minimum_series": 0.0}}}
	notAnObject := map[string]interface{}{"input_requirements": "2 series"}
	for name, change := range map[string]func(*viewerRunFixture, *fakePartialRuns){
		"its container is stopped": func(fixture *viewerRunFixture, _ *fakePartialRuns) {
			fixture.service.ContainerRunning = func(context.Context, string) bool { return false }
		},
		"its facts cannot be read": func(fixture *viewerRunFixture, _ *fakePartialRuns) {
			fixture.service.ContainerRunning = func(context.Context, string) bool { return true }
			fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
				return nil, errors.New("no answer")
			}
		},
		"its rule cannot be read": func(fixture *viewerRunFixture, _ *fakePartialRuns) {
			fixture.service.ContainerRunning = func(context.Context, string) bool { return true }
			fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
				return malformed, nil
			}
		},
		"its requirements are not an object": func(fixture *viewerRunFixture, _ *fakePartialRuns) {
			fixture.service.ContainerRunning = func(context.Context, string) bool { return true }
			fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
				return notAnObject, nil
			}
		},
		"the rule kept of it cannot be read": func(_ *viewerRunFixture, store *fakePartialRuns) {
			store.rules["container-1"] = [2]string{"1.3.0", string(partialExamBlock(malformed))}
		},
		"the requirements kept of it cannot be read": func(_ *viewerRunFixture, store *fakePartialRuns) {
			store.rules["container-1"] = [2]string{"1.3.0", string(partialExamBlock(notAnObject))}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, _ := partialViewerFixture(t, nil, partialAngiogram(5, 6))
			change(fixture, fixture.service.PartialExamRuns.(*fakePartialRuns))
			fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).err = errors.New("the model was asked about itself")

			// Twice: the answer kept of the first is no looser.
			for range 2 {
				_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())
				require.EqualError(t, err, apiError.StudyNotCompleteLocally)
			}
			require.Empty(t, fixture.plans)
			require.Empty(t, fixture.quota.reserved)
		})
	}
	// The only video is half stored: refused before the model is woken.
	t.Run("no wholly stored series", func(t *testing.T) {
		exam := partialAngiogram(0, 6)
		exam.SeriesFacts[0].Announced, exam.SeriesFacts[0].Stored, exam.LocalInstances = 2, 1, 1
		fixture, _ := partialViewerFixture(t, noRule, exam)
		fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).err = errors.New("the model was asked about itself")

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.EqualError(t, err, apiError.StudyNotCompleteLocally)
		require.Empty(t, fixture.plans)
	})
	t.Run("the switch is off", func(t *testing.T) {
		fixture, store := partialViewerFixture(t, coronaryFacts, partialAngiogram(5, 6))
		t.Setenv("PARTIAL_EXAM_ENABLED", "false")

		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())

		require.NoError(t, err)
		request := <-fixture.dispatchCalls
		require.Nil(t, request.PartialExam)
		require.Nil(t, request.ExamCoverage)
		require.Nil(t, fixture.plans[0].Executions[0].ExamCoverage)
		require.Empty(t, store.noted, "the facts are not read")
		require.Zero(t, store.writes)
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

// Picked series are all stored while the rest of the exam still arrives: the
// run is made on them as before, and its result is provisional. Recorded as
// one of the whole exam, it could be shown in the place of the automatic run
// (review ss-prov2, 2).
func TestARunOnPickedSeriesOfAGrowingExamIsProvisional(t *testing.T) {
	exam := partialAngiogram(5, 6)
	pickedOnly := storedFacts(func(f *orthancAPITypes.StudyStoredFacts) { f.Picked, f.Series, f.LocalSeries = true, 2, 2 })
	input := viewerRunInput()
	input.SeriesInstanceUIDs, input.RunPhase = []string{exam.SeriesFacts[0].SeriesInstanceUID, exam.SeriesFacts[1].SeriesInstanceUID}, "diagnostic"
	run := func(t *testing.T, whole orthancAPITypes.StudyStoredFacts, enabled string) (serviceTypes.DispatchStudyRequest, *entity.ExamCoverage) {
		fixture, _ := partialViewerFixture(t, coronaryFacts, exam)
		t.Setenv("PARTIAL_EXAM_ENABLED", enabled)
		fixture.service.OrthancCommandServiceInterface.(*gateOrthanc).facts = []orthancAPITypes.StudyStoredFacts{pickedOnly, whole}

		_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

		require.NoError(t, err)
		request := <-fixture.dispatchCalls
		require.Equal(t, input.SeriesInstanceUIDs, request.SeriesInstanceUIDs)
		require.Equal(t, "diagnostic", request.RunPhase)
		require.Nil(t, request.PartialExam, "the model reads what the user picked, by no rule of its own")
		return request, fixture.plans[0].Executions[0].ExamCoverage
	}
	t.Run("still arriving", func(t *testing.T) {
		request, stored := run(t, exam, "true")
		require.Equal(t, entity.ExamCoveragePartial, request.ExamCoverage.Kind)
		require.Equal(t, entity.ExamCoverageReasonPickedSeries, request.ExamCoverage.Reason)
		require.Equal(t, 2, *request.ExamCoverage.SeriesRead)
		require.Equal(t, 6, *request.ExamCoverage.SeriesAnnounced)
		require.True(t, stored.IsProvisional())
		require.False(t, stored.IsUnknown(), "said from the row that creates it")
	})
	t.Run("a retrieval is under way", func(t *testing.T) {
		request, _ := run(t, arrivingExam, "true")
		require.Equal(t, entity.ExamCoveragePartial, request.ExamCoverage.Kind)
	})
	t.Run("the whole exam is stored", func(t *testing.T) {
		request, _ := run(t, partialAngiogram(6, 6), "true")
		require.Equal(t, entity.ExamCoverageWhole, request.ExamCoverage.Kind)
		require.Equal(t, entity.ExamCoverageReasonPickedSeries, request.ExamCoverage.Reason)
	})
	t.Run("the switch is off", func(t *testing.T) {
		request, stored := run(t, exam, "false")
		require.Nil(t, request.ExamCoverage)
		require.Nil(t, stored)
	})
}

// A run a clinician asked for on the stored part of an exam never stands for
// the automatic one: whatever it gave, and whether the model has a rule or
// not, the complete exam is then sent as a run and a job of its own. While the
// clinician's run is made, the automatic one waits. (Which result is shown:
// TestTheResultToShow.)
func TestTheCompleteExamIsRunAfterAClinicianRanTheModelOnAPartOfIt(t *testing.T) {
	for facts, block := range map[string]map[string]interface{}{"a model with a rule": coronaryFacts, "a model without one": {"intended_use": "x"}} {
		for _, ended := range []entity.InferenceIngestionProcessingJobStatus{completed, entity.InferenceIngestionProcessingJobStatusFailed} {
			t.Run(facts+", "+string(ended), func(t *testing.T) {
				fixture := newPartialFixture(t, block, partialExam(5, 6, 0))
				t.Setenv("PARTIAL_EXAM_AUTOMATIC_RUNS", "false")
				_, err := fixture.state.CreateProcessingRunPlan(context.Background(), repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
					Run: repositoryTypes.CreateInferenceIngestionProcessingRun{ID: "run-viewer", TenantID: "tenant-a", StudyInstanceUID: gateStudy, RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest},
					Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
						ID: "execution-viewer", CandidateID: fixture.stored().ID, ModelName: fixture.job.ModelName,
						ExamCoverage: &entity.ExamCoverage{Kind: "partial", Reason: "viewer"},
					}},
				})
				require.NoError(t, err)
				fixture.state.viewerRunsModel = map[string]bool{fixture.job.ModelName: true}
				fixture.exam(partialExam(6, 6, 0))
				fixture.workerPass()
				fixture.requireNoModelStarted()

				viewerRun, early, earlyJob := fixture.state.runs["run-viewer"], fixture.state.executions["execution-viewer"], "job-viewer"
				viewerRun.Phase, early.Status, early.StudyServiceJobID = entity.InferenceIngestionProcessingRunPhaseTerminal, ended, &earlyJob
				fixture.state.runs["run-viewer"], fixture.state.executions["execution-viewer"] = viewerRun, early
				fixture.state.viewerRunsModel = nil
				fixture.workerPass()

				request := fixture.sent()
				require.Nil(t, request.PartialExam)
				require.Equal(t, "whole", request.ExamCoverage.Kind)
				require.NotEqual(t, "run-viewer", *request.ProcessingRunID)
				require.NotEqual(t, earlyJob, *fixture.executionOfRun(*request.ProcessingRunID).StudyServiceJobID)
			})
		}
	}
}

// With PARTIAL_EXAM_ENABLED alone no run starts by itself on a part of an
// exam, whatever the model's rule and the time that passed, also when the
// exam is given up; the run on the complete exam is made as always.
func TestNoAutomaticRunOnAPartOfTheExamWithoutItsOwnSwitch(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(5, 6, 0))
	t.Setenv("PARTIAL_EXAM_AUTOMATIC_RUNS", "")
	fixture.store.unchanged = time.Hour
	require.True(t, partialExamEnabled())

	fixture.workerPass()
	started, err := fixture.service.startPartialRun(context.Background(), fixture.job, fixture.stored(), true)

	require.NoError(t, err)
	require.False(t, started)
	fixture.requireNoModelStarted()
	require.Empty(t, fixture.state.runs)

	fixture.exam(partialExam(6, 6, 0))
	fixture.workerPass()
	request := fixture.sent()
	require.Nil(t, request.PartialExam)
	require.Equal(t, "whole", request.ExamCoverage.Kind)

	t.Setenv("PARTIAL_EXAM_AUTOMATIC_RUNS", "true")
	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	require.False(t, partialExamAutomaticRunsEnabled(), "it needs the first switch")
}

// A container that could not be asked while it slept is asked as soon as it
// is awake for a dispatch, not a minute later.
func TestTheRuleIsReadAtTheFirstWakeAfterAFailedLook(t *testing.T) {
	fixture := newPartialFixture(t, coronaryFacts, partialExam(6, 6, 0))
	read := fixture.service.ModelFacts
	fixture.service.ModelFacts = func(context.Context, entity.InferenceIngestionJob) (map[string]interface{}, error) {
		return nil, errors.New("the container is stopped")
	}
	require.Nil(t, fixture.service.partialExamRuleOf(context.Background(), fixture.job))

	fixture.service.ModelFacts = read
	fixture.service.seedPartialExamRule(context.Background(), fixture.job)

	require.Contains(t, fixture.store.rules[fixture.job.ContainerID][1], `"minimum_series":4`)
}

// factsContainer is one running model container, by its name.
type factsContainer struct {
	dockerTypes.DockerSDKInterface
	name string
}

func (sdk *factsContainer) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	return dockerTypes.GetContainerInfoResult{Name: "/" + sdk.name, Lifecycle: dockerTypes.LifecycleRunning}, nil
}

type modelAddress netip.AddrPort

func (address modelAddress) ModelAddress(context.Context, string) (netip.AddrPort, error) {
	return netip.AddrPort(address), nil
}

// The facts as a model's container serves them (CathEF-CLIP 1.0.8, its texts
// shortened), read by the client the application uses: the rule is beside the
// languages, not in them.
func TestTheRuleIsReadFromTheFactsAsAContainerServesThem(t *testing.T) {
	const texts = `"en":{"Summary":{"Model_Developer":"x"},"Uses_and_directions":{"Intended_use":"x"}},"automaticRunLabels":["DIAGNOSTIC"],"qc":{"version":"1.0.0","requiredViews":["Left Coronary"],"modalities":["XA"]}`
	for name, test := range map[string]struct {
		data  string
		state partialExamRuleState
	}{
		"CathEF-CLIP 1.0.8":     {`{` + texts + `,"input_requirements":{"partial_exam":{"minimum_series":2,"eligible_views":["Left Coronary"]}}}`, partialExamRuleKnown},
		"no requirements":       {`{` + texts + `}`, partialExamRuleNone},
		"a rule not understood": {`{` + texts + `,"input_requirements":{"partial_exam":{"minimum":2}}}`, partialExamRuleUnknown},
		"not an object":         {`{` + texts + `,"input_requirements":[2]}`, partialExamRuleUnknown},
		"not a facts document":  {`{}`, partialExamRuleUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				require.Equal(t, "/api/inference/model-facts", request.URL.Path)
				_, _ = response.Write([]byte(`{"success":true,"message":"Model facts retrieved successfully","data":` + test.data + `}`))
			}))
			defer server.Close()
			t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
			t.Setenv("PARTIAL_EXAM_ENABLED", "true")
			partialExamRules.Clear()
			defer partialExamRules.Clear()
			store := &fakePartialRuns{rules: map[string][2]string{}}
			client := &dockerinference.DockerInferenceAPI{Addresses: modelAddress(netip.MustParseAddrPort(server.Listener.Addr().String()))}
			service := &InferenceCommandService{PartialExamRuns: store, DockerSDKInterface: &factsContainer{name: "cathef-clip"}, DockerInferenceAPIInterface: client}

			require.Equal(t, test.state, service.modelPartialExamRule(context.Background(), "container-facts", "1.0.8"))

			// Known again from what was kept, once the container sleeps.
			partialExamRules.Clear()
			if test.data != "{}" {
				service.DockerSDKInterface = nil
				require.Equal(t, test.state, service.modelPartialExamRule(context.Background(), "container-facts", "1.0.8"))
			}
			if test.state == partialExamRuleKnown {
				facts, err := client.GetModelFacts(context.Background(), "cathef-clip")
				require.NoError(t, err)
				rule := parsePartialExamRule(map[string]interface{}{"input_requirements": facts.InputRequirements})
				require.Equal(t, &partialExamRule{MinimumSeries: 2, EligibleViews: []string{"Left Coronary"}}, rule)
				encoded, err := json.Marshal(facts)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), "minimum_series", "the public model-facts answer is unchanged")
			}
		})
	}
}

// A run on the whole exam is born with a coverage that is not known yet: it is
// said of none that waits or ended unsent, or each would read as provisional.
func TestAnUnsentRunIsNotSaidProvisional(t *testing.T) {
	unknown, part := entity.UnknownExamCoverage(), &entity.ExamCoverage{Kind: "partial", Reason: "viewer"}
	job := "job-1"
	for name, testCase := range map[string]struct {
		runID    string
		status   entity.InferenceIngestionProcessingJobStatus
		job      *string
		coverage *entity.ExamCoverage
		said     bool
	}{
		"waits":                     {"run-1", entity.InferenceIngestionProcessingJobStatusPending, nil, unknown, false},
		"cancelled unsent":          {"run-1", entity.InferenceIngestionProcessingJobStatusCancelled, nil, unknown, false},
		"failed after it was sent":  {"run-1", entity.InferenceIngestionProcessingJobStatusFailed, &job, unknown, true},
		"completed":                 {"run-1", entity.InferenceIngestionProcessingJobStatusCompleted, nil, unknown, true},
		"on a part, waits":          {"run-1", entity.InferenceIngestionProcessingJobStatusPending, nil, part, true},
		"an early automatic, waits": {"partial-exam-1", entity.InferenceIngestionProcessingJobStatusPending, nil, unknown, true},
	} {
		coverage := sentExamCoverage(testCase.runID, entity.InferenceIngestionProcessingJob{
			Status: testCase.status, StudyServiceJobID: testCase.job, ExamCoverage: testCase.coverage,
		})
		require.Equal(t, testCase.said, coverage.IsProvisional(), name)
	}
	require.Nil(t, sentExamCoverage("run-1", entity.InferenceIngestionProcessingJob{Status: entity.InferenceIngestionProcessingJobStatusCompleted}))
}
