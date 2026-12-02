package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/orthanc"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	apiError "api-pacs/internal/errors"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamRepository "api-pacs/module/iam/infrastructure/repository"
	iamRepositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
	iamService "api-pacs/module/iam/infrastructure/service"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/infrastructure/service"
	serviceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

const (
	retrieveModalityID = "report-dest"
	retrieveOtherID    = "other-pacs"
	retrieveStudyUID   = "1.2.840.10008.9.9.9.1"
	retrieveSeriesUID  = "1.2.840.10008.9.9.9.1.1"
	retrieveLocalAET   = "PACS_AI"
)

// recordedStudies is orthanc_tenant_studies for one test: InsertTenantStudy
// appends a row and does not invent one.
type recordedStudies struct {
	mu   sync.Mutex
	rows []recordedStudy
}

type recordedStudy struct {
	tenantID string
	studyUID string
}

func (store *recordedStudies) InsertTenantStudy(_ context.Context, tenantID, studyInstanceUID string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.rows = append(store.rows, recordedStudy{tenantID: tenantID, studyUID: studyInstanceUID})
	return nil
}

func (store *recordedStudies) SelectTenantStudies(context.Context, string, []string) ([]string, error) {
	return nil, nil
}

func (store *recordedStudies) snapshot() []recordedStudy {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]recordedStudy, len(store.rows))
	copy(out, store.rows)
	return out
}

type retrieveCall struct {
	method string
	path   string
	body   []byte
}

// retrieveArchive is the Orthanc HTTP API RetrieveModalityStudyBySeries talks
// to: series C-FIND (POST /modalities/{id}/query, GET /queries/{id}/answers),
// local inventory (POST /tools/find), and C-MOVE (POST /modalities/{id}/move).
// A background retrieve also reads GET /jobs before it sends the move.
type retrieveArchive struct {
	mu       sync.Mutex
	calls    []retrieveCall
	studyUID string
	series   string
}

func (archive *retrieveArchive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusInternalServerError)
		return
	}
	archive.mu.Lock()
	archive.calls = append(archive.calls, retrieveCall{method: r.Method, path: r.URL.RequestURI(), body: body})
	archive.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
		_ = json.NewEncoder(w).Encode(orthancAPITypes.QueryModalityResponse{ID: "q-retrieve", Path: "/queries/q-retrieve"})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/queries/") && strings.Contains(r.URL.Path, "/answers"):
		_ = json.NewEncoder(w).Encode([]orthancAPITypes.QueryModalitySeriesAnswersResponse{{
			StudyInstanceUID:               archive.studyUID,
			SeriesInstanceUID:              archive.series,
			SeriesNumber:                   "1",
			NumberOfSeriesRelatedInstances: "1",
		}})
	case r.Method == http.MethodPost && r.URL.Path == "/tools/find":
		_ = json.NewEncoder(w).Encode([]struct{}{})
	case r.Method == http.MethodGet && r.URL.Path == "/jobs":
		_ = json.NewEncoder(w).Encode([]orthancAPITypes.GetJobResponse{})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/move"):
		_ = json.NewEncoder(w).Encode(orthancAPITypes.QueryModalityResponse{ID: "job-retrieve", Path: "/jobs/job-retrieve"})
	default:
		http.Error(w, "unexpected orthanc request", http.StatusNotFound)
	}
}

func (archive *retrieveArchive) snapshot() []retrieveCall {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	out := make([]retrieveCall, len(archive.calls))
	copy(out, archive.calls)
	return out
}

type retrieveAudit struct {
	storeBackAudit
}

func (retrieveAudit) CreateRetrieveStudyLog(context.Context, elasticsearchTypes.CreateRetrieveStudyLog) (*index.Response, error) {
	return nil, nil
}

type retrieveHarness struct {
	handler  http.Handler
	archive  *retrieveArchive
	studies  *recordedStudies
	command  *service.OrthancCommandService
	modality string
}

func newRetrieveHarness(t *testing.T, modalities *storeBackModalities) *retrieveHarness {
	t.Helper()
	if modalities == nil {
		modalities = &storeBackModalities{}
	}
	archive := &retrieveArchive{studyUID: retrieveStudyUID, series: retrieveSeriesUID}
	server := httptest.NewServer(archive)
	t.Cleanup(server.Close)
	t.Setenv("ORTHANC_AET", retrieveLocalAET)

	redis := newMemoryRedis()
	commandRepository := &iamRepository.IAMCommandRepository{RedisDBHandlerInterface: redis}
	require.NoError(t, commandRepository.SetTokenSession(iamRepositoryTypes.SetTokenSession{
		SessionID: storeBackSessionToken, TenantID: storeBackTenantID, UserID: storeBackUserID,
		Role: iamEntity.UserRole, ExpireTimeInSeconds: iamEntity.ExpireTimeInSeconds,
	}))
	queryService := &iamService.IAMQueryService{
		IAMQueryRepositoryInterface: &iamRepository.IAMQueryRepository{RedisDBHandlerInterface: redis},
	}

	studies := &recordedStudies{}
	command := &service.OrthancCommandService{
		OrthancCommandRepositoryInterface:     modalities,
		OrthancTenantStudyRepositoryInterface: studies,
		OrthancAPIInterface:                   orthanc.Init(server.URL),
		TenantQueryServiceInterface:           storeBackTenants{},
		ElasticsearchCommandServiceInterface:  retrieveAudit{},
		UserQueryServiceInterface:             storeBackUsers{},
	}
	controller := &OrthancCommandController{OrthancCommandServiceInterface: command}
	middleware := iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &iamService.IAMCommandService{IAMCommandRepositoryInterface: commandRepository},
		IAMQueryServiceInterface:   queryService,
		UserQueryServiceInterface:  storeBackUsers{},
	}
	router := chi.NewRouter()
	router.Route("/v1/orthanc", func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(middleware.TokenSessionAuthGuard)
			r.Use(middleware.PolicyAcceptanceGuard)
			r.Post("/modality/retrieve", controller.RetrieveModalityStudy)
		})
	})
	return &retrieveHarness{
		handler: router, archive: archive, studies: studies, command: command, modality: retrieveModalityID,
	}
}

func postRetrieve(t *testing.T, handler http.Handler, modalityID, studyUID string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(map[string]string{
		"modalityId":       modalityID,
		"studyInstanceUID": studyUID,
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/v1/orthanc/modality/retrieve", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+storeBackSessionToken)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func formatRetrieveCalls(calls []retrieveCall) string {
	parts := make([]string, 0, len(calls))
	for _, call := range calls {
		parts = append(parts, fmt.Sprintf("%s %s %s", call.method, call.path, call.body))
	}
	return strings.Join(parts, "\n")
}

func requireRetrieveRefused(t *testing.T, recorder *httptest.ResponseRecorder, harness *retrieveHarness) {
	t.Helper()
	calls := harness.archive.snapshot()
	if len(calls) > 0 || len(harness.studies.snapshot()) > 0 {
		t.Fatalf("retrieve touched Orthanc or wrote an ownership row before refusing:\n%s\nrows=%+v\nresponse %d %s",
			formatRetrieveCalls(calls), harness.studies.snapshot(), recorder.Code, recorder.Body.String())
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403, body %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		ErrorCode string `json:"errorCode"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	require.Equal(t, apiError.ForbiddenAccess, payload.ErrorCode)
}

func moveDisabledThenEnabled() []modalityReply {
	return []modalityReply{
		{record: entity.DICOMModality{TenantID: storeBackTenantID, ModalityID: retrieveModalityID, CMoveEnabled: false}},
		{record: entity.DICOMModality{TenantID: storeBackTenantID, ModalityID: retrieveModalityID, CMoveEnabled: true}},
	}
}

func TestMemberRetrieveRefusesMoveDisabledModalityBeforeOrthanc(t *testing.T) {
	catalog := &storeBackModalities{}
	catalog.script(storeBackTenantID, retrieveModalityID, moveDisabledThenEnabled()...)
	harness := newRetrieveHarness(t, catalog)
	response := postRetrieve(t, harness.handler, retrieveModalityID, retrieveStudyUID)
	requireRetrieveRefused(t, response, harness)
}

func TestIngestionRetrieveRefusesMoveDisabledModalityBeforeOrthanc(t *testing.T) {
	catalog := &storeBackModalities{}
	catalog.script(storeBackTenantID, retrieveModalityID, moveDisabledThenEnabled()...)
	harness := newRetrieveHarness(t, catalog)
	_, err := harness.command.RetrieveModalityStudyBySeries(context.Background(), serviceTypes.RetrieveModalityStudyBySeries{
		TenantID:         storeBackTenantID,
		ModalityID:       retrieveModalityID,
		StudyInstanceUID: retrieveStudyUID,
	})
	calls := harness.archive.snapshot()
	if len(calls) > 0 || len(harness.studies.snapshot()) > 0 {
		t.Fatalf("ingestion retrieve touched Orthanc or wrote an ownership row before refusing:\n%s\nrows=%+v\nerr=%v",
			formatRetrieveCalls(calls), harness.studies.snapshot(), err)
	}
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

func TestRetrieveMovesOnlyTheAuthorizedModality(t *testing.T) {
	catalog := &storeBackModalities{}
	catalog.script(storeBackTenantID, retrieveModalityID,
		modalityReply{record: entity.DICOMModality{TenantID: storeBackTenantID, ModalityID: retrieveModalityID, CMoveEnabled: true}},
		modalityReply{record: entity.DICOMModality{TenantID: storeBackTenantID, ModalityID: retrieveOtherID, CMoveEnabled: true}},
	)
	harness := newRetrieveHarness(t, catalog)
	response := postRetrieve(t, harness.handler, retrieveModalityID, retrieveStudyUID)
	if response.Code != http.StatusOK {
		t.Fatalf("status %d, want the authorized modality moved, body %s", response.Code, response.Body.String())
	}

	calls := harness.archive.snapshot()
	var moved bool
	for _, call := range calls {
		if strings.Contains(call.path, "/"+retrieveOtherID+"/") || strings.HasSuffix(call.path, "/"+retrieveOtherID) {
			t.Fatalf("Orthanc was called for %s, not the authorized modality:\n%s", retrieveOtherID, formatRetrieveCalls(calls))
		}
		if call.method == http.MethodPost && call.path == "/modalities/"+retrieveModalityID+"/move" {
			moved = true
			var body map[string]interface{}
			require.NoError(t, json.Unmarshal(call.body, &body))
			resources, _ := body["Resources"].([]interface{})
			if len(resources) == 0 {
				t.Fatalf("C-MOVE body has no resources: %s", call.body)
			}
			resource, _ := resources[0].(map[string]interface{})
			if resource["StudyInstanceUID"] != retrieveStudyUID {
				t.Fatalf("C-MOVE study %v, want %s", resource["StudyInstanceUID"], retrieveStudyUID)
			}
		}
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/move") && call.path != "/modalities/"+retrieveModalityID+"/move" {
			t.Fatalf("C-MOVE targeted %s", call.path)
		}
		if call.method == http.MethodPost && strings.HasSuffix(call.path, "/query") && call.path != "/modalities/"+retrieveModalityID+"/query" {
			t.Fatalf("C-FIND targeted %s", call.path)
		}
	}
	if !moved {
		t.Fatalf("no C-MOVE to %s\n%s", retrieveModalityID, formatRetrieveCalls(calls))
	}
	rows := harness.studies.snapshot()
	require.Equal(t, []recordedStudy{{tenantID: storeBackTenantID, studyUID: retrieveStudyUID}}, rows)
}
