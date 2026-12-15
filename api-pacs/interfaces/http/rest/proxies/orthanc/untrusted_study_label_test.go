package orthanc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

const (
	labelVictimTenant  = "victim-workspace"
	labelDefaultTenant = "install-default"
	labelStudyUID      = "1.2.826.0.1.3680043.10.543.90"
	labelStudyID       = "orthanc-study-90"
	labelSeriesBody    = "STUDY-BYTES-90"
)

// orthancLabelArchive is the part of Orthanc 1.12.5 this attack uses: an
// unauthenticated PUT stores a label, and the study and change documents the
// sync reads carry that label back.
type orthancLabelArchive struct {
	mu      sync.Mutex
	order   []string
	studies map[string]*labeledStudy
	changes []labeledChange
	nextSeq int
}

type labeledStudy struct {
	ID     string
	UID    string
	Labels []string
}

type labeledChange struct {
	Seq          int
	ChangeType   string
	ID           string
	ResourceType string
}

func newOrthancLabelArchive() *orthancLabelArchive {
	return &orthancLabelArchive{studies: map[string]*labeledStudy{}}
}

func (archive *orthancLabelArchive) receiveStudy(id, uid string) {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	if _, ok := archive.studies[id]; ok {
		return
	}
	archive.studies[id] = &labeledStudy{ID: id, UID: uid}
	archive.order = append(archive.order, id)
	archive.nextSeq++
	archive.changes = append(archive.changes, labeledChange{
		Seq: archive.nextSeq, ChangeType: "NewStudy", ID: id, ResourceType: "Study",
	})
}

func (archive *orthancLabelArchive) markStable(id string) {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	archive.nextSeq++
	archive.changes = append(archive.changes, labeledChange{
		Seq: archive.nextSeq, ChangeType: "StableStudy", ID: id, ResourceType: "Study",
	})
}

func (archive *orthancLabelArchive) labelOf(id string) []string {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	study := archive.studies[id]
	if study == nil {
		return nil
	}
	out := make([]string, len(study.Labels))
	copy(out, study.Labels)
	return out
}

// orthancLabelAccepted matches ServerToolbox::IsValidLabel in Orthanc 1.12.5:
// non-empty, at most 64 characters, letters, digits, '_' and '-'.
func orthancLabelAccepted(label string) bool {
	if label == "" || len(label) > 64 {
		return false
	}
	for _, character := range label {
		switch {
		case character == '_' || character == '-',
			character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9':
		default:
			return false
		}
	}
	return true
}

func (archive *orthancLabelArchive) addLabel(id, label string) int {
	if !orthancLabelAccepted(label) {
		return http.StatusBadRequest
	}
	archive.mu.Lock()
	defer archive.mu.Unlock()
	study := archive.studies[id]
	if study == nil {
		return http.StatusNotFound
	}
	for _, existing := range study.Labels {
		if existing == label {
			return http.StatusOK
		}
	}
	study.Labels = append(study.Labels, label)
	return http.StatusOK
}

func (archive *orthancLabelArchive) studyJSON(study *labeledStudy) map[string]interface{} {
	labels := append([]string(nil), study.Labels...)
	if labels == nil {
		labels = []string{}
	}
	return map[string]interface{}{
		"ID":     study.ID,
		"Labels": labels,
		"MainDicomTags": map[string]string{
			"StudyInstanceUID": study.UID,
		},
		"IsStable": true,
		"Type":     "Study",
	}
}

func (archive *orthancLabelArchive) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	switch {
	case request.Method == http.MethodPut:
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) != 4 || parts[0] != "studies" || parts[2] != "labels" {
			http.NotFound(writer, request)
			return
		}
		label, err := url.PathUnescape(parts[3])
		if err != nil {
			http.Error(writer, "bad label", http.StatusBadRequest)
			return
		}
		status := archive.addLabel(parts[1], label)
		writer.WriteHeader(status)
		return

	case request.Method == http.MethodGet && path == "/studies":
		archive.mu.Lock()
		defer archive.mu.Unlock()
		since, _ := strconv.Atoi(request.URL.Query().Get("since"))
		limit, _ := strconv.Atoi(request.URL.Query().Get("limit"))
		page := []map[string]interface{}{}
		for index := since; index < len(archive.order) && (limit == 0 || index < since+limit); index++ {
			page = append(page, archive.studyJSON(archive.studies[archive.order[index]]))
		}
		_ = json.NewEncoder(writer).Encode(page)
		return

	case request.Method == http.MethodGet && strings.HasPrefix(path, "/studies/"):
		id := strings.TrimPrefix(path, "/studies/")
		if strings.Contains(id, "/") {
			http.NotFound(writer, request)
			return
		}
		archive.mu.Lock()
		study := archive.studies[id]
		var body map[string]interface{}
		if study != nil {
			body = archive.studyJSON(study)
		}
		archive.mu.Unlock()
		if body == nil {
			http.NotFound(writer, request)
			return
		}
		_ = json.NewEncoder(writer).Encode(body)
		return

	case request.Method == http.MethodGet && path == "/changes":
		archive.mu.Lock()
		defer archive.mu.Unlock()
		last := archive.nextSeq
		if request.URL.Query().Has("last") {
			_ = json.NewEncoder(writer).Encode(map[string]interface{}{
				"Changes": []interface{}{}, "Done": true, "Last": last,
			})
			return
		}
		since, _ := strconv.Atoi(request.URL.Query().Get("since"))
		var out []map[string]interface{}
		for _, change := range archive.changes {
			if change.Seq > since {
				out = append(out, map[string]interface{}{
					"Seq":          change.Seq,
					"ChangeType":   change.ChangeType,
					"ResourceType": change.ResourceType,
					"ID":           change.ID,
					"Path":         "/studies/" + change.ID,
				})
			}
		}
		_ = json.NewEncoder(writer).Encode(map[string]interface{}{
			"Changes": out, "Done": true, "Last": last,
		})
		return

	case request.Method == http.MethodGet && strings.HasPrefix(path, "/dicom-web/studies/"+labelStudyUID):
		writer.Header().Set("Content-Type", "application/dicom+json")
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, labelSeriesBody)
		return

	default:
		http.NotFound(writer, request)
	}
}

type labelOwnership struct {
	mu            sync.Mutex
	owners        map[string]map[string]bool
	inserts       []labelInsert
	defaultTenant string
}

type labelInsert struct {
	TenantID string
	Study    string
}

func newLabelOwnership(defaultTenant string) *labelOwnership {
	return &labelOwnership{owners: map[string]map[string]bool{}, defaultTenant: defaultTenant}
}

func (store *labelOwnership) InsertTenantStudy(_ context.Context, tenantID, study string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.inserts = append(store.inserts, labelInsert{TenantID: tenantID, Study: study})
	if store.owners[study] == nil {
		store.owners[study] = map[string]bool{}
	}
	store.owners[study][tenantID] = true
	return nil
}

func (store *labelOwnership) inserted(tenantID, study string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, insert := range store.inserts {
		if insert.TenantID == tenantID && insert.Study == study {
			return true
		}
	}
	return false
}

func (store *labelOwnership) SelectTenantStudies(_ context.Context, tenantID string, studies []string) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	var out []string
	for _, study := range studies {
		owners := store.owners[study]
		if owners[tenantID] || (store.defaultTenant != "" && tenantID == store.defaultTenant && len(owners) == 0) {
			out = append(out, study)
		}
	}
	return out, nil
}

func (store *labelOwnership) SelectOwnedStudies(_ context.Context, studies []string) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	var out []string
	for _, study := range studies {
		if len(store.owners[study]) > 0 {
			out = append(out, study)
		}
	}
	return out, nil
}

func (store *labelOwnership) SeesEveryStudy(_ context.Context, tenantID string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.defaultTenant == "" || tenantID != store.defaultTenant {
		return false, nil
	}
	for _, owners := range store.owners {
		for owner := range owners {
			if owner != tenantID {
				return false, nil
			}
		}
	}
	return true, nil
}

func (store *labelOwnership) SelectTenantStudyEvidence(context.Context, []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}

func putTenantLabel(t *testing.T, archiveURL, orthancID, tenantID string) {
	t.Helper()
	label := orthancService.TenantLabelPrefix + tenantID
	request, err := http.NewRequest(http.MethodPut, archiveURL+"/studies/"+orthancID+"/labels/"+label, nil)
	require.NoError(t, err)
	request.Header.Del("Authorization")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	require.Equal(t, http.StatusOK, response.StatusCode)
}

func openStudy(t *testing.T, ownership *labelOwnership, tenantID, studyUID, suffix string) *httptest.ResponseRecorder {
	t.Helper()
	handler := ownedRouter(tenantID, ownership)
	return call(t, handler, tenantID, http.MethodGet, "/proxy/orthanc/dicom-web/studies/"+studyUID+suffix, nil, "")
}

func requireStudyClosed(t *testing.T, ownership *labelOwnership, tenantID, studyUID string) {
	t.Helper()
	require.False(t, ownership.inserted(tenantID, studyUID), "ownership was written for %s", tenantID)
	for _, suffix := range []string{"/metadata", "/series"} {
		response := openStudy(t, ownership, tenantID, studyUID, suffix)
		require.Equal(t, http.StatusNotFound, response.Code, "%s %s", suffix, response.Body.String())
		require.NotContains(t, response.Body.String(), labelSeriesBody)
	}
}

func TestBackfillDoesNotGrantAWorkspaceFromAnOrthancStudyLabel(t *testing.T) {
	archive := newOrthancLabelArchive()
	archive.receiveStudy(labelStudyID, labelStudyUID)
	server := httptest.NewServer(archive)
	defer server.Close()
	t.Setenv("ORTHANC_BASE_URL", server.URL)

	putTenantLabel(t, server.URL, labelStudyID, labelVictimTenant)
	require.Equal(t, []string{orthancService.TenantLabelPrefix + labelVictimTenant}, archive.labelOf(labelStudyID))

	ownership := newLabelOwnership("")
	sync := &orthancService.TenantStudySync{Store: ownership, OrthancBaseURL: server.URL}
	report, err := sync.Backfill(context.Background())
	require.NoError(t, err)
	require.Zero(t, report.ByLabel)
	require.Equal(t, 1, report.Unassigned)
	requireStudyClosed(t, ownership, labelVictimTenant, labelStudyUID)
	require.Equal(t, []string{orthancService.TenantLabelPrefix + labelVictimTenant}, archive.labelOf(labelStudyID))
}

func TestFollowDoesNotGrantAWorkspaceFromALabelPresentWhenTheStudyArrives(t *testing.T) {
	archive := newOrthancLabelArchive()
	archive.receiveStudy(labelStudyID, labelStudyUID)
	server := httptest.NewServer(archive)
	defer server.Close()
	t.Setenv("ORTHANC_BASE_URL", server.URL)

	putTenantLabel(t, server.URL, labelStudyID, labelVictimTenant)
	archive.markStable(labelStudyID)

	ownership := newLabelOwnership("")
	sync := &orthancService.TenantStudySync{Store: ownership, OrthancBaseURL: server.URL}
	_, report, err := sync.Follow(context.Background(), 0)
	require.NoError(t, err)
	require.Zero(t, report.ByLabel)
	require.GreaterOrEqual(t, report.Unassigned, 1)
	requireStudyClosed(t, ownership, labelVictimTenant, labelStudyUID)
}

func TestFollowDoesNotGrantAWorkspaceFromALabelAddedBeforeTheStudyIsStable(t *testing.T) {
	archive := newOrthancLabelArchive()
	archive.receiveStudy(labelStudyID, labelStudyUID)
	server := httptest.NewServer(archive)
	defer server.Close()
	t.Setenv("ORTHANC_BASE_URL", server.URL)

	ownership := newLabelOwnership("")
	sync := &orthancService.TenantStudySync{Store: ownership, OrthancBaseURL: server.URL}
	cursor, report, err := sync.Follow(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, 1, report.Unassigned)
	require.False(t, ownership.inserted(labelVictimTenant, labelStudyUID))

	putTenantLabel(t, server.URL, labelStudyID, labelVictimTenant)
	archive.markStable(labelStudyID)

	_, report, err = sync.Follow(context.Background(), cursor)
	require.NoError(t, err)
	require.Zero(t, report.ByLabel)
	require.Equal(t, 1, report.Unassigned)
	requireStudyClosed(t, ownership, labelVictimTenant, labelStudyUID)
}

func TestBackfillDoesNotLetAStudyLabelReplaceTheDefaultTenant(t *testing.T) {
	archive := newOrthancLabelArchive()
	archive.receiveStudy(labelStudyID, labelStudyUID)
	server := httptest.NewServer(archive)
	defer server.Close()
	t.Setenv("ORTHANC_BASE_URL", server.URL)

	putTenantLabel(t, server.URL, labelStudyID, labelVictimTenant)

	ownership := newLabelOwnership(labelDefaultTenant)
	sync := &orthancService.TenantStudySync{
		Store:           ownership,
		OrthancBaseURL:  server.URL,
		DefaultTenantID: labelDefaultTenant,
	}
	report, err := sync.Backfill(context.Background())
	require.NoError(t, err)
	require.Zero(t, report.ByLabel)
	require.Equal(t, 1, report.ByDefault)
	requireStudyClosed(t, ownership, labelVictimTenant, labelStudyUID)

	require.True(t, ownership.inserted(labelDefaultTenant, labelStudyUID))
	for _, suffix := range []string{"/metadata", "/series"} {
		response := openStudy(t, ownership, labelDefaultTenant, labelStudyUID, suffix)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), labelSeriesBody)
	}
}
