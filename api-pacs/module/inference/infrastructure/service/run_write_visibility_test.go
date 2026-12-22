package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	orthancEntity "api-pacs/module/orthanc/domain/entity"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// privateUploads is a tenant whose only upload is user-a's private study.
type privateUploads struct{ study string }

func (uploads privateUploads) SelectTenantUploadsAnyState(_ context.Context, tenantID string, studies []string) ([]orthancEntity.StudyUpload, error) {
	if len(studies) == 1 && studies[0] == uploads.study {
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

// reportJobs is the study-service that knows two jobs of the race tenant.
type reportJobs struct {
	application.ProcessingDispatcherInterface
	studies map[string]string
	down    bool
}

func (jobs *reportJobs) GetJobByID(_ context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJob, bool, error) {
	study, found := jobs.studies[jobID]
	if jobs.down || tenantID != raceTenant {
		return serviceTypes.StudyServiceJob{}, false, errors.New("dial tcp: connect: connection refused")
	}
	job := serviceTypes.StudyServiceJob{JobID: jobID, StudyInstanceUID: study, TenantID: &tenantID}
	if !strings.HasPrefix(jobID, "direct-") {
		candidateID := "candidate"
		job.CandidateID = &candidateID
	}
	return job, found, nil
}

// A vote names its report by run, execution and study-service job. Every one
// of them has to be a report the user can read, and the same one: a private
// report, an unknown one and a mix of two are the same answer.
func TestVoteNamesOneReportTheUserCanReadAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	clearLog := func() {
		_, _ = database.Exec(`DELETE FROM medlog_outbox WHERE tenant_id = $1`, raceTenant)
		_, _ = database.Exec(`DELETE FROM medlog_chain WHERE tenant_id = $1`, raceTenant)
	}
	clearLog()
	t.Cleanup(clearLog)
	// 6.1 (race-*) is user-a's private upload, 6.2 (open-*) a study of the tenant.
	database.MustExec(`UPDATE ingestion_processing_jobs SET study_service_job_id = 'race-ss-job' WHERE id = 'race-execution'`)
	database.MustExec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
		) VALUES ('open-cand', $1, 'race-job', '6.2', now(), now(), now(), 'RETRIEVED')`, raceTenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('open-run', $1, '6.2', 1, 'AUTO', 'QUEUED')`, raceTenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id)
		VALUES ('open-execution', 'open-run', 'open-cand', $1, 'EchoModel', 'completed', 'open-ss-job')`, raceTenant)

	recorder := &medlog.Recorder{DB: database}
	predict := func(userID string) string {
		runID, err := recorder.RecordExecution(context.Background(), raceTenant, medlog.Source{
			Source: medlog.SourceDirectPredict, ModelName: "EchoModel", StudyInstanceUID: "6.1", UserID: userID, Status: "completed",
		}, time.Now(), time.Now())
		require.NoError(t, err)
		return runID
	}
	predictionA, predictionB := predict("user-a"), predict("user-b")
	jobs := &reportJobs{studies: map[string]string{"race-ss-job": "6.1", "open-ss-job": "6.2", "direct-private": "6.1", "direct-open": "6.2"}}

	vote := func(userID, run, execution, job string) error {
		store := newFeedbackStore()
		command, _ := feedbackStoreServices(store)
		command.ResultVisibility = privateUploadOf("6.1")
		command.MedLog = recorder
		command.ProcessingDispatcherInterface = jobs
		command.InferenceProcessingRunRepositoryInterface = &repository.InferenceProcessingRunRepositoryCircuitBreaker{
			InferenceProcessingRunRepositoryInterface: &repository.InferenceProcessingRunRepository{
				PostgresSQLDBHandlerInterface: &postgresql.PostgreSQLDBHandler{Conn: database},
			},
		}
		data := reportVote(execution, entity.ApproveFeedbackType)
		data.TenantID, data.UserID, data.RunID, data.StudyServiceJobID = raceTenant, userID, run, job
		err := command.UpdateModelFeedback(signedInAs(userID), data)
		if err != nil {
			require.Empty(t, store.feedbacks)
		}
		return err
	}
	for _, chained := range []bool{false, true} {
		if chained {
			_, err := (&medlog.Worker{DB: database}).Chain(context.Background())
			require.NoError(t, err)
		}
		for _, test := range []struct {
			name, user, run, execution, job string
			accepted                        bool
		}{
			{"nothing: the model as a whole", "user-b", "", "", "", true},
			{"readable report", "user-b", "open-run", "open-execution", "open-ss-job", true},
			{"readable run", "user-b", "open-run", "", "", true},
			{"readable execution", "user-b", "", "open-execution", "", true},
			{"readable job of a run", "user-b", "open-run", "", "open-ss-job", true},
			{"readable job", "user-b", "", "", "open-ss-job", true},
			{"readable job study-service started itself", "user-b", "", "", "direct-open", true},
			{"readable job as its log run", "user-b", "", "ss:direct-open", "direct-open", true},
			{"own direct prediction", "user-b", "", predictionB, "", true},
			{"uploader", "user-a", "race-run", "race-execution", "race-ss-job", true},
			{"uploader, job", "user-a", "", "", "race-ss-job", true},

			{"private report", "user-b", "race-run", "race-execution", "race-ss-job", false},
			{"private run", "user-b", "race-run", "", "", false},
			{"private execution", "user-b", "", "race-execution", "", false},
			{"private job", "user-b", "", "", "race-ss-job", false},
			{"private job as its log run", "user-b", "", "ss:direct-private", "", false},
			{"unknown run", "user-b", "unknown", "", "", false},
			{"unknown execution", "user-b", "", "unknown", "", false},
			{"unknown job", "user-b", "", "", "unknown", false},
			// Logged and voted on under its execution, never as ss:<job>.
			{"log run of a job api-pacs dispatched", "user-b", "", "ss:open-ss-job", "", false},
			{"log run of a job api-pacs dispatched, with its run", "user-b", "open-run", "ss:open-ss-job", "", false},
			{"unknown log run", "user-b", "", "ss:unknown", "", false},
			{"unknown prediction", "user-b", "", "predict-unknown", "", false},
			{"another user's prediction", "user-b", "", predictionA, "", false},

			{"private job behind an unknown execution", "user-b", "", "unknown", "race-ss-job", false},
			{"private job behind a readable execution", "user-b", "open-run", "open-execution", "race-ss-job", false},
			{"private job behind a readable run", "user-b", "open-run", "", "race-ss-job", false},
			{"private job behind an own prediction", "user-b", "", predictionB, "race-ss-job", false},
			{"private job behind another log run", "user-b", "", "ss:direct-open", "race-ss-job", false},
			{"private execution behind a readable run", "user-b", "open-run", "race-execution", "", false},
			{"private run behind a readable execution", "user-b", "race-run", "open-execution", "", false},
			{"unknown job behind a readable execution", "user-b", "open-run", "open-execution", "unknown", false},
		} {
			t.Run(fmt.Sprintf("chained=%t/%s", chained, test.name), func(t *testing.T) {
				err := vote(test.user, test.run, test.execution, test.job)
				if test.accepted {
					require.NoError(t, err)
					return
				}
				require.EqualError(t, err, apiError.MissingRecord)
			})
		}
	}

	// study-service cannot say whose job it is: nothing is accepted, and the
	// answer does not tell a known job from an unknown one.
	jobs.down = true
	for _, job := range []string{"race-ss-job", "open-ss-job", "unknown"} {
		require.EqualError(t, vote("user-b", "", "", job), apiError.InferenceResultServiceUnavailable)
	}
	require.NoError(t, vote("user-b", "open-run", "open-execution", "open-ss-job"), "a stored report needs no study-service")
	require.EqualError(t, vote("user-b", "race-run", "race-execution", "race-ss-job"), apiError.MissingRecord)
}
