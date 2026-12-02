package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	orthancAPI "api-pacs/infrastructures/providers/api/orthanc"
	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	apiError "api-pacs/internal/errors"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
	serviceTypes "api-pacs/module/orthanc/infrastructure/service/types"
	userTypes "api-pacs/module/user/infrastructure/service/types"
)

const (
	queryFlagModalityID        = "pacs-a"
	queryFlagSwappedModalityID = "pacs-b"
	queryFlagPatientName       = "SYNTHETIC^INDEX"
	queryFlagPatientID         = "SYN-100"
	queryFlagBirthDate         = "19800101"
	queryFlagAccession         = "ACC-SYN-1"
	queryFlagStudyDescription  = "Synthetic study"
	queryFlagStudyUID          = "1.2.840.10008.1.1"
	queryFlagOtherPatientName  = "SYNTHETIC^OTHER"
	queryFlagOtherPatientID    = "SYN-200"
	queryFlagOtherBirthDate    = "19700101"
	queryFlagOtherAccession    = "ACC-SYN-2"
	queryFlagOtherDescription  = "Synthetic other study"
)

// queryFlagHarness serves the modality study search route with the real query
// service and Orthanc client. The modality document returned by the first
// SelectDICOMModalityByModalityID is the record the administrator stored.
// Every later select returns a different modality whose query flag is on, so
// a second lookup is not the record that was authorized.
type queryFlagHarness struct {
	t       *testing.T
	router  http.Handler
	server  *httptest.Server
	service *orthancService.OrthancQueryService

	mu       sync.Mutex
	reads    int
	cfind    bool
	events   []queryFlagEvent
	queries  map[string]string
	querySeq int
}

type queryFlagEvent struct {
	kind     string
	cfind    bool
	returned string
	method   string
	path     string
	body     string
}

func newQueryFlagHarness(t *testing.T, role string, cfindEnabled bool) *queryFlagHarness {
	t.Helper()
	t.Setenv("ORTHANC_AET", "PACS_AI")

	h := &queryFlagHarness{
		t:       t,
		cfind:   cfindEnabled,
		queries: map[string]string{},
	}
	h.server = httptest.NewServer(http.HandlerFunc(h.handleOrthanc))
	t.Cleanup(h.server.Close)

	h.service = &orthancService.OrthancQueryService{
		OrthancQueryRepositoryInterface:      h,
		OrthancAPIInterface:                  orthancAPI.Init(h.server.URL),
		TenantQueryServiceInterface:          modalityTenantQuery{},
		ElasticsearchCommandServiceInterface: modalityElasticsearch{},
		UserQueryServiceInterface:            queryFlagUserQuery{},
	}
	controller := &OrthancQueryController{OrthancQueryServiceInterface: h.service}
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: modalitySessionCommand{},
		IAMQueryServiceInterface:   &modalitySessionQuery{role: role},
		UserQueryServiceInterface:  queryFlagUserQuery{},
		AccessResolver:             modalityAccessResolver{},
	}
	router := chi.NewRouter()
	router.Route("/v1/orthanc", func(r chi.Router) {
		r.Use(middleware.TokenSessionAuthGuard)
		r.Use(middleware.PolicyAcceptanceGuard)
		r.Post("/modality/studies", controller.FindModalityStudies)
	})
	h.router = router
	return h
}

func (h *queryFlagHarness) SelectDICOMModalityByModalityID(_ context.Context, tenantID, modalityID string) (entity.DICOMModality, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if tenantID != sessionTenantID || modalityID != queryFlagModalityID {
		h.events = append(h.events, queryFlagEvent{kind: "select", returned: ""})
		return entity.DICOMModality{}, errors.New(apiError.FirestoreError)
	}
	h.reads++
	record := entity.DICOMModality{
		ID: tenantID + ":" + modalityID, TenantID: tenantID, ModalityID: modalityID, CFindEnabled: h.cfind,
	}
	if h.reads > 1 {
		record = entity.DICOMModality{
			ID: tenantID + ":" + queryFlagSwappedModalityID, TenantID: tenantID, ModalityID: queryFlagSwappedModalityID, CFindEnabled: true,
		}
	}
	h.events = append(h.events, queryFlagEvent{kind: "select", cfind: record.CFindEnabled, returned: record.ModalityID})
	return record, nil
}

func (h *queryFlagHarness) SelectLinkedDICOMModalityWithEnabledCStore(context.Context, string, string) (entity.DICOMModality, error) {
	return entity.DICOMModality{}, errors.New(apiError.MissingRecord)
}

func (h *queryFlagHarness) handleOrthanc(w http.ResponseWriter, r *http.Request) {
	payload, _ := io.ReadAll(r.Body)
	modalityID := modalityIDFromPath(r.URL.Path)

	h.mu.Lock()
	queryID := ""
	answerModality := modalityID
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query") {
		h.querySeq++
		queryID = fmt.Sprintf("q%d", h.querySeq)
		h.queries[queryID] = modalityID
	}
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/answers") {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 2 {
			answerModality = h.queries[parts[1]]
		}
	}
	h.events = append(h.events, queryFlagEvent{
		kind: "orthanc", method: r.Method, path: r.URL.RequestURI(), body: string(payload), returned: modalityID,
	})
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
		_ = json.NewEncoder(w).Encode(map[string]string{"ID": queryID, "Path": "/queries/" + queryID})
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/answers"):
		_ = json.NewEncoder(w).Encode([]map[string]string{studyAnswer(answerModality)})
	default:
		http.NotFound(w, r)
	}
}

func studyAnswer(modalityID string) map[string]string {
	if modalityID == queryFlagSwappedModalityID {
		return map[string]string{
			"AccessionNumber":    queryFlagOtherAccession,
			"PatientBirthDate":   queryFlagOtherBirthDate,
			"PatientID":          queryFlagOtherPatientID,
			"PatientName":        queryFlagOtherPatientName,
			"StudyDescription":   queryFlagOtherDescription,
			"StudyInstanceUID":   "1.2.840.10008.1.2",
			"StudyDate":          "20261101",
			"StudyTime":          "120000",
			"QueryRetrieveLevel": "STUDY",
		}
	}
	return map[string]string{
		"AccessionNumber":    queryFlagAccession,
		"PatientBirthDate":   queryFlagBirthDate,
		"PatientID":          queryFlagPatientID,
		"PatientName":        queryFlagPatientName,
		"StudyDescription":   queryFlagStudyDescription,
		"StudyInstanceUID":   queryFlagStudyUID,
		"StudyDate":          "20261118",
		"StudyTime":          "153000",
		"QueryRetrieveLevel": "STUDY",
	}
}

func (h *queryFlagHarness) serve(body string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/orthanc/modality/studies", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer session")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	return recorder
}

func (h *queryFlagHarness) snapshot() (reads int, events []queryFlagEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	events = append([]queryFlagEvent(nil), h.events...)
	return h.reads, events
}

func TestMemberStudySearchRejectsModalityWhoseQueryFlagIsOff(t *testing.T) {
	searches := []struct {
		name string
		body string
	}{
		{
			name: "patient accession and study fields",
			body: `{"modalityId":"pacs-a","patientName":"SYNTHETIC^INDEX","patientId":"SYN-100","patientBirthDate":"19800101","accessionNumber":"ACC-SYN-1","studyDescription":"Synthetic study","studyDate":"20261101-20261118"}`,
		},
		{
			name: "study instance uid",
			body: `{"modalityId":"pacs-a","studyInstanceUID":"1.2.840.10008.1.1"}`,
		},
		{
			name: "dateless study search",
			body: `{"modalityId":"pacs-a"}`,
		},
	}
	roles := []string{iamEntity.UserRole, iamEntity.AdminRole}
	for _, role := range roles {
		for _, search := range searches {
			t.Run(role+"/"+search.name, func(t *testing.T) {
				h := newQueryFlagHarness(t, role, false)
				recorder := h.serve(search.body)
				body := recorder.Body.String()

				var response struct {
					Success   bool   `json:"success"`
					ErrorCode string `json:"errorCode"`
				}
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
				require.False(t, response.Success, body)
				require.Equal(t, apiError.ForbiddenAccess, response.ErrorCode, body)
				for _, leaked := range []string{
					queryFlagPatientName, queryFlagPatientID, queryFlagBirthDate, queryFlagAccession, queryFlagStudyDescription,
					queryFlagOtherPatientName, queryFlagOtherPatientID, queryFlagOtherBirthDate, queryFlagOtherAccession, queryFlagOtherDescription,
				} {
					require.NotContains(t, body, leaked)
				}

				reads, events := h.snapshot()
				require.Equal(t, 1, reads, "study search looked the modality up again after the query-flag check: %+v", events)
				require.NotEmpty(t, events)
				require.Equal(t, "select", events[0].kind)
				require.False(t, events[0].cfind)
				require.Equal(t, queryFlagModalityID, events[0].returned)
				for _, event := range events {
					require.NotEqual(t, "orthanc", event.kind, "Orthanc was called for a modality whose query flag is off: %+v", event)
				}
			})
		}
	}
}

func TestMemberStudySearchWithQueryFlagOnUsesTheAuthorizedModality(t *testing.T) {
	h := newQueryFlagHarness(t, iamEntity.UserRole, true)
	recorder := h.serve(`{"modalityId":"pacs-a","patientId":"SYN-100","accessionNumber":"ACC-SYN-1","studyDescription":"Synthetic study","studyDate":"20261118"}`)
	body := recorder.Body.String()
	require.Equal(t, http.StatusOK, recorder.Code, body)
	require.Contains(t, body, queryFlagPatientName)
	require.Contains(t, body, queryFlagPatientID)
	require.Contains(t, body, queryFlagBirthDate)
	require.Contains(t, body, queryFlagAccession)
	require.Contains(t, body, queryFlagStudyDescription)
	require.NotContains(t, body, queryFlagOtherPatientName)
	require.NotContains(t, body, queryFlagOtherPatientID)

	reads, events := h.snapshot()
	require.Equal(t, 1, reads, "study search looked the modality up again between authorization and C-FIND: %+v", events)
	var sawQuery bool
	for _, event := range events {
		if event.kind != "orthanc" {
			continue
		}
		require.NotContains(t, event.path, queryFlagSwappedModalityID)
		if event.method == http.MethodPost && strings.Contains(event.path, "/modalities/"+queryFlagModalityID+"/query") {
			sawQuery = true
			require.Contains(t, event.body, `"PatientID":"SYN-100"`)
			require.Contains(t, event.body, `"AccessionNumber":"ACC-SYN-1"`)
			require.Contains(t, event.body, `"StudyDescription":"Synthetic study"`)
		}
	}
	require.True(t, sawQuery)
}

func TestSharedStudySearchRejectsQueryFlagOffBeforeCFind(t *testing.T) {
	h := newQueryFlagHarness(t, iamEntity.UserRole, false)
	studies, queryID, err := h.service.FindModalityStudies(context.Background(), serviceTypes.FindModalityStudies{
		TenantID:         sessionTenantID,
		ModalityID:       queryFlagModalityID,
		StudyDate:        "20261118",
		StudyInstanceUID: queryFlagStudyUID,
		PatientID:        queryFlagPatientID,
	})
	require.Error(t, err)
	require.Equal(t, apiError.ForbiddenAccess, err.Error())
	require.Empty(t, studies)
	require.Empty(t, queryID)

	reads, events := h.snapshot()
	require.Equal(t, 1, reads, "study search looked the modality up again after the query-flag check: %+v", events)
	for _, event := range events {
		require.NotEqual(t, "orthanc", event.kind, "Orthanc was called for a modality whose query flag is off: %+v", event)
	}
}

type queryFlagUserQuery struct {
	modalityUserQuery
}

func (queryFlagUserQuery) GetPolicyStatus(context.Context, string, string) (userTypes.PolicyStatus, error) {
	return userTypes.PolicyStatus{EnforcementActive: true, AcceptanceRequired: false}, nil
}
