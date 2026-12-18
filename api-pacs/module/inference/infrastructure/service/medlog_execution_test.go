package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// executionRecorder records MedLog writes, in order with the model calls
// appended to the same journal.
type executionRecorder struct {
	journal  *[]string
	starts   []medlog.Source
	parents  []string
	prefixes []string
	finishes []medlog.Source
	ssJobs   []string
	ssRun    string
	ssStart  string
	drafts   []medlog.FeedbackDraft
}

func (r *executionRecorder) StartExecution(_ context.Context, _ string, prefix, parent string, source medlog.Source, _ time.Time) (medlog.Execution, error) {
	*r.journal = append(*r.journal, "start")
	r.starts, r.parents, r.prefixes = append(r.starts, source), append(r.parents, parent), append(r.prefixes, prefix)
	return medlog.Execution{TenantID: "tenant-a", RunID: prefix + "run-1", StartEventID: "start-1"}, nil
}

func (r *executionRecorder) FinishExecution(_ context.Context, execution medlog.Execution, source medlog.Source, _ time.Time) error {
	*r.journal = append(*r.journal, "finish:"+source.Status)
	r.finishes = append(r.finishes, source)
	return nil
}

func (r *executionRecorder) StudyServiceRun(_ context.Context, _ string, job string) (string, string, error) {
	r.ssJobs = append(r.ssJobs, job)
	return r.ssRun, r.ssStart, nil
}

func (r *executionRecorder) RecordFeedback(_ context.Context, _ string, draft medlog.FeedbackDraft) (bool, error) {
	r.drafts = append(r.drafts, draft)
	return true, nil
}

// journalPredictor is a model manager that appends its calls to the journal.
type journalPredictor struct {
	journal *[]string
	err     error
}

func (p *journalPredictor) Predict(context.Context, string, dockerInferenceTypes.PredictRequest) (dockerInferenceTypes.PredictResponse, error) {
	*p.journal = append(*p.journal, "model")
	if p.err != nil {
		return dockerInferenceTypes.PredictResponse{}, p.err
	}
	return dockerInferenceTypes.PredictResponse{Success: true}, nil
}

func TestDirectPredictionLogsStartBeforeTheModelAndReturnsTheRun(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		journal []string
	}{
		{name: "completed", journal: []string{"start", "model", "finish:completed"}},
		{name: "failed", err: errors.New(apiError.DockerInferenceError), journal: []string{"start", "model", "finish:failed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var journal []string
			recorder := &executionRecorder{journal: &journal}
			userID := "user-a"
			service := &InferenceCommandService{
				InferenceQuotaManagerInterface: &recordingInferenceQuotaManager{},
				ModelManager:                   &journalPredictor{journal: &journal, err: test.err},
				MedLog:                         recorder,
			}

			result, err := service.runDirectPrediction(context.Background(), "tenant-a", strings.Repeat("a", 64), "echo-model",
				&userID, serviceTypes.PredictInferenceModel{StudyInstanceUID: "1.2.3", SeriesInstanceUIDs: []string{"1.2.3.4"}},
				dockerInferenceTypes.PredictRequest{})

			require.Equal(t, test.journal, journal)
			require.Equal(t, []string{medlog.RunPrefixDirectPredict}, recorder.prefixes)
			require.Equal(t, medlog.SourceDirectPredict, recorder.starts[0].Source)
			require.Empty(t, recorder.starts[0].Status)
			require.Equal(t, "user-a", recorder.starts[0].UserID)
			if test.err != nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "predict-run-1", result.MedLogRunID)
		})
	}
}

func TestDirectPredictionRejectedByTheQuotaIsNotLogged(t *testing.T) {
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	userID := "user-a"
	service := &InferenceCommandService{
		InferenceQuotaManagerInterface: &recordingInferenceQuotaManager{reserveErr: &apiError.InferenceQuotaLimitError{
			ErrorCode: apiError.InferenceConcurrencyExceeded,
		}},
		ModelManager: &journalPredictor{journal: &journal},
		MedLog:       recorder,
	}

	_, err := service.runDirectPrediction(context.Background(), "tenant-a", strings.Repeat("a", 64), "echo-model",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})

	require.EqualError(t, err, apiError.InferenceConcurrencyExceeded)
	require.Empty(t, journal, "no start, no model call, no output")
	require.Empty(t, recorder.starts)
	require.Empty(t, recorder.finishes)
}

func gatewayService(journal *[]string, recorder *executionRecorder) *InferenceCommandService {
	containerID := strings.Repeat("b", 64)
	return &InferenceCommandService{
		DockerSDKInterface: &managedGatewayDockerSDK{info: dockerTypes.GetContainerInfoResult{ID: containerID, Name: "/echo-prime"}},
		InferenceQueryRepositoryInterface: &managedGatewayRepository{model: entity.InferenceModel{
			TenantID: "tenant-a", ContainerID: containerID,
		}},
		ModelManager: &journalPredictor{journal: journal},
		MedLog:       recorder,
	}
}

func TestGatewayCallIsLoggedAsAChildOfTheStudyServiceRun(t *testing.T) {
	var journal []string
	recorder := &executionRecorder{journal: &journal, ssRun: "ss:job-7", ssStart: "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"}
	service := gatewayService(&journal, recorder)
	ctx := entity.WithStudyServiceJob(context.Background(), "job-7")

	result, err := service.PredictPreparedInferenceModel(ctx, "tenant-a", "echo-prime", dockerInferenceTypes.PredictRequest{})

	require.NoError(t, err)
	require.Equal(t, []string{"start", "model", "finish:completed"}, journal)
	require.Equal(t, []string{"job-7"}, recorder.ssJobs)
	require.Equal(t, []string{medlog.RunPrefixGateway}, recorder.prefixes)
	require.Equal(t, []string{recorder.ssStart}, recorder.parents)
	start := recorder.starts[0]
	require.Equal(t, medlog.SourceInferenceGateway, start.Source)
	require.Equal(t, medlog.OriginGatewayCall, start.RunOrigin)
	require.Equal(t, "job-7", start.StudyServiceJobID)
	require.Equal(t, "echo-prime", start.ModelName)
	require.Equal(t, "ss:job-7", start.Local["x-parent_run"])
	require.Equal(t, "gw-run-1", result.MedLogRunID)
	require.Equal(t, medlog.OriginGatewayCall, medlog.TriggerCode("", start.RunOrigin, start.Source))
}

func TestGatewayCallWithoutAJobOrBeforeTheJobIsLoggedHasNoParent(t *testing.T) {
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	service := gatewayService(&journal, recorder)

	_, err := service.PredictPreparedInferenceModel(context.Background(), "tenant-a", "echo-prime", dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Empty(t, recorder.ssJobs)
	require.Equal(t, []string{""}, recorder.parents)
	require.Equal(t, medlog.ActivationProvenanceUnknown, recorder.starts[0].Local[medlog.LocalActivationProvenance])
	require.NotContains(t, recorder.starts[0].Local, medlog.LocalActivationID)

	// The job is named but study-service has not shipped its start yet.
	journal = nil
	_, err = service.PredictPreparedInferenceModel(entity.WithStudyServiceJob(context.Background(), "job-8"), "tenant-a", "echo-prime", dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "", recorder.parents[1])
	require.Equal(t, "ss:job-8", recorder.starts[1].Local["x-parent_run"])
	require.Equal(t, medlog.ActivationProvenanceUnknown, recorder.starts[1].Local[medlog.LocalActivationProvenance])
}

func TestGatewayCallRejectedForAnInactiveDeploymentIsLoggedAsFailed(t *testing.T) {
	container := strings.Repeat("a", 64)
	model := entity.InferenceModel{ID: "registration", TenantID: "tenant-a", Name: "Dummy", ContainerID: container,
		Deployment: &entity.InferenceModelDeployment{ContainerID: container, ModelName: "Dummy", ModelVersion: "9.0.0", LocalImageID: "sha256:image-a", CatalogVersionID: "catalog-a", ImageDigest: "sha256:digest-a"}}
	repo := &activeRegistryRepository{models: []entity.InferenceModel{model}}
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	svc := &InferenceCommandService{
		InferenceQueryRepositoryInterface: repo,
		DockerSDKInterface:                &managedGatewayDockerSDK{info: dockerTypes.GetContainerInfoResult{ID: container, ImageID: "sha256:image-a", Name: "/dummy"}},
		ModelManager:                      &journalPredictor{journal: &journal},
		MedLog:                            recorder,
	}
	ctx := context.Background()
	registry, err := svc.ActiveDeployments(ctx)
	require.NoError(t, err)
	expected := registry.Models[0]
	updated := *model.Deployment
	updated.ModelVersion, updated.CatalogVersionID = "9.1.0", "catalog-b"
	repo.models[0].Deployment = &updated

	_, err = svc.PredictPreparedInferenceModel(entity.WithExpectedDeployment(ctx, expected), "tenant-a", "dummy", dockerInferenceTypes.PredictRequest{})

	require.EqualError(t, err, apiError.InferenceUpgradeConflict)
	require.Equal(t, []string{"start", "finish:failed"}, journal, "logged as failed, model never called")
	require.Equal(t, "Dummy", recorder.starts[0].ModelName)
	require.Equal(t, "9.0.0", recorder.starts[0].ModelVersion)
	require.Equal(t, "inference-upgrade-conflict", recorder.finishes[0].Local["x-error_code"])
}

func TestModelVoteIsSetWhenItsRecordIsNewAndCarriesTheStudyServiceJob(t *testing.T) {
	store := newFeedbackStore()
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	service, _ := feedbackStoreServices(store)
	service.MedLog = recorder
	// Another vote of the user on this report, for another registration.
	store.feedbacks["other"] = entity.ModelFeedback{ID: "other", TenantID: "tenant-a", UserID: "user-a",
		InferenceModelID: "registration-old", ModelID: "echo-1.0.0"}

	vote := serviceTypes.UpdateModelFeedback{TenantID: "tenant-a", UserID: "user-a", InferenceModelID: "registration-new",
		ModelID: "echo-1.0.0", FeedbackType: entity.ApproveFeedbackType, StudyServiceJobID: "job-9"}
	require.NoError(t, service.UpdateModelFeedback(context.Background(), vote))
	require.Len(t, recorder.drafts, 1)
	require.Equal(t, "set", recorder.drafts[0].Action, "a new vote record is set even when another vote exists")
	require.Equal(t, "job-9", recorder.drafts[0].StudyServiceJobID)

	var created string
	for id, feedback := range store.feedbacks {
		if feedback.InferenceModelID == "registration-new" {
			created = id
		}
	}
	vote.ID = &created
	vote.FeedbackType = entity.RejectFeedbackType
	require.NoError(t, service.UpdateModelFeedback(context.Background(), vote))
	require.Equal(t, "changed", recorder.drafts[1].Action)

	require.NoError(t, service.RemoveModelFeedback(context.Background(), serviceTypes.RemoveModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "echo-1.0.0",
	}))
	require.Equal(t, "withdrawn", recorder.drafts[2].Action)
}
