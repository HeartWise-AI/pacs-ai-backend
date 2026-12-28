package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// phaseFeedbackJobs is the study-service of tenant-a: on the open exam 7.2 a
// diagnostic job without an execution here (job-legacy) and the post-PCI job
// of the same model (job-pci-2, which may carry a candidate and a processing
// run), and on user-a's private upload 7.1 another post-PCI job. Invented data.
type phaseFeedbackJobs struct {
	application.ProcessingDispatcherInterface
	correlated bool
}

func (jobs *phaseFeedbackJobs) GetJobByID(_ context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJob, bool, error) {
	job := serviceTypes.StudyServiceJob{JobID: jobID, TenantID: &tenantID, StudyInstanceUID: "7.2", ModelName: "DeepCORO-JEPA", Status: "completed"}
	switch jobID {
	case "job-legacy":
	case "job-pci-2":
		job.RunPhase = "post_pci"
	case "job-pci-plan":
		job.PhasePlan = json.RawMessage(`{"phase":"post_pci"}`)
	case "job-pci-private":
		job.RunPhase, job.StudyInstanceUID = "post_pci", "7.1"
	default:
		return serviceTypes.StudyServiceJob{}, false, nil
	}
	if jobs.correlated && job.RunPhase != "" {
		candidateID, runID := "candidate-1", "run-1"
		job.CandidateID, job.ProcessingRunID = &candidateID, &runID
	}
	return job, true, nil
}

// A vote on the run of another procedure phase is refused, however the job is
// named, and nothing is stored: neither a vote of its own nor the vote
// without a report. Votes on diagnostic reports are the ones of before. The
// check runs through requireReportReadable with the upload visibility rule.
func TestFeedbackOnAPhaseJobIsRefused(t *testing.T) {
	for _, correlated := range []bool{false, true} {
		store := newFeedbackStore()
		command, _ := feedbackStoreServices(store)
		command.ResultVisibility = privateUploadOf("7.1")
		command.ProcessingDispatcherInterface = &phaseFeedbackJobs{correlated: correlated}
		vote := func(userID, executionID, jobID string) error {
			data := reportVote(executionID, entity.ApproveFeedbackType)
			data.UserID, data.RunID, data.StudyServiceJobID = userID, "", jobID
			return command.UpdateModelFeedback(signedInAs(userID), data)
		}

		// By job id, by the "ss:" execution id, and with both.
		require.EqualError(t, vote("user-b", "", "job-pci-2"), apiError.FeedbackPhaseNotSupported)
		require.EqualError(t, vote("user-b", "", "job-pci-plan"), apiError.FeedbackPhaseNotSupported)
		for _, executionID := range []string{"ss:job-pci-2"} {
			for _, jobID := range []string{"", "job-pci-2"} {
				err := vote("user-b", executionID, jobID)
				require.Error(t, err)
				if !correlated {
					require.EqualError(t, err, apiError.FeedbackPhaseNotSupported)
				} else {
					// As on master for a job that carries a candidate or a run.
					require.EqualError(t, err, apiError.MissingRecord)
				}
			}
		}
		// Another user's private upload stays "not found": its phase is not told.
		require.EqualError(t, vote("user-b", "", "job-pci-private"), apiError.MissingRecord)
		require.EqualError(t, vote("user-a", "", "job-pci-private"), apiError.FeedbackPhaseNotSupported)
		require.EqualError(t, vote("user-b", "", "job-unknown"), apiError.MissingRecord)
		require.Empty(t, store.feedbacks, "a refused vote stores nothing")

		// A diagnostic job without an execution, and the model as a whole: as before.
		require.NoError(t, vote("user-b", "", "job-legacy"))
		require.NoError(t, vote("user-b", "", ""))
		require.Len(t, store.feedbacks, 1, "both are the vote without a report, as on master")
		stored, ok := store.feedbackFor("")
		require.True(t, ok)
		require.Equal(t, "", stored.ExecutionID)
	}
}
