package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type stuckCase struct {
	trigger   entity.InferenceIngestionProcessingRunTrigger
	status    entity.InferenceIngestionProcessingJobStatus
	jobID     string
	unchanged time.Duration
	job       *serviceTypes.StudyServiceJob
	lookupErr error
}

// runStuckCycles runs the reconciliation worker the given number of times on
// one run with one execution, as if it had been unchanged for a while.
func runStuckCycles(t *testing.T, test stuckCase, cycles int) (*reconciliationWorkerRunRepository, *recordingInferenceQuotaManager, []ProcessingReconciliationCycleMetrics) {
	t.Helper()
	runID, userID := "run-stuck", "user-a"
	changedAt := time.Now().Add(-test.unchanged)
	execution := entity.InferenceIngestionProcessingJob{
		ID: "execution-stuck", ProcessingRunID: &runID, CandidateID: "candidate-stuck", TenantID: "tenant-a",
		ModelName: "EchoPrime", Status: test.status, UpdatedAt: changedAt,
	}
	dispatcher := &reconciliationWorkerDispatcher{jobIDErr: test.lookupErr, runErr: test.lookupErr}
	if test.jobID != "" {
		execution.StudyServiceJobID = &test.jobID
		if test.job != nil {
			dispatcher.jobsByID = map[string]serviceTypes.StudyServiceJob{test.jobID: *test.job}
		}
	}
	runs := &reconciliationWorkerRunRepository{
		runs: []entity.InferenceIngestionProcessingRun{{
			ID: runID, TenantID: "tenant-a", StudyInstanceUID: "study-1", RunTrigger: test.trigger,
			Phase: entity.InferenceIngestionProcessingRunPhaseQueued, RequestedByUserID: &userID,
		}},
		executions: map[string][]entity.InferenceIngestionProcessingJob{runID: {execution}},
	}
	quota := &recordingInferenceQuotaManager{}
	recorder := &reconciliationMetricsRecorderTestDouble{}
	service := &InferenceCommandService{
		InferenceProcessingRunRepositoryInterface: runs,
		InferenceQueryRepositoryInterface: &reconciliationWorkerQueryRepository{candidates: map[string]entity.InferenceIngestionCandidate{
			"candidate-stuck": {
				ID: "candidate-stuck", TenantID: "tenant-a", StudyInstanceUID: "study-1",
				Status: entity.InferenceIngestionCandidateStatusRetrieved, RetrievedAt: &changedAt,
			},
		}},
		ProcessingDispatcherInterface:           dispatcher,
		ProcessingReconciliationMetricsRecorder: recorder,
		InferenceQuotaManagerInterface:          quota,
	}
	for cycle := 0; cycle < cycles; cycle++ {
		require.NoError(t, service.ExecuteInferenceIngestionReconciliationWorker(context.Background()))
	}
	return runs, quota, recorder.cycles
}

// Every state an execution can wait in has an exit, whoever asked for the run.
func TestEveryWaitingExecutionReachesAFinalState(t *testing.T) {
	triggers := []entity.InferenceIngestionProcessingRunTrigger{
		entity.InferenceIngestionProcessingRunTriggerAuto,
		entity.InferenceIngestionProcessingRunTriggerManualReprocess,
		entity.InferenceIngestionProcessingRunTriggerViewerRequest,
	}
	for _, trigger := range triggers {
		for _, status := range []entity.InferenceIngestionProcessingJobStatus{
			entity.InferenceIngestionProcessingJobStatusPending,
			entity.InferenceIngestionProcessingJobStatusQueued,
			entity.InferenceIngestionProcessingJobStatusRunning,
		} {
			for _, jobID := range []string{"", "lost-job"} {
				t.Run(fmt.Sprintf("%s %s job=%q", trigger, status, jobID), func(t *testing.T) {
					runs, _, cycles := runStuckCycles(t, stuckCase{
						trigger: trigger, status: status, jobID: jobID, unchanged: 25 * time.Hour,
					}, 2)
					execution := runs.executions["run-stuck"][0]
					require.True(t, execution.Status.IsTerminal(), execution.Status)
					require.NotNil(t, execution.CompletedAt)
					require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, runs.runs[0].Phase)
					closed := 0
					for _, cycle := range cycles {
						closed += cycle.ClosedStuck
					}
					require.Equal(t, 1, closed, "counted once")
				})
			}
		}
	}
}

func TestLostStudyServiceJobIsClosedOnlyWhenTwoCyclesMissIt(t *testing.T) {
	stuck := stuckCase{
		trigger: entity.InferenceIngestionProcessingRunTriggerAuto,
		status:  entity.InferenceIngestionProcessingJobStatusRunning, jobID: "lost-job", unchanged: 70 * time.Minute,
	}
	runs, _, cycles := runStuckCycles(t, stuck, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, runs.executions["run-stuck"][0].Status)
	require.True(t, runs.runs[0].AttentionRequired)
	require.Zero(t, cycles[0].ClosedStuck)

	runs, quota, _ := runStuckCycles(t, stuck, 2)
	execution := runs.executions["run-stuck"][0]
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, execution.Status)
	require.Contains(t, *execution.ErrorMessage, "study-service no longer has its job")
	require.Empty(t, quota.refunded, "the model may have run")
	require.NotEmpty(t, quota.released)
}

func TestWaitingExecutionIsNotClosedEarly(t *testing.T) {
	jobRunID, candidateID := "run-stuck", "candidate-stuck"
	runningJob := &serviceTypes.StudyServiceJob{
		JobID: "job", ProcessingRunID: &jobRunID, CandidateID: &candidateID, StudyInstanceUID: "study-1", ModelName: "EchoPrime", Status: "running",
	}
	retryingJob := *runningJob
	retryingJob.Status = "retry_wait"
	auto := entity.InferenceIngestionProcessingRunTriggerAuto
	running := entity.InferenceIngestionProcessingJobStatusRunning
	for name, test := range map[string]stuckCase{
		"job missing for a short time": {trigger: auto, status: entity.InferenceIngestionProcessingJobStatusQueued, jobID: "job", unchanged: 50 * time.Minute},
		"study-service unreachable":    {trigger: auto, status: running, jobID: "job", unchanged: 72 * time.Hour, lookupErr: errors.New("connection refused")},
		"job still running":            {trigger: auto, status: running, jobID: "job", unchanged: 72 * time.Hour, job: runningJob},
		"job between two attempts":     {trigger: auto, status: running, jobID: "job", unchanged: 72 * time.Hour, job: &retryingJob},
		"requested run not sent yet": {
			trigger: entity.InferenceIngestionProcessingRunTriggerManualReprocess,
			status:  entity.InferenceIngestionProcessingJobStatusPending, unchanged: 23 * time.Hour,
		},
	} {
		t.Run(name, func(t *testing.T) {
			runs, _, cycles := runStuckCycles(t, test, 2)
			require.Equal(t, test.status, runs.executions["run-stuck"][0].Status)
			require.Zero(t, cycles[0].ClosedStuck+cycles[1].ClosedStuck)
		})
	}
}

func TestRequestedRunThatWasNeverSentIsRefunded(t *testing.T) {
	runs, quota, _ := runStuckCycles(t, stuckCase{
		trigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest,
		status:  entity.InferenceIngestionProcessingJobStatusPending, unchanged: 25 * time.Hour,
	}, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, runs.executions["run-stuck"][0].Status)
	require.True(t, hasProcessingRunAttentionReason(
		runs.runs[0].AttentionReasons, entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	), "the run says why after the cycle too")
	require.NotEmpty(t, quota.refunded)
	require.Empty(t, quota.released)
}

func TestConflictingStudyServiceJobIsReportedThenClosed(t *testing.T) {
	otherRunID, runID, candidateID := "another-run", "run-stuck", "candidate-stuck"
	for name, job := range map[string]serviceTypes.StudyServiceJob{
		"job of another run":  {JobID: "job", ProcessingRunID: &otherRunID, CandidateID: &candidateID, StudyInstanceUID: "study-1", ModelName: "EchoPrime", Status: "running"},
		"status not accepted": {JobID: "job", ProcessingRunID: &runID, CandidateID: &candidateID, StudyInstanceUID: "study-1", ModelName: "EchoPrime", Status: "exploded"},
	} {
		t.Run(name, func(t *testing.T) {
			stuck := stuckCase{
				trigger: entity.InferenceIngestionProcessingRunTriggerManualReprocess,
				status:  entity.InferenceIngestionProcessingJobStatusQueued, jobID: "job", unchanged: 3 * time.Hour, job: &job,
			}
			runs, _, _ := runStuckCycles(t, stuck, 1)
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, runs.executions["run-stuck"][0].Status)

			stuck.unchanged = 25 * time.Hour
			runs, _, cycles := runStuckCycles(t, stuck, 1)
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, runs.executions["run-stuck"][0].Status)
			require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, runs.runs[0].Phase)
			require.Equal(t, 1, cycles[0].ClosedStuck)
		})
	}
}

// conflictFixture is one automatic run whose executions share a candidate.
func conflictFixture(executions []entity.InferenceIngestionProcessingJob, jobs map[string]serviceTypes.StudyServiceJob) (*reconciliationWorkerRunRepository, *InferenceCommandService, *reconciliationMetricsRecorderTestDouble) {
	runID := "run-stuck"
	runs := &reconciliationWorkerRunRepository{
		runs: []entity.InferenceIngestionProcessingRun{{
			ID: runID, TenantID: "tenant-a", StudyInstanceUID: "study-1", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
			Phase: entity.InferenceIngestionProcessingRunPhaseQueued,
		}},
		executions: map[string][]entity.InferenceIngestionProcessingJob{runID: executions},
	}
	retrievedAt := time.Now().Add(-25 * time.Hour)
	recorder := &reconciliationMetricsRecorderTestDouble{}
	return runs, &InferenceCommandService{
		InferenceProcessingRunRepositoryInterface: runs,
		InferenceQueryRepositoryInterface: &reconciliationWorkerQueryRepository{candidates: map[string]entity.InferenceIngestionCandidate{
			"candidate-stuck": {
				ID: "candidate-stuck", TenantID: "tenant-a", StudyInstanceUID: "study-1",
				Status: entity.InferenceIngestionCandidateStatusRetrieved, RetrievedAt: &retrievedAt,
			},
		}},
		ProcessingDispatcherInterface:           &reconciliationWorkerDispatcher{jobsByID: jobs},
		ProcessingReconciliationMetricsRecorder: recorder,
	}, recorder
}

func queuedExecution(id, model, jobID string, unchanged time.Duration) entity.InferenceIngestionProcessingJob {
	runID := "run-stuck"
	return entity.InferenceIngestionProcessingJob{
		ID: id, ProcessingRunID: &runID, CandidateID: "candidate-stuck", TenantID: "tenant-a", ModelName: model,
		StudyServiceJobID: &jobID, Status: entity.InferenceIngestionProcessingJobStatusQueued, UpdatedAt: time.Now().Add(-unchanged),
	}
}

// A job that cannot be applied to one execution does not hold back the others,
// and the run keeps saying why the execution was closed.
func TestConflictOfOneExecutionDoesNotStopTheOthers(t *testing.T) {
	runID, otherCandidate, candidateID := "run-stuck", "another-candidate", "candidate-stuck"
	otherRun := "another-run"
	for name, unchanged := range map[string]time.Duration{"reported": 3 * time.Hour, "closed": 25 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			runs, service, recorder := conflictFixture([]entity.InferenceIngestionProcessingJob{
				queuedExecution("execution-conflict", "ModelA", "job-a", unchanged),
				queuedExecution("execution-done", "ModelB", "job-b", unchanged),
			}, map[string]serviceTypes.StudyServiceJob{
				"job-a": {JobID: "job-a", ProcessingRunID: &otherRun, CandidateID: &otherCandidate, StudyInstanceUID: "another-study", ModelName: "ModelA", Status: "running"},
				"job-b": {JobID: "job-b", ProcessingRunID: &runID, CandidateID: &candidateID, StudyInstanceUID: "study-1", ModelName: "ModelB", Status: "completed"},
			})
			require.NoError(t, service.ExecuteInferenceIngestionReconciliationWorker(context.Background()))

			require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, runs.executions[runID][1].Status)
			require.True(t, hasProcessingRunAttentionReason(
				runs.runs[0].AttentionReasons, entity.InferenceIngestionProcessingRunAttentionStateConflict))
			if name == "closed" {
				require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, runs.executions[runID][0].Status)
				require.Zero(t, recorder.cycles[0].Failed)
			} else {
				require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, runs.executions[runID][0].Status)
				require.Equal(t, 1, recorder.cycles[0].Failed)
			}
		})
	}
}

// study-service renamed the model after the job was sent: the job is still the
// one the execution is bound to, so its result is taken.
func TestLostCallbackOfARenamedModelIsRecovered(t *testing.T) {
	runID, candidateID := "run-stuck", "candidate-stuck"
	runs, service, _ := conflictFixture(
		[]entity.InferenceIngestionProcessingJob{queuedExecution("execution-1", "EchoAlign (research use only)", "job-1", 25*time.Hour)},
		map[string]serviceTypes.StudyServiceJob{"job-1": {
			JobID: "job-1", ProcessingRunID: &runID, CandidateID: &candidateID, StudyInstanceUID: "study-1", ModelName: "EchoAlign", Status: "completed",
		}})
	require.NoError(t, service.ExecuteInferenceIngestionReconciliationWorker(context.Background()))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, runs.executions[runID][0].Status)
}

// A study can arrive long after its run was created: its dispatch is about to
// start, or already handing over, and must not find the execution closed.
func TestExecutionOfAStudyThatJustArrivedIsNotClosed(t *testing.T) {
	now := time.Now()
	config := configuredProcessingReconciliation()
	old := now.Add(-48 * time.Hour)
	run := entity.InferenceIngestionProcessingRun{ID: "run-stuck", TenantID: "tenant-a", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto}
	execution := entity.InferenceIngestionProcessingJob{
		ID: "execution-1", CandidateID: "candidate-stuck", ModelName: "ModelA",
		Status: entity.InferenceIngestionProcessingJobStatusPending, UpdatedAt: old,
	}
	service := &InferenceCommandService{}
	for name, retrieved := range map[string]time.Duration{"a moment ago": time.Second, "an hour ago": time.Hour} {
		retrievedAt := now.Add(-retrieved)
		candidate := entity.InferenceIngestionCandidate{
			ID: "candidate-stuck", TenantID: "tenant-a", Status: entity.InferenceIngestionCandidateStatusRetrieved, RetrievedAt: &retrievedAt,
		}
		require.False(t, func() (closes bool) {
			defer func() { _ = recover() }() // past the age checks the bare service cannot dispatch
			return service.redispatchOrphanedExecution(run, candidate, execution, now, config).ShouldClose
		}(), name)
	}
	justNow := now.Add(-time.Second)
	requested := run
	requested.RunTrigger = entity.InferenceIngestionProcessingRunTriggerManualReprocess
	require.False(t, neverSentCloseDue(requested, entity.InferenceIngestionCandidate{
		Status: entity.InferenceIngestionCandidateStatusRetrieved, RetrievedAt: &justNow,
	}, execution, now, config))

	runs, closing, _ := conflictFixture([]entity.InferenceIngestionProcessingJob{execution}, nil)
	release := studyServiceDispatchHandoffs.acquire(studyServiceDispatchKey("tenant-a", "run-stuck", "candidate-stuck", "ModelA"))
	defer release()
	closed, err := closing.closeUnrecoverableOrphanedExecution(context.Background(), run, execution, now, orphanedExecutionRecoveryResult{
		SkipReason: entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan, Reason: "too old",
	})
	require.NoError(t, err)
	require.False(t, closed, "its dispatch is handing it over")
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusPending, runs.executions["run-stuck"][0].Status)
}

func TestFailedDispatchIsPublished(t *testing.T) {
	runs, service, _ := conflictFixture([]entity.InferenceIngestionProcessingJob{{
		ID: "execution-1", CandidateID: "candidate-stuck", ModelName: "ModelA", Status: entity.InferenceIngestionProcessingJobStatusPending,
	}}, nil)
	publisher := &recordingWorklistNotificationPublisher{}
	service.WorklistNotificationPublisherInterface = publisher
	runID := "run-stuck"
	service.recordFailedProcessingDispatchWithAttention(
		context.Background(), entity.InferenceIngestionCandidate{ID: "candidate-stuck", TenantID: "tenant-a"},
		entity.InferenceIngestionJob{ModelName: "ModelA"}, serviceTypes.DispatchStudyRequest{ProcessingRunID: &runID, Modality: "US"},
		errors.New("connection reset"), entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, runs.executions[runID][0].Status)
	require.Len(t, publisher.notifications, 1)
	require.Equal(t, 1, publisher.notifications[0].FailedModels)
}
