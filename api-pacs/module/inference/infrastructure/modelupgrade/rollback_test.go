package modelupgrade

import (
	"bytes"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/errdefs"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/modelmanager"
)

// Every rollback gives the linked jobs back, and decides the same way whether
// those that were RUNNING start again: only when the container they send
// studies to admits requests. A candidate the manager could not confirm as
// unloaded is kept.
func TestRollbackResumesRunningJobsOnlyWhenThePredecessorAdmitsRequests(t *testing.T) {
	restore := "restore:" + testActiveContainerID + ":" + testCandidateID
	running, stopped := entity.InferenceIngestionJobStatusRunning, entity.InferenceIngestionJobStatusStopped
	for _, tc := range []struct {
		name      string
		stage     UpgradeStage
		fail      string // the step that starts the rollback
		activate  bool   // or the activation of the jobs does
		bootstrap bool   // the registered container no longer exists
		open      bool   // the manager reopened the predecessor, with an error
		jobs      []entity.InferenceIngestionJobStatus
		resumed   bool // jobs that were running start again
		removed   bool // the candidate container
	}{
		{name: "drain", stage: UpgradeStageDrain, fail: "drain:" + testActiveContainerID, jobs: []entity.InferenceIngestionJobStatus{running}, removed: true},
		{name: "prepare", stage: UpgradeStagePrepare, fail: "prepare:" + testCandidateID, jobs: []entity.InferenceIngestionJobStatus{running}},
		{name: "activation", stage: UpgradeStageActivate, activate: true, jobs: []entity.InferenceIngestionJobStatus{running}},
		{name: "activation, running and stopped jobs", stage: UpgradeStageActivate, activate: true, jobs: []entity.InferenceIngestionJobStatus{stopped, running}},
		{name: "activation, stopped job", stage: UpgradeStageActivate, activate: true, jobs: []entity.InferenceIngestionJobStatus{stopped}},
		{name: "activation, missing legacy container", stage: UpgradeStageActivate, activate: true, bootstrap: true,
			jobs: []entity.InferenceIngestionJobStatus{running}, resumed: true},
		{name: "activation, candidate not unloaded", stage: UpgradeStageActivate, activate: true, open: true,
			jobs: []entity.InferenceIngestionJobStatus{running, stopped}, resumed: true},
		{name: "prepare, candidate not unloaded", stage: UpgradeStagePrepare, fail: "prepare:" + testCandidateID, open: true,
			jobs: []entity.InferenceIngestionJobStatus{running}, resumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			managerErr := modelmanager.ErrModelBusy
			if tc.open {
				managerErr = errors.New("candidate unload could not be confirmed")
			}
			f.manager.closed = !tc.open
			f.manager.fail[restore] = managerErr
			if tc.bootstrap {
				f.docker.activeErr = errdefs.ErrNotFound
				f.manager.fail["restore::"+testCandidateID] = managerErr
			}
			if tc.fail != "" {
				f.manager.fail[tc.fail] = errors.New("step failed")
			}
			jobs := &coordinatorIngestionJobs{events: f.events, plan: linkedJobsPlan(tc.jobs...)}
			if tc.activate {
				jobs.activateErr = errors.New("activation conflict")
			}
			f.coordinator.ingestionJobs = jobs
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)

			_, err := f.upgrade(t)
			failure := assertUpgradeStage(t, err, tc.stage)
			if !failure.RollbackAttempted || !errors.Is(failure.RollbackErr, managerErr) {
				t.Fatalf("rollback error = %v", failure.RollbackErr)
			}
			// Stopped jobs are given back in every case.
			if jobs.restoredPlan != jobs.plan || jobs.resumeRunning != tc.resumed {
				t.Fatalf("restored=%v resume running=%v, events = %v", jobs.restoredPlan != nil, jobs.resumeRunning, *f.events)
			}
			leftPaused := slices.Contains(tc.jobs, running) && !tc.resumed
			if strings.Contains(failure.RollbackErr.Error(), "running ingestion jobs were left paused") != leftPaused ||
				!strings.Contains(logged.String(), "step=restore_predecessor") {
				t.Fatalf("rollback error = %v, log = %q", failure.RollbackErr, logged.String())
			}
			// A candidate the manager could not give up is kept as evidence.
			if slices.Contains(f.docker.removed, testCandidateID) != tc.removed {
				t.Fatalf("removed containers = %v", f.docker.removed)
			}
		})
	}
}
