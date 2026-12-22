package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	orthancEntity "api-pacs/module/orthanc/domain/entity"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// privateUploads is a tenant whose only upload is user-a's private study.
type privateUploads struct{ study string }

func (uploads privateUploads) SelectTenantUploadsAnyState(_ context.Context, tenantID string, studies []string) ([]orthancEntity.StudyUpload, error) {
	if tenantID == "tenant-a" && len(studies) == 1 && studies[0] == uploads.study {
		return []orthancEntity.StudyUpload{{TenantID: tenantID, StudyInstanceUID: uploads.study, UploadedByUserID: "user-a"}}, nil
	}
	return nil, nil
}

// privateUploadOf is the rule the read routes use, over one private upload.
func privateUploadOf(study string) StudyResultVisibility {
	return &orthancRepository.UploadResultVisibility{Uploads: privateUploads{study: study}}
}

type brokenVisibility struct{}

func (brokenVisibility) ResultsVisible(context.Context, string, string) (bool, error) {
	return false, errors.New("connection reset")
}

func signedInAs(userID string, permissions ...string) context.Context {
	ctx := context.WithValue(context.Background(), iamTypes.UserIDCtx, userID)
	return accessctx.WithAccess(ctx, accessEntity.ForRole("USER", &accessEntity.CustomRole{Permissions: permissions}))
}

// User B cancelled the run of user A's private upload: 200 with the run
// detail, while reading the same run answered 404.
func TestCancelProcessingRunFollowsTheVisibilityOfTheRead(t *testing.T) {
	for _, test := range []struct {
		name       string
		ctx        context.Context
		userID     string
		visibility StudyResultVisibility
		wantErr    string
	}{
		{"uploader", signedInAs("user-a"), "user-a", privateUploadOf("1.2.3"), ""},
		{"another user of the tenant", signedInAs("user-b"), "user-b", privateUploadOf("1.2.3"), apiError.MissingRecord},
		{"holder of uploads.view_all", signedInAs("user-c", accessEntity.PermUploadsViewAll), "user-c", privateUploadOf("1.2.3"), ""},
		{"study of the tenant", signedInAs("user-b"), "user-b", privateUploadOf("9.9.9"), ""},
		{"unknown visibility", signedInAs("user-a"), "user-a", brokenVisibility{}, apiError.DatabaseError},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, repository, publisher := cancelFixture(
				entity.InferenceIngestionProcessingRunTriggerViewerRequest,
				cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
			)
			service.ResultVisibility = test.visibility

			detail, err := service.CancelProcessingRun(test.ctx, serviceTypes.CancelProcessingRun{
				TenantID: "tenant-a", RunID: "run-1", UserID: test.userID,
			})
			_, readErr := (&InferenceQueryService{
				InferenceProcessingRunRepositoryInterface: repository, ResultVisibility: test.visibility,
			}).GetProcessingRunDetail(test.ctx, serviceTypes.GetProcessingRunDetail{TenantID: "tenant-a", RunID: "run-1"})

			if test.wantErr == "" {
				require.NoError(t, readErr)
				require.NoError(t, err)
				require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, repository.executions[0].Status)
				return
			}
			require.EqualError(t, readErr, test.wantErr)
			require.EqualError(t, err, test.wantErr)
			require.Equal(t, serviceTypes.ProcessingRunDetail{}, detail, "no detail of the run")
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusPending, repository.executions[0].Status)
			require.Nil(t, repository.run.CancelledAt)
			require.Empty(t, repository.marks)
			require.Empty(t, repository.transitions)
			require.Empty(t, publisher.notifications)
		})
	}

	// Nor does an ended run tell another user anything.
	service, _, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerViewerRequest,
		cancelExecution("done", entity.InferenceIngestionProcessingJobStatusCompleted, "job-1"),
	)
	service.ResultVisibility = privateUploadOf("1.2.3")
	_, err := service.CancelProcessingRun(signedInAs("user-b"), serviceTypes.CancelProcessingRun{TenantID: "tenant-a", RunID: "run-1", UserID: "user-b"})
	require.EqualError(t, err, apiError.MissingRecord)
}

// A reprocess answered 409 for a study with an active run and started every
// ingestion model on another user's private upload otherwise.
func TestManualReprocessOfAnotherUsersPrivateUploadIsNotFound(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerViewerRequest,
		cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	service.ResultVisibility = privateUploadOf("1.2.3")
	reprocess := func(ctx context.Context, userID string) error {
		_, err := service.CreateManualStudyProcessingRun(ctx, serviceTypes.CreateStudyProcessingRun{
			TenantID: "tenant-a", StudyInstanceUID: "1.2.3", UserID: &userID,
		})
		return err
	}

	require.EqualError(t, reprocess(signedInAs("user-b", accessEntity.PermProcessingManage), "user-b"), apiError.MissingRecord)
	require.Empty(t, repository.created)
	require.EqualError(t, reprocess(signedInAs("user-a", accessEntity.PermProcessingManage), "user-a"), apiError.DuplicateRecord)
	require.EqualError(t, reprocess(signedInAs("user-c", accessEntity.PermProcessingManage, accessEntity.PermUploadsViewAll), "user-c"), apiError.DuplicateRecord)
}

// voteReferences resolves the run a vote names to its study.
type voteReferences struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	studies []string
	err     error
	asked   []string
}

func (references *voteReferences) SelectReportStudies(_ context.Context, tenantID, runID, executionID, studyServiceJobID string) ([]string, error) {
	references.asked = []string{tenantID, runID, executionID, studyServiceJobID}
	return references.studies, references.err
}

func TestVoteOnAReportTheUserCannotReadIsNotFound(t *testing.T) {
	for _, test := range []struct {
		name       string
		ctx        context.Context
		references *voteReferences
		wantErr    string
	}{
		{"uploader", signedInAs("user-a"), &voteReferences{studies: []string{"1.2.3"}}, ""},
		{"another user", signedInAs("user-b"), &voteReferences{studies: []string{"1.2.3"}}, apiError.MissingRecord},
		{"one of two studies hidden", signedInAs("user-b"), &voteReferences{studies: []string{"9.9.9", "1.2.3"}}, apiError.MissingRecord},
		{"uploads.view_all", signedInAs("user-c", accessEntity.PermUploadsViewAll), &voteReferences{studies: []string{"1.2.3"}}, ""},
		// A direct prediction has no stored execution: accepted as before.
		{"unknown reference", signedInAs("user-b"), &voteReferences{}, ""},
		{"lookup failed", signedInAs("user-a"), &voteReferences{err: errors.New(apiError.DatabaseError)}, apiError.DatabaseError},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFeedbackStore()
			command, _ := feedbackStoreServices(store)
			command.ResultVisibility = privateUploadOf("1.2.3")
			command.InferenceProcessingRunRepositoryInterface = test.references

			err := command.UpdateModelFeedback(test.ctx, reportVote("execution-1", entity.ApproveFeedbackType))

			require.Equal(t, []string{"tenant-a", "run-execution-1", "execution-1", ""}, test.references.asked)
			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				require.Empty(t, store.feedbacks)
				return
			}
			require.NoError(t, err)
			require.Len(t, store.feedbacks, 1)
		})
	}

	// A vote on the model as a whole names no report and asks nothing.
	command, _ := feedbackStoreServices(newFeedbackStore())
	command.ResultVisibility = privateUploadOf("1.2.3")
	vote := reportVote("", entity.ApproveFeedbackType)
	vote.RunID = ""
	require.NoError(t, command.UpdateModelFeedback(signedInAs("user-b"), vote))
}

func TestSelectReportStudiesAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	database.MustExec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'race-ss-job' WHERE id = 'race-execution'`)
	runs := &repository.InferenceProcessingRunRepositoryCircuitBreaker{
		InferenceProcessingRunRepositoryInterface: &repository.InferenceProcessingRunRepository{
			PostgresSQLDBHandlerInterface: &postgresql.PostgreSQLDBHandler{Conn: database},
		},
	}
	for _, test := range []struct {
		name, tenant, run, execution, job string
		want                              []string
	}{
		{"run", raceTenant, "race-run", "", "", []string{"6.1"}},
		{"execution", raceTenant, "", "race-execution", "", []string{"6.1"}},
		{"job", raceTenant, "", "", "race-ss-job", []string{"6.1"}},
		{"everything, once", raceTenant, "race-run", "race-execution", "race-ss-job", []string{"6.1"}},
		{"nothing stored", raceTenant, "", "predict-1", "", []string{}},
		{"job not looked up next to an execution", raceTenant, "", "predict-1", "race-ss-job", []string{}},
		{"another tenant", "other-tenant", "race-run", "race-execution", "race-ss-job", []string{}},
	} {
		studies, err := runs.SelectReportStudies(context.Background(), test.tenant, test.run, test.execution, test.job)
		require.NoError(t, err, test.name)
		require.Equal(t, test.want, studies, test.name)
	}
}
