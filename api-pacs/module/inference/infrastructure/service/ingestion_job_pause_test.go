package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
)

type pausedJobCommands struct {
	repository.InferenceCommandRepositoryInterface
	job entity.InferenceIngestionJob
	// resumes ends the deployment right after the first refusal.
	resumes bool
}

func (commands *pausedJobCommands) UpdateInferenceIngestionJobStatus(tenantID, _ string, status entity.InferenceIngestionJobStatus) error {
	if tenantID != commands.job.TenantID {
		return errors.New(apiError.MissingRecord)
	}
	if commands.job.Status == entity.InferenceIngestionJobStatusPausedForDeploy {
		if commands.resumes {
			commands.job.Status = entity.InferenceIngestionJobStatusRunning
		}
		return errors.New(apiError.InferenceIngestionJobPausedForDeploy)
	}
	commands.job.Status = status
	return nil
}

func (commands *pausedJobCommands) ReleasePausedInferenceIngestionJob(_, _ string, status entity.InferenceIngestionJobStatus, seenAt time.Time) error {
	if commands.job.Status != entity.InferenceIngestionJobStatusPausedForDeploy || !commands.job.UpdatedAt.Equal(seenAt) {
		return errors.New(apiError.InferenceIngestionJobPausedForDeploy)
	}
	commands.job.Status = status
	return nil
}

type pausedJobQueries struct {
	repository.InferenceQueryRepositoryInterface
	commands *pausedJobCommands
}

func (queries pausedJobQueries) SelectInferenceIngestionJobByID(string) (entity.InferenceIngestionJob, error) {
	return queries.commands.job, nil
}

func TestStartAndStopWaitForTheDeploymentThatPausedTheJob(t *testing.T) {
	const paused = entity.InferenceIngestionJobStatusPausedForDeploy
	for name, test := range map[string]struct {
		deployments *lifecycleDeployments
		from        entity.InferenceIngestionJobStatus
		refused     bool
	}{
		"deployment running":        {&lifecycleDeployments{active: true}, paused, true},
		"deployment state unknown":  {&lifecycleDeployments{err: errors.New("down")}, paused, true},
		"abandoned pause":           {&lifecycleDeployments{}, paused, false},
		"another model is deployed": {&lifecycleDeployments{active: true}, entity.InferenceIngestionJobStatusStopped, false},
	} {
		for _, want := range []entity.InferenceIngestionJobStatus{entity.InferenceIngestionJobStatusRunning, entity.InferenceIngestionJobStatusStopped} {
			t.Run(name+"/"+string(want), func(t *testing.T) {
				commands := &pausedJobCommands{job: entity.InferenceIngestionJob{ID: "job", TenantID: "tenant-a", Status: test.from, UpdatedAt: time.Now()}}
				service := &InferenceCommandService{
					InferenceCommandRepositoryInterface: commands,
					InferenceQueryRepositoryInterface:   pausedJobQueries{commands: commands},
					ModelDeploymentOperations:           test.deployments,
				}
				change := service.StartInferenceIngestionJob
				if want == entity.InferenceIngestionJobStatusStopped {
					change = service.StopInferenceIngestionJob
				}
				err := change(context.Background(), "tenant-a", "job")
				if test.refused {
					require.EqualError(t, err, apiError.InferenceIngestionJobPausedForDeploy)
					require.Equal(t, paused, commands.job.Status)
					return
				}
				require.NoError(t, err)
				require.Equal(t, want, commands.job.Status)
			})
		}
	}
}

// The harm: the deployment ended between the refusal and the second look, and
// the click was still answered "paused".
func TestStopSucceedsWhenTheDeploymentEndsMeanwhile(t *testing.T) {
	for _, active := range []bool{true, false} {
		commands := &pausedJobCommands{resumes: true, job: entity.InferenceIngestionJob{ID: "job", TenantID: "tenant-a",
			Status: entity.InferenceIngestionJobStatusPausedForDeploy, UpdatedAt: time.Now()}}
		service := &InferenceCommandService{
			InferenceCommandRepositoryInterface: commands,
			InferenceQueryRepositoryInterface:   pausedJobQueries{commands: commands},
			ModelDeploymentOperations:           &lifecycleDeployments{active: active},
		}
		require.NoError(t, service.StopInferenceIngestionJob(context.Background(), "tenant-a", "job"))
		require.Equal(t, entity.InferenceIngestionJobStatusStopped, commands.job.Status)
	}
}
