package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/infrastructure/service"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	responseTypes "api-pacs/module/inference/interfaces/http"
)

const siteRetiredModels = "CardioSyntax=DeepCORO-SYNTAX,DeepCoro_CLIP_generic=DeepCORO-JEPA"

type listedModelsService struct {
	application.InferenceQueryServiceInterface
	fakeSleepingLister
}

func (fake listedModelsService) GetInferenceAvailableModels(ctx context.Context, tenantID string) ([]serviceTypes.GetInferenceAvailableModelResult, error) {
	return fake.fakeSleepingLister.GetInferenceAvailableModels(ctx, tenantID)
}

func listModels(t *testing.T, query string) []responseTypes.GetInferenceAvailableModelResponse {
	t.Helper()
	controller := &InferenceQueryController{InferenceQueryServiceInterface: listedModelsService{fakeSleepingLister: fakeSleepingLister{
		running:  []serviceTypes.GetInferenceAvailableModelResult{{ContainerID: "c1", ModelName: "DeepCoro_CLIP_generic"}, {ContainerID: "c2", ModelName: "DeepCORO-JEPA"}},
		sleeping: []serviceTypes.GetInferenceAvailableModelResult{{ContainerID: "c3", ModelName: "CardioSyntax"}, {ContainerID: "c4", ModelName: "DeepCoro_CLIP_ProcedureViewClassifier"}},
	}}}
	request := httptest.NewRequest(http.MethodGet, "/inference/model/proxy/available"+query, nil)
	ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, "t1")
	recorder := httptest.NewRecorder()
	controller.GetInferenceAvailableModels(recorder, request.WithContext(accessctx.WithAccess(ctx, accessEntity.ForRole(iamEntity.AdminRole, nil))))
	require.Equal(t, http.StatusOK, recorder.Code)
	var body struct {
		Data []responseTypes.GetInferenceAvailableModelResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	return body.Data
}

func modelNames(models []responseTypes.GetInferenceAvailableModelResponse) []string {
	names := []string{}
	for _, model := range models {
		names = append(names, model.ModelName)
	}
	return names
}

func TestRetiredModelsAreNotOffered(t *testing.T) {
	all := []string{"DeepCoro_CLIP_generic", "DeepCORO-JEPA", "CardioSyntax", "DeepCoro_CLIP_ProcedureViewClassifier"}
	t.Setenv("RETIRED_MODELS", "")
	require.Equal(t, all, modelNames(listModels(t, "?includeSleeping=true&includeRetired=true")))
	for _, model := range listModels(t, "?includeSleeping=true&includeRetired=true") {
		require.False(t, model.Retired)
	}

	t.Setenv("RETIRED_MODELS", siteRetiredModels)
	require.Equal(t, []string{"DeepCORO-JEPA"}, modelNames(listModels(t, "")))
	require.Equal(t, []string{"DeepCORO-JEPA", "DeepCoro_CLIP_ProcedureViewClassifier"}, modelNames(listModels(t, "?includeSleeping=true")))
	marked := listModels(t, "?includeSleeping=true&includeRetired=true")
	require.Equal(t, all, modelNames(marked))
	require.True(t, marked[0].Retired && marked[2].Retired)
	require.Equal(t, []string{"DeepCORO-JEPA", "", "DeepCORO-SYNTAX", ""}, []string{marked[0].ReplacedBy, marked[1].ReplacedBy, marked[2].ReplacedBy, marked[3].ReplacedBy})
}

func TestARetiredModelIsRefusedInFrenchAndEnglish(t *testing.T) {
	t.Setenv("RETIRED_MODELS", siteRetiredModels)
	refusal := error(service.RetiredModel("CardioSyntax"))
	message := "Ce modèle a été retiré. Utilisez DeepCORO-SYNTAX. / This model has been retired. Use DeepCORO-SYNTAX."

	recorder := httptest.NewRecorder()
	(&InferenceCommandController{ModelWake: &fakeWaker{err: refusal}, SleepingModels: sleepingMedGemma()}).
		WakeInferenceModel(recorder, wakeRequest(t, "mg", accessEntity.ForRole(iamEntity.AdminRole, nil)))
	body := decodeWake(t, recorder)
	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Equal(t, apiError.ModelRetired, body["errorCode"])
	require.Equal(t, message, body["message"])

	recorder = httptest.NewRecorder()
	(&InferenceCommandController{InferenceCommandServiceInterface: &viewerRunCommandService{err: refusal}}).
		RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run", "", map[string]string{"studyInstanceUID": "1.2.3", "modelId": "m"}))
	body = decodeWake(t, recorder)
	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Equal(t, apiError.ModelRetired, body["errorCode"])
	require.Equal(t, message, body["message"])

	code, bulkMessage, _ := bulkReprocessErrorPresentation(fmt.Errorf("create run: %w", refusal))
	require.Equal(t, apiError.ModelRetired, code)
	require.Equal(t, message, bulkMessage)
}
