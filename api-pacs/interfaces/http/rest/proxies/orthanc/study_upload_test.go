package orthanc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	accessEntity "api-pacs/module/access/domain/entity"
	iamApplication "api-pacs/module/iam/application"
	iamEntity "api-pacs/module/iam/domain/entity"
	iamServiceTypes "api-pacs/module/iam/infrastructure/service/types"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
	orthancREST "api-pacs/module/orthanc/interfaces/http/rest"
)

// memoryUploads follows OrthancStudyUploadRepository: one live upload per
// study, a closed row of the same tenant and study is reused.
type memoryUploads struct {
	mu      sync.Mutex
	rows    []*entity.StudyUpload
	counter int
}

func (store *memoryUploads) live(study string) *entity.StudyUpload {
	for _, row := range store.rows {
		if row.StudyInstanceUID == study && row.DeletedAt == nil {
			return row
		}
	}
	return nil
}

func (store *memoryUploads) SelectLiveUploads(_ context.Context, studies []string) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, study := range studies {
		if row := store.live(study); row != nil {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (store *memoryUploads) ClaimUpload(_ context.Context, upload entity.StudyUpload) (entity.StudyUpload, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if row := store.live(upload.StudyInstanceUID); row != nil {
		return *row, false, nil
	}
	for _, row := range store.rows {
		if row.TenantID == upload.TenantID && row.StudyInstanceUID == upload.StudyInstanceUID {
			// a closed row of the same tenant and study is reused
			id := row.ID
			*row = upload
			row.ID, row.InstanceCount, row.DeletedAt = id, 0, nil
			return *row, true, nil
		}
	}
	store.counter++
	upload.ID = fmt.Sprintf("upload-%d", store.counter)
	upload.InstanceCount = 0
	upload.DeletedAt = nil
	store.rows = append(store.rows, &upload)
	return upload, true, nil
}

func (store *memoryUploads) find(id string) *entity.StudyUpload {
	for _, row := range store.rows {
		if row.ID == id {
			return row
		}
	}
	return nil
}

func (store *memoryUploads) UpdateInstanceCount(_ context.Context, id string, count int) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if row := store.find(id); row != nil && row.DeletedAt == nil {
		row.InstanceCount = count
	}
	return nil
}

func (store *memoryUploads) ListUploads(_ context.Context, tenantID, userID string) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if row.TenantID == tenantID && row.DeletedAt == nil && row.InstanceCount > 0 && (userID == "" || row.UploadedByUserID == userID) {
			out = append(out, *row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UploadedAt.After(out[j].UploadedAt) })
	return out, nil
}

func (store *memoryUploads) HasLiveUploadsHiddenFrom(_ context.Context, tenantID, userID string, viewAll bool) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.DeletedAt == nil && !orthancRepository.UploadVisibleTo(*row, tenantID, userID, viewAll) {
			return true, nil
		}
	}
	return false, nil
}

func (store *memoryUploads) SelectExpiredUploads(_ context.Context, now time.Time, limit int) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if row.DeletedAt == nil && !row.ExpiresAt.After(now) && len(out) < limit {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (store *memoryUploads) SelectAbandonedUploads(_ context.Context, startedBefore time.Time, limit int) ([]entity.StudyUpload, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if row.DeletedAt == nil && row.InstanceCount == 0 && !row.UploadedAt.After(startedBefore) && len(out) < limit {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (store *memoryUploads) MarkUploadDeleted(_ context.Context, id string, at time.Time) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if row := store.find(id); row != nil && row.DeletedAt == nil {
		row.DeletedAt = &at
	}
	return nil
}

var _ repository.OrthancStudyUploadRepositoryInterface = (*memoryUploads)(nil)

type recordedAudit struct {
	mu     sync.Mutex
	events []orthancService.UploadAuditEvent
}

func (audit *recordedAudit) LogUpload(_ context.Context, event orthancService.UploadAuditEvent) {
	audit.mu.Lock()
	defer audit.mu.Unlock()
	audit.events = append(audit.events, event)
}

// workspaceUser is one signed-in account of the upload tests.
type workspaceUser struct {
	tenantID    string
	userID      string
	role        string
	permissions []string
}

func (user workspaceUser) token() string { return "session-" + user.tenantID + "-" + user.userID }

type workspaceSessions struct {
	tenantSessionQuery
	users map[string]workspaceUser
}

func (query *workspaceSessions) GetSessionToken(_ context.Context, token string) (iamEntity.TokenSession, error) {
	user, ok := query.users[token]
	if !ok {
		return iamEntity.TokenSession{}, fmt.Errorf("unknown session")
	}
	return iamEntity.TokenSession{TenantID: user.tenantID, UserID: user.userID, Role: user.role}, nil
}

// Resolve gives each user the access of their role plus a custom role
// holding their permissions.
func (query *workspaceSessions) Resolve(_ context.Context, tenantID, userID, role string) (accessEntity.Access, error) {
	for _, user := range query.users {
		if user.tenantID == tenantID && user.userID == userID {
			return accessEntity.ForRole(role, &accessEntity.CustomRole{ID: "role", Name: "role", Permissions: user.permissions, AllModels: true}), nil
		}
	}
	return accessEntity.ForRole(role, nil), nil
}

type keptSessions struct {
	iamApplication.IAMCommandServiceInterface
}

func (*keptSessions) SetTokenSession(context.Context, iamServiceTypes.SetTokenSession) error {
	return nil
}

var uploadTestNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type uploadWorkspace struct {
	owners  *evidenceOwnership
	uploads *memoryUploads
	audit   *recordedAudit
	studies *orthancRepository.UploadAwareTenantStudies
	router  http.Handler
}

// newUploadWorkspace mounts the proxy and GET /v1/uploads as router.go does.
func newUploadWorkspace(owners *evidenceOwnership, users ...workspaceUser) *uploadWorkspace {
	sessions := &workspaceSessions{users: map[string]workspaceUser{}}
	for _, user := range users {
		if user.role == "" {
			user.role = iamEntity.UserRole
		}
		sessions.users[user.token()] = user
	}
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: &keptSessions{},
		IAMQueryServiceInterface:   sessions,
		UserQueryServiceInterface:  &acceptedPolicyQuery{},
		AccessResolver:             sessions,
	}
	workspace := &uploadWorkspace{owners: owners, uploads: &memoryUploads{}, audit: &recordedAudit{}}
	integrity := &orthancService.UploadIntegrity{OrthancBaseURL: func() string { return os.Getenv("ORTHANC_BASE_URL") }, TTL: time.Nanosecond}
	workspace.studies = &orthancRepository.UploadAwareTenantStudies{Owners: owners, Uploads: workspace.uploads, Intact: integrity.Intact}
	proxy := &OrthancProxy{
		TenantStudies: workspace.studies,
		Uploads:       workspace.uploads,
		Audit:         workspace.audit,
		Now:           func() time.Time { return uploadTestNow },
	}
	controller := &orthancREST.OrthancUploadController{Uploads: workspace.uploads}
	router := chi.NewRouter()
	router.Group(func(r chi.Router) {
		r.Use(middleware.TokenSessionOrthancProxyAuthGuard)
		r.Use(middleware.PolicyAcceptanceGuard)
		r.Handle("/proxy/orthanc/dicom-web/*", proxy.DICOMWebProxy())
	})
	router.With(middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard).Get("/v1/uploads", controller.ListUploads)
	workspace.router = router
	return workspace
}

func newOwners(defaultTenant string) *evidenceOwnership {
	return &evidenceOwnership{memoryOwnership: newMemoryOwnership(defaultTenant), evidence: map[string][]string{}}
}

func (workspace *uploadWorkspace) do(t *testing.T, user workspaceUser, method, target string, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+user.token())
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	workspace.router.ServeHTTP(recorder, request)
	return recorder
}

// as is the workspace signed in as user, whatever the request's token.
func (workspace *uploadWorkspace) as(user workspaceUser) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+user.token())
		workspace.router.ServeHTTP(w, r)
	})
}

func (workspace *uploadWorkspace) upload(t *testing.T, user workspaceUser, instance cachedInstance, intoStudy bool) *httptest.ResponseRecorder {
	t.Helper()
	contentType, body := part10STOWBody(instance)
	target := "/proxy/orthanc/dicom-web/studies"
	if intoStudy {
		target += "/" + instance.studyUID
	}
	return workspace.do(t, user, http.MethodPost, target, body, contentType)
}

type apiAnswer struct {
	Success   bool            `json:"success"`
	Message   string          `json:"message"`
	ErrorCode string          `json:"errorCode"`
	Data      json.RawMessage `json:"data"`
}

func decodeAnswer(t *testing.T, recorder *httptest.ResponseRecorder) apiAnswer {
	t.Helper()
	var answer apiAnswer
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer), recorder.Body.String())
	return answer
}

var (
	uploaderA  = workspaceUser{tenantID: "tenant-a", userID: "uploader", permissions: []string{accessEntity.PermStudiesUpload}}
	colleagueA = workspaceUser{tenantID: "tenant-a", userID: "colleague", permissions: []string{accessEntity.PermStudiesUpload}}
	plainA     = workspaceUser{tenantID: "tenant-a", userID: "plain"}
	reviewerA  = workspaceUser{tenantID: "tenant-a", userID: "reviewer", permissions: []string{accessEntity.PermUploadsViewAll}}
	adminA     = workspaceUser{tenantID: "tenant-a", userID: "admin", role: iamEntity.AdminRole}
	uploaderB  = workspaceUser{tenantID: "tenant-b", userID: "uploader-b", permissions: []string{accessEntity.PermStudiesUpload, accessEntity.PermUploadsViewAll}}
)

func TestUploadNeedsTheStudiesUploadPermission(t *testing.T) {
	cases := []struct {
		name   string
		user   workspaceUser
		status int
	}{
		{name: "baseline user", user: plainA, status: http.StatusForbidden},
		{name: "uploads.view_all alone", user: reviewerA, status: http.StatusForbidden},
		{name: "custom role with studies.upload", user: uploaderA, status: http.StatusOK},
		{name: "admin", user: adminA, status: http.StatusOK},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
			upstream := httptest.NewServer(store)
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			workspace := newUploadWorkspace(newOwners("tenant-a"), plainA, reviewerA, uploaderA, adminA)

			instance := tenantInstance(fmt.Sprintf("70%d", index), "PATIENT-UPLOAD")
			for _, intoStudy := range []bool{false, true} {
				got := workspace.upload(t, tc.user, instance, intoStudy)
				require.Equal(t, tc.status, got.Code, got.Body.String())
				if tc.status == http.StatusForbidden {
					answer := decodeAnswer(t, got)
					require.False(t, answer.Success)
					require.Equal(t, "You do not have permission to upload studies", answer.Message)
					require.NotEmpty(t, answer.ErrorCode)
					require.False(t, store.containsSOP(instance.sopUID))
					live, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{instance.studyUID})
					require.NoError(t, err)
					require.Empty(t, live)
				} else {
					require.True(t, store.containsSOP(instance.sopUID))
				}
			}
		})
	}
}

func TestUploadIntoAStudyAlreadyInPACSAIIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		setup func(workspace *uploadWorkspace, store *pagedOrthanc, existing cachedInstance)
		user  workspaceUser
	}{
		{
			name: "study received without a tenant (C-STORE push)",
			setup: func(_ *uploadWorkspace, store *pagedOrthanc, existing cachedInstance) {
				store.instances = append(store.instances, existing)
			},
			user: uploaderA,
		},
		{
			name: "study another tenant retrieved",
			setup: func(workspace *uploadWorkspace, store *pagedOrthanc, existing cachedInstance) {
				store.instances = append(store.instances, existing)
				workspace.owners.own("tenant-b", existing.studyUID)
			},
			user: uploaderA,
		},
		{
			name: "study owned but purged from the cache",
			setup: func(workspace *uploadWorkspace, _ *pagedOrthanc, existing cachedInstance) {
				workspace.owners.own("tenant-b", existing.studyUID)
			},
			user: uploaderA,
		},
		{
			name: "study a colleague started uploading half an hour ago, nothing stored yet",
			setup: func(workspace *uploadWorkspace, _ *pagedOrthanc, existing cachedInstance) {
				_, _, _ = workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: existing.studyUID, UploadedByUserID: colleagueA.userID, UploadedAt: uploadTestNow.Add(-30 * time.Minute)})
			},
			user: uploaderA,
		},
		{
			name: "study a colleague started uploading two hours ago whose instances Orthanc holds",
			setup: func(workspace *uploadWorkspace, store *pagedOrthanc, existing cachedInstance) {
				store.instances = append(store.instances, existing)
				_, _, _ = workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: existing.studyUID, UploadedByUserID: colleagueA.userID, UploadedAt: uploadTestNow.Add(-2 * time.Hour)})
			},
			user: uploaderA,
		},
		{
			name: "study another tenant's user is uploading, not yet in Orthanc",
			setup: func(workspace *uploadWorkspace, _ *pagedOrthanc, existing cachedInstance) {
				upload, _, _ := workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-b", StudyInstanceUID: existing.studyUID, UploadedByUserID: uploaderB.userID, UploadedAt: uploadTestNow.Add(-5 * time.Minute)})
				_ = workspace.uploads.UpdateInstanceCount(context.Background(), upload.ID, 1)
			},
			user: uploaderA,
		},
		{
			name: "study a colleague is uploading",
			setup: func(workspace *uploadWorkspace, store *pagedOrthanc, existing cachedInstance) {
				store.instances = append(store.instances, existing)
				_, _, _ = workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: existing.studyUID, UploadedByUserID: colleagueA.userID, UploadedAt: uploadTestNow.Add(-5 * time.Minute)})
			},
			user: uploaderA,
		},
		{
			name: "study another tenant's user is uploading",
			setup: func(workspace *uploadWorkspace, _ *pagedOrthanc, existing cachedInstance) {
				_, _, _ = workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: "tenant-b", StudyInstanceUID: existing.studyUID, UploadedByUserID: uploaderB.userID, UploadedAt: uploadTestNow.Add(-5 * time.Minute)})
			},
			user: uploaderA,
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
			upstream := httptest.NewServer(store)
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			workspace := newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA, adminA, uploaderB)
			existing := tenantInstance(fmt.Sprintf("71%d", index), "PATIENT-EXISTING")
			tc.setup(workspace, store, existing)
			liveBefore, _ := workspace.uploads.SelectLiveUploads(context.Background(), []string{existing.studyUID})

			added := existing
			added.sopUID = existing.studyUID + ".1.9"
			added.patientName = "PATIENT-ADDED"
			for _, intoStudy := range []bool{false, true} {
				got := workspace.upload(t, tc.user, added, intoStudy)
				require.Equal(t, http.StatusConflict, got.Code, got.Body.String())
				answer := decodeAnswer(t, got)
				require.False(t, answer.Success)
				require.Equal(t, "This study already exists in PACS-AI", answer.Message)
				require.Equal(t, "STUDY_ALREADY_EXISTS", answer.ErrorCode)
				require.False(t, store.containsSOP(added.sopUID), "a refused upload must not reach Orthanc")
			}
			liveAfter, _ := workspace.uploads.SelectLiveUploads(context.Background(), []string{existing.studyUID})
			require.Equal(t, liveBefore, liveAfter, "a refused upload records nothing")
			owned, _ := workspace.owners.SelectOwnedStudies(context.Background(), []string{existing.studyUID})
			if len(owned) == 0 {
				require.Empty(t, workspace.audit.events)
			}
		})
	}
}

func TestTheUploaderContinuesTheirUploadOneInstanceAtATime(t *testing.T) {
	store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
	upstream := httptest.NewServer(store)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	t.Setenv("UPLOAD_RETENTION_DAYS", "7")
	workspace := newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA)

	first := tenantInstance("72", "PATIENT-UPLOAD")
	steps := []struct {
		name      string
		user      workspaceUser
		sop       string
		intoStudy bool
		status    int
		count     int
	}{
		{name: "first instance, study read from the file", user: uploaderA, sop: first.sopUID, status: http.StatusOK, count: 1},
		{name: "second instance into the study", user: uploaderA, sop: first.studyUID + ".1.2", intoStudy: true, status: http.StatusOK, count: 2},
		{name: "third instance, study read from the file", user: uploaderA, sop: first.studyUID + ".1.3", status: http.StatusOK, count: 3},
		{name: "a colleague cannot add to it", user: colleagueA, sop: first.studyUID + ".1.4", intoStudy: true, status: http.StatusConflict, count: 3},
	}
	for _, step := range steps {
		instance := first
		instance.sopUID = step.sop
		got := workspace.upload(t, step.user, instance, step.intoStudy)
		require.Equal(t, step.status, got.Code, "%s: %s", step.name, got.Body.String())
		live, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{first.studyUID})
		require.NoError(t, err)
		require.Len(t, live, 1, step.name)
		require.Equal(t, uploaderA.userID, live[0].UploadedByUserID, step.name)
		require.Equal(t, step.count, live[0].InstanceCount, step.name)
		require.Equal(t, 7*24*time.Hour, live[0].ExpiresAt.Sub(live[0].UploadedAt), "expiry is the first upload plus UPLOAD_RETENTION_DAYS")
	}
	owned, err := workspace.owners.SelectOwnedStudies(context.Background(), []string{first.studyUID})
	require.NoError(t, err)
	require.Empty(t, owned, "an upload never makes the study the tenant's")

	// one audit entry per accepted request, without patient identifiers
	require.Len(t, workspace.audit.events, 3)
	for _, event := range workspace.audit.events {
		require.Equal(t, orthancService.UploadEventStored, event.Event)
		require.Equal(t, uploaderA.userID, event.UserID)
		require.Equal(t, "upload-1", event.UploadID)
		encoded, _ := json.Marshal(event)
		for _, identifier := range []string{first.studyUID, first.patientName, first.patientID} {
			require.NotContains(t, string(encoded), identifier)
		}
	}
	for index, event := range workspace.audit.events {
		require.Equal(t, 1, event.InstancesAdded)
		require.Equal(t, index+1, event.InstanceCount)
	}
}

func TestUploadedStudyIsVisibleToItsUploaderAndToUploadsViewAllOnly(t *testing.T) {
	cases := []struct {
		name          string
		defaultTenant string
		retrievedBy   string
		reader        workspaceUser
		visible       bool
	}{
		{name: "uploader", defaultTenant: "tenant-a", reader: uploaderA, visible: true},
		{name: "colleague of the default tenant", defaultTenant: "tenant-a", reader: colleagueA},
		{name: "baseline user of the default tenant", defaultTenant: "tenant-a", reader: plainA},
		{name: "uploads.view_all", defaultTenant: "tenant-a", reader: reviewerA, visible: true},
		{name: "admin", defaultTenant: "tenant-a", reader: adminA, visible: true},
		{name: "another tenant with uploads.view_all", defaultTenant: "tenant-a", reader: uploaderB},
		{name: "uploader, multi-tenant install", reader: uploaderA, visible: true},
		{name: "colleague, multi-tenant install", reader: colleagueA},
		{name: "uploader after another tenant retrieved the study", defaultTenant: "tenant-a", retrievedBy: "tenant-b", reader: uploaderA},
		{name: "colleague after the tenant retrieved the study", defaultTenant: "tenant-a", retrievedBy: "tenant-a", reader: colleagueA, visible: true},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hospital := tenantInstance(fmt.Sprintf("73%d1", index), "PATIENT-HOSPITAL")
			store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc(hospital)}
			upstream := httptest.NewServer(store)
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			workspace := newUploadWorkspace(newOwners(tc.defaultTenant), uploaderA, colleagueA, plainA, reviewerA, adminA, uploaderB)
			workspace.owners.own("tenant-a", hospital.studyUID)

			uploaded := tenantInstance(fmt.Sprintf("73%d2", index), "PATIENT-UPLOADED")
			require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, uploaded, false).Code)
			if tc.retrievedBy != "" {
				require.NoError(t, workspace.owners.InsertTenantStudy(context.Background(), tc.retrievedBy, uploaded.studyUID))
			}

			search := workspace.do(t, tc.reader, http.MethodGet, "/proxy/orthanc/dicom-web/studies?PatientName=*", nil, "")
			found := qidoStudies(t, search)
			require.Equal(t, tc.visible, contains(found, uploaded.studyUID), "search lists the upload: %v", found)
			if tc.reader.tenantID == "tenant-a" && (tc.defaultTenant == "tenant-a" || tc.retrievedBy == "") {
				require.True(t, contains(found, hospital.studyUID), "the tenant's studies stay listed")
			}
			for _, target := range ohifRequests(uploaded) {
				got := workspace.do(t, tc.reader, http.MethodGet, target.target, nil, "")
				if tc.visible {
					require.Equal(t, http.StatusOK, got.Code, "%s: %s", target.name, got.Body.String())
				} else {
					require.NotContains(t, got.Body.String(), "PATIENT-UPLOADED", target.name)
					require.NotContains(t, got.Body.String(), uploaded.sopUID, target.name)
				}
			}
			byUID := workspace.do(t, tc.reader, http.MethodGet, "/proxy/orthanc/dicom-web/studies?StudyInstanceUID="+url.QueryEscape(uploaded.studyUID), nil, "")
			require.Equal(t, tc.visible, contains(qidoStudies(t, byUID), uploaded.studyUID))
		})
	}
}

func TestUploadsListIsTheCallersOrTheTenantsWithViewAll(t *testing.T) {
	store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
	upstream := httptest.NewServer(store)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	workspace := newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA, plainA, reviewerA, uploaderB)

	mine := tenantInstance("741", "PATIENT-MINE")
	theirs := tenantInstance("742", "PATIENT-THEIRS")
	otherTenant := tenantInstance("743", "PATIENT-OTHER-TENANT")
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, mine, false).Code)
	require.Equal(t, http.StatusOK, workspace.upload(t, colleagueA, theirs, false).Code)
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderB, otherTenant, false).Code)

	cases := []struct {
		name   string
		reader workspaceUser
		want   []string
	}{
		{name: "uploader", reader: uploaderA, want: []string{mine.studyUID}},
		{name: "colleague", reader: colleagueA, want: []string{theirs.studyUID}},
		{name: "user without uploads", reader: plainA, want: []string{}},
		{name: "uploads.view_all", reader: reviewerA, want: []string{mine.studyUID, theirs.studyUID}},
		{name: "other tenant with uploads.view_all", reader: uploaderB, want: []string{otherTenant.studyUID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := workspace.do(t, tc.reader, http.MethodGet, "/v1/uploads", nil, "")
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			answer := decodeAnswer(t, got)
			require.True(t, answer.Success)
			var items []struct {
				StudyInstanceUID string `json:"studyInstanceUID"`
				UploadedBy       struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"uploadedBy"`
				UploadedAt    string `json:"uploadedAt"`
				ExpiresAt     string `json:"expiresAt"`
				InstanceCount int    `json:"instanceCount"`
			}
			require.NoError(t, json.Unmarshal(answer.Data, &items))
			studies := []string{}
			for _, item := range items {
				studies = append(studies, item.StudyInstanceUID)
				require.Equal(t, 1, item.InstanceCount)
				require.NotEmpty(t, item.UploadedBy.ID)
				uploadedAt, err := time.Parse(time.RFC3339, item.UploadedAt)
				require.NoError(t, err)
				expiresAt, err := time.Parse(time.RFC3339, item.ExpiresAt)
				require.NoError(t, err)
				require.Equal(t, entity.UploadRetention(), expiresAt.Sub(uploadedAt))
			}
			require.ElementsMatch(t, tc.want, studies)
		})
	}
}

func TestStoreIntoAStudyTheWorkspaceOwnsWorksAsBeforeUploads(t *testing.T) {
	cases := []struct {
		name      string
		user      workspaceUser
		intoStudy bool
	}{
		{name: "baseline user saves an SR into the study", user: plainA, intoStudy: true},
		{name: "baseline user, study read from the file", user: plainA},
		{name: "user holding studies.upload", user: uploaderA, intoStudy: true},
		{name: "admin", user: adminA},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retrieved := tenantInstance(fmt.Sprintf("75%d", index), "PATIENT-RETRIEVED")
			store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc(retrieved)}
			upstream := httptest.NewServer(store)
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			workspace := newUploadWorkspace(newOwners("tenant-a"), plainA, uploaderA, adminA, colleagueA)
			workspace.owners.own("tenant-a", retrieved.studyUID)

			report := retrieved
			report.seriesUID = retrieved.studyUID + ".99"
			report.sopUID = retrieved.studyUID + ".99.1"
			got := workspace.upload(t, tc.user, report, tc.intoStudy)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			require.True(t, store.containsSOP(report.sopUID))

			live, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{retrieved.studyUID})
			require.NoError(t, err)
			require.Empty(t, live, "no upload record")
			require.Empty(t, workspace.audit.events)
			require.ElementsMatch(t, []string{"tenant-a"}, workspace.owners.ownersOf(retrieved.studyUID), "ownership unchanged")

			// every member of the workspace still reads it
			search := workspace.do(t, colleagueA, http.MethodGet, "/proxy/orthanc/dicom-web/studies?StudyInstanceUID="+url.QueryEscape(retrieved.studyUID), nil, "")
			require.True(t, contains(qidoStudies(t, search), retrieved.studyUID))
		})
	}
}

func TestStoreIntoAStudyTheWorkspaceDoesNotOwnIsAnUpload(t *testing.T) {
	cases := []struct {
		name   string
		user   workspaceUser
		owner  string
		status int
	}{
		{name: "another workspace's study, no studies.upload", user: plainA, owner: "tenant-b", status: http.StatusForbidden},
		{name: "another workspace's study, studies.upload", user: uploaderA, owner: "tenant-b", status: http.StatusConflict},
		{name: "unowned study the default workspace reads, no studies.upload", user: plainA, status: http.StatusForbidden},
		{name: "unowned study the default workspace reads, studies.upload", user: uploaderA, status: http.StatusConflict},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing := tenantInstance(fmt.Sprintf("76%d", index), "PATIENT-EXISTING")
			store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc(existing)}
			upstream := httptest.NewServer(store)
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			workspace := newUploadWorkspace(newOwners("tenant-a"), plainA, uploaderA)
			if tc.owner != "" {
				workspace.owners.own(tc.owner, existing.studyUID)
			}
			added := existing
			added.sopUID = existing.studyUID + ".1.9"
			got := workspace.upload(t, tc.user, added, true)
			require.Equal(t, tc.status, got.Code, got.Body.String())
			require.False(t, store.containsSOP(added.sopUID))
		})
	}
}

func TestAnAbandonedEmptyUploadDoesNotHoldTheStudy(t *testing.T) {
	store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
	upstream := httptest.NewServer(store)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	workspace := newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA, uploaderB)

	cases := []struct {
		name  string
		owner workspaceUser
	}{
		{name: "a colleague's first upload stored nothing two hours ago", owner: colleagueA},
		{name: "another workspace's first upload stored nothing two hours ago", owner: uploaderB},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := tenantInstance(fmt.Sprintf("77%d", index), "PATIENT-RETRY")
			stale, _, err := workspace.uploads.ClaimUpload(context.Background(), entity.StudyUpload{TenantID: tc.owner.tenantID, StudyInstanceUID: instance.studyUID, UploadedByUserID: tc.owner.userID, UploadedAt: uploadTestNow.Add(-2 * time.Hour)})
			require.NoError(t, err)

			got := workspace.upload(t, uploaderA, instance, false)
			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			require.True(t, store.containsSOP(instance.sopUID))
			live, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{instance.studyUID})
			require.NoError(t, err)
			require.Len(t, live, 1)
			require.True(t, live[0].IsBy("tenant-a", uploaderA.userID))
			require.Equal(t, 1, live[0].InstanceCount)
			closed := false
			for _, event := range workspace.audit.events {
				if event.Event == orthancService.UploadEventAbandoned && event.UploadID == stale.ID && event.UserID == tc.owner.userID {
					closed = true
				}
			}
			require.True(t, closed, "the abandoned record is closed and audited")
		})
	}
}

func (store *memoryOwnership) ownersOf(study string) []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []string{}
	for owner := range store.owners[study] {
		out = append(out, owner)
	}
	return out
}

// Regression (2026-12-08): the local cache purge deleted an upload's images
// while its record stayed live. The uploader recovers it by uploading the
// original files again into the same study (the viewer forces the
// StudyInstanceUID), so the model results already stored for it reattach.
func TestTheUploaderUploadsAgainIntoTheirUploadWhoseImagesWereDeleted(t *testing.T) {
	store := &pagedOrthanc{sharedOrthanc: newSharedOrthanc()}
	upstream := httptest.NewServer(store)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	workspace := newUploadWorkspace(newOwners("tenant-a"), uploaderA, colleagueA)

	original := tenantInstance("73", "PATIENT-UPLOAD")
	got := workspace.upload(t, uploaderA, original, false)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	before, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{original.studyUID})
	require.NoError(t, err)
	require.Len(t, before, 1)

	// The images are deleted from Orthanc; the upload record stays live.
	store.mu.Lock()
	store.instances = nil
	store.mu.Unlock()

	again := original
	again.sopUID = original.studyUID + ".1.5" // the anonymizer gives new SOP UIDs
	for _, step := range []struct {
		name   string
		user   workspaceUser
		status int
	}{
		{name: "a colleague cannot fill the deleted upload", user: colleagueA, status: http.StatusConflict},
		{name: "the uploader uploads it again into the same study", user: uploaderA, status: http.StatusOK},
	} {
		got := workspace.upload(t, step.user, again, true)
		require.Equal(t, step.status, got.Code, "%s: %s", step.name, got.Body.String())
	}
	require.True(t, store.containsSOP(again.sopUID), "the uploaded images are back in Orthanc")

	after, err := workspace.uploads.SelectLiveUploads(context.Background(), []string{original.studyUID})
	require.NoError(t, err)
	require.Len(t, after, 1, "the same upload continues; no second record")
	require.Equal(t, before[0].ID, after[0].ID)
	require.Equal(t, uploaderA.userID, after[0].UploadedByUserID)
	require.Equal(t, before[0].ExpiresAt, after[0].ExpiresAt, "uploading again does not extend the retention")
	require.Equal(t, 1, after[0].InstanceCount, "the count follows what Orthanc holds")
}
