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

// A job that was RUNNING is not resumed while the container it sends studies
// to refuses them. Every rollback path decides this the same way.
func TestRollbackLeavesRunningJobsPausedWhileThePredecessorIsClosed(t *testing.T) {
	restore := "restore:" + testActiveContainerID + ":" + testCandidateID
	for _, tc := range []struct {
		name      string
		stage     UpgradeStage
		fail      string // the step that starts the rollback
		activate  bool   // or the activation of the jobs does
		bootstrap bool   // the registered container no longer exists
		status    entity.InferenceIngestionJobStatus
		resumed   bool
		removed   bool // the candidate container
	}{
		{name: "drain", stage: UpgradeStageDrain, fail: "drain:" + testActiveContainerID, status: entity.InferenceIngestionJobStatusRunning, removed: true},
		{name: "prepare", stage: UpgradeStagePrepare, fail: "prepare:" + testCandidateID, status: entity.InferenceIngestionJobStatusRunning},
		{name: "activation", stage: UpgradeStageActivate, activate: true, status: entity.InferenceIngestionJobStatusRunning},
		{name: "activation, stopped job", stage: UpgradeStageActivate, activate: true, status: entity.InferenceIngestionJobStatusStopped, resumed: true},
		{name: "activation, missing legacy container", stage: UpgradeStageActivate, activate: true, bootstrap: true,
			status: entity.InferenceIngestionJobStatusRunning, resumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			busy := modelmanager.ErrModelBusy
			f.manager.closed = true
			f.manager.fail[restore] = busy
			if tc.bootstrap {
				f.docker.activeErr = errdefs.ErrNotFound
				f.manager.fail["restore::"+testCandidateID] = busy
			}
			if tc.fail != "" {
				f.manager.fail[tc.fail] = errors.New("step failed")
			}
			jobs := &coordinatorIngestionJobs{events: f.events, plan: linkedJobsPlan(tc.status)}
			if tc.activate {
				jobs.activateErr = errors.New("activation conflict")
			}
			f.coordinator.ingestionJobs = jobs
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)

			_, err := f.upgrade(t)
			failure := assertUpgradeStage(t, err, tc.stage)
			if !failure.RollbackAttempted || !errors.Is(failure.RollbackErr, busy) {
				t.Fatalf("rollback error = %v", failure.RollbackErr)
			}
			if (jobs.restoredPlan != nil) != tc.resumed {
				t.Fatalf("jobs resumed = %v, events = %v", jobs.restoredPlan != nil, *f.events)
			}
			if strings.Contains(logged.String(), "event=ingestion_jobs_left_paused") == tc.resumed ||
				!strings.Contains(logged.String(), "step=restore_predecessor") {
				t.Fatalf("log = %q", logged.String())
			}
			// A candidate the manager could not give up is kept as evidence.
			if slices.Contains(f.docker.removed, testCandidateID) != tc.removed {
				t.Fatalf("removed containers = %v", f.docker.removed)
			}
		})
	}
}
