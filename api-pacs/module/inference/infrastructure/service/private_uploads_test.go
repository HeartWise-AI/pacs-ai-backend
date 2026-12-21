package service

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type visibilityCheckOn struct{}

func (visibilityCheckOn) ResultsVisible(context.Context, string, string) (bool, error) {
	return true, nil
}

// Every list and export asks the repository to leave out other users' private
// uploads, unless the user holds uploads.view_all.
func TestListsAndExportsLeaveOutPrivateUploads(t *testing.T) {
	signedIn := func(role string) context.Context {
		ctx := context.WithValue(context.Background(), iamTypes.UserIDCtx, "user-1")
		return accessctx.WithAccess(ctx, accessEntity.ForRole(role, nil))
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want *repositoryTypes.ResultsViewer
	}{
		{"user", signedIn("USER"), &repositoryTypes.ResultsViewer{UserID: "user-1"}},
		{"administrator", signedIn("ADMIN"), nil},
		{"nobody signed in", context.Background(), &repositoryTypes.ResultsViewer{}},
	} {
		exams := &predictionsRepositoryFake{}
		predictions := &InferencePredictionsService{Now: pinnedNow, Repository: exams, ResultVisibility: visibilityCheckOn{},
			ExportPseudonymKey: make([]byte, minimumExportPseudonymKeyLength)}
		request := basePredictionsRequest(serviceTypes.PredictionsViewAutomatic, "USER")
		start := func(bool) io.Writer { return io.Discard }
		_, err := predictions.ListPredictions(tc.ctx, request)
		require.NoError(t, err)
		_, err = predictions.ExportPredictions(tc.ctx, request, start)
		require.NoError(t, err)
		_, _ = predictions.ExportPredictionsJSONL(tc.ctx, request, serviceTypes.PredictionsJSONLOptions{}, start) // stops at the missing export log
		cohorts := &ResearchCohortService{Predictions: predictions}
		_, _, err = cohorts.resolveCohortStudies(tc.ctx, serviceTypes.ResearchCohortActor{TenantID: "tenant-a", UserID: "user-1", Role: "ADMIN"},
			repositoryTypes.ResearchCohortRow{Kind: repositoryTypes.ResearchCohortKindStudies, StudiesJSON: []byte(`["1.2"]`)})
		require.NoError(t, err)
		require.Len(t, exams.examQueries, 4)
		for index, query := range exams.examQueries {
			require.Equal(t, tc.want, query.PrivateFrom, "%s, query %d", tc.name, index)
		}

		statuses := &worklistStatusQueryRepository{}
		_, _ = (&InferenceQueryService{InferenceQueryRepositoryInterface: statuses, ResultVisibility: visibilityCheckOn{}}).
			GetWorklistStudyStatuses(tc.ctx, serviceTypes.GetWorklistStudyStatuses{TenantID: "tenant-a"})
		require.Equal(t, tc.want, statuses.input.PrivateFrom, tc.name)
	}
}
