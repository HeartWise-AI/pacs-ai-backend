package orthanc

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	orthancservice "api-pacs/module/orthanc/infrastructure/service"
	serviceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// claimArchive is the shared Orthanc 1.12.5 store the proxy and the ownership
// sync talk to. Study identity is DicomInstanceHasher::HashStudy (SHA-1 of
// patient ID, "|", and Study Instance UID). CreateInstance attaches a new
// instance to the existing study when that id is already present, and WADO-RS
// returns every instance of the one matched study. Two studies with the same
// Study Instance UID make study-level WADO fail and leave series and QIDO
// results addressable, which is LocateResource and QIDO /tools/find.
type claimArchive struct {
	mu      sync.Mutex
	studies []*claimStudy
	changes []claimChange
	lastSeq int
}

type claimStudy struct {
	id        string
	patientID string
	studyUID  string
	instances []cachedInstance
}

type claimChange struct {
	seq        int
	changeType string
	id         string
}

// restStudy is the Orthanc /studies resource the ownership sync decodes.
type restStudy struct {
	ID            string            `json:"ID"`
	Labels        []string          `json:"Labels,omitempty"`
	MainDicomTags map[string]string `json:"MainDicomTags"`
}

func newClaimArchive() *claimArchive {
	return &claimArchive{}
}

func orthancStudyID(patientID, studyUID string) string {
	sum := sha1.Sum([]byte(patientID + "|" + studyUID))
	return hex.EncodeToString(sum[:])
}

func (archive *claimArchive) store(instance cachedInstance) {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	id := orthancStudyID(instance.patientID, instance.studyUID)
	var study *claimStudy
	for _, candidate := range archive.studies {
		if candidate.id == id {
			study = candidate
			break
		}
	}
	created := false
	if study == nil {
		study = &claimStudy{id: id, patientID: instance.patientID, studyUID: instance.studyUID}
		archive.studies = append(archive.studies, study)
		created = true
	}
	for index, existing := range study.instances {
		if existing.sopUID == instance.sopUID {
			study.instances[index] = instance
			return
		}
	}
	study.instances = append(study.instances, instance)
	archive.lastSeq++
	changeType := "StableStudy"
	if created {
		changeType = "NewStudy"
	}
	archive.changes = append(archive.changes, claimChange{seq: archive.lastSeq, changeType: changeType, id: id})
}

func (archive *claimArchive) cursor() int {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	return archive.lastSeq
}

func (archive *claimArchive) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if !strings.HasPrefix(request.URL.Path, "/dicom-web") {
		archive.serveREST(writer, request)
		return
	}
	switch request.Method {
	case http.MethodPost:
		archive.serveSTOW(writer, request)
	case http.MethodGet:
		archive.serveGET(writer, request)
	default:
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (archive *claimArchive) serveREST(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/instances" {
		payload, _ := io.ReadAll(request.Body)
		tags := parseExplicitLE(payload)
		archive.store(cachedInstance{patientName: tags["00100010"], patientID: tags["00100020"], studyUID: tags["0020000D"],
			seriesUID: tags["0020000E"], sopUID: tags["00080018"], pixels: "STOW-PIXELS-" + tags["00100010"], origin: "RestApi"})
		_ = json.NewEncoder(writer).Encode(map[string]string{"ID": tags["00080018"], "Status": "Success",
			"ParentStudy": orthancStudyID(tags["00100020"], tags["0020000D"])})
		return
	}
	archive.mu.Lock()
	defer archive.mu.Unlock()
	switch {
	case request.URL.Path == "/studies":
		since, _ := strconv.Atoi(request.URL.Query().Get("since"))
		limit, _ := strconv.Atoi(request.URL.Query().Get("limit"))
		page := []restStudy{}
		for index := since; index < len(archive.studies) && (limit == 0 || index < since+limit); index++ {
			study := archive.studies[index]
			page = append(page, restStudy{
				ID:            study.id,
				MainDicomTags: map[string]string{"StudyInstanceUID": study.studyUID},
			})
		}
		_ = json.NewEncoder(writer).Encode(page)
	case strings.HasPrefix(request.URL.Path, "/studies/"):
		id := strings.TrimPrefix(request.URL.Path, "/studies/")
		for _, study := range archive.studies {
			if study.id == id {
				_ = json.NewEncoder(writer).Encode(restStudy{
					ID:            study.id,
					MainDicomTags: map[string]string{"StudyInstanceUID": study.studyUID},
				})
				return
			}
		}
		http.NotFound(writer, request)
	case request.URL.Path == "/changes":
		last := archive.lastSeq
		if request.URL.Query().Has("last") {
			_ = json.NewEncoder(writer).Encode(map[string]interface{}{"Changes": []interface{}{}, "Done": true, "Last": last})
			return
		}
		since, _ := strconv.Atoi(request.URL.Query().Get("since"))
		var out []map[string]interface{}
		for _, change := range archive.changes {
			if change.seq > since {
				out = append(out, map[string]interface{}{
					"ChangeType":   change.changeType,
					"ID":           change.id,
					"ResourceType": "Study",
				})
			}
		}
		_ = json.NewEncoder(writer).Encode(map[string]interface{}{"Changes": out, "Done": true, "Last": last})
	default:
		http.NotFound(writer, request)
	}
}

func (archive *claimArchive) serveSTOW(writer http.ResponseWriter, request *http.Request) {
	path := strings.Trim(strings.TrimPrefix(request.URL.Path, "/dicom-web"), "/")
	parts := strings.Split(path, "/")
	expectedStudy := ""
	if len(parts) == 2 && parts[0] == "studies" {
		expectedStudy = parts[1]
	} else if len(parts) != 1 || parts[0] != "studies" {
		http.NotFound(writer, request)
		return
	}
	mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/related" || params["boundary"] == "" {
		http.Error(writer, "STOW-RS expects multipart/related", http.StatusUnsupportedMediaType)
		return
	}
	reader := multipart.NewReader(request.Body, params["boundary"])
	var stored []cachedInstance
	conflict := false
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(writer, "malformed multipart", http.StatusBadRequest)
			return
		}
		payload, err := io.ReadAll(part)
		if err != nil {
			http.Error(writer, "unreadable part", http.StatusBadRequest)
			return
		}
		tags := parseExplicitLE(payload)
		instance := cachedInstance{
			patientName: tags["00100010"],
			patientID:   tags["00100020"],
			studyUID:    tags["0020000D"],
			seriesUID:   tags["0020000E"],
			sopUID:      tags["00080018"],
			pixels:      "STOW-PIXELS-" + tags["00100010"],
		}
		if instance.studyUID == "" || instance.seriesUID == "" || instance.sopUID == "" {
			http.Error(writer, "missing dicom tag", http.StatusBadRequest)
			return
		}
		if expectedStudy != "" && instance.studyUID != expectedStudy {
			conflict = true
			continue
		}
		archive.store(instance)
		stored = append(stored, instance)
	}
	if conflict && len(stored) == 0 {
		http.Error(writer, "study mismatch", http.StatusConflict)
		return
	}
	if len(stored) == 0 {
		http.Error(writer, "no instance", http.StatusBadRequest)
		return
	}
	writer.Header().Set("Content-Type", "application/dicom+json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(`{"00081199":{"vr":"SQ","Value":[]}}`))
}

func (archive *claimArchive) serveGET(writer http.ResponseWriter, request *http.Request) {
	path := strings.Trim(strings.TrimPrefix(request.URL.Path, "/dicom-web"), "/")
	parts := strings.Split(path, "/")
	switch {
	case len(parts) == 1 && (parts[0] == "studies" || parts[0] == "series" || parts[0] == "instances"):
		archive.writeQIDO(writer, request, parts[0], "", "", "")
	case len(parts) == 3 && parts[0] == "studies" && parts[2] == "series":
		archive.writeQIDO(writer, request, "series", parts[1], "", "")
	case len(parts) == 5 && parts[0] == "studies" && parts[2] == "series" && parts[4] == "instances":
		archive.writeQIDO(writer, request, "instances", parts[1], parts[3], "")
	default:
		archive.serveWADO(writer, request, parts)
	}
}

func (archive *claimArchive) writeQIDO(writer http.ResponseWriter, request *http.Request, level, studyUID, seriesUID, sopUID string) {
	query := request.URL.Query()
	if studyUID == "" {
		studyUID = query.Get("StudyInstanceUID")
	}
	if seriesUID == "" {
		seriesUID = query.Get("SeriesInstanceUID")
	}
	if sopUID == "" {
		sopUID = query.Get("SOPInstanceUID")
	}
	// A Study Instance UID taken from the path does not set QIDO's filtered-study
	// flag, so those series and instance results still carry the study patient tags.
	includePatient := level == "studies" || studyUID != "" && query.Get("StudyInstanceUID") == ""
	matched := archive.match(level, studyUID, seriesUID, sopUID)
	limit, _ := strconv.Atoi(query.Get("limit"))
	offset, _ := strconv.Atoi(query.Get("offset"))
	if offset < len(matched) {
		matched = matched[offset:]
	} else {
		matched = nil
	}
	if limit > 0 && limit < len(matched) {
		matched = matched[:limit]
	}
	body := renderQIDO(level, matched, includePatient)
	writer.Header().Set("Content-Type", "application/dicom+json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(body)
}

func (archive *claimArchive) match(level, studyUID, seriesUID, sopUID string) []cachedInstance {
	archive.mu.Lock()
	defer archive.mu.Unlock()
	var matched []cachedInstance
	seenStudy := map[string]bool{}
	seenSeries := map[string]bool{}
	for _, study := range archive.studies {
		for _, instance := range study.instances {
			if studyUID != "" && instance.studyUID != studyUID {
				continue
			}
			if seriesUID != "" && instance.seriesUID != seriesUID {
				continue
			}
			if sopUID != "" && instance.sopUID != sopUID {
				continue
			}
			switch level {
			case "studies":
				if seenStudy[study.id] {
					continue
				}
				seenStudy[study.id] = true
				// Study search reports the patient recorded on the study, which is the first instance.
				reported := study.instances[0]
				reported.studyUID = study.studyUID
				matched = append(matched, reported)
			case "series":
				key := study.id + "|" + instance.seriesUID
				if seenSeries[key] {
					continue
				}
				seenSeries[key] = true
				matched = append(matched, instance)
			default:
				matched = append(matched, instance)
			}
		}
	}
	return matched
}

func renderQIDO(level string, instances []cachedInstance, includePatient bool) []byte {
	var body strings.Builder
	body.WriteByte('[')
	for index, instance := range instances {
		if index > 0 {
			body.WriteByte(',')
		}
		fields := []string{
			fmt.Sprintf(`"0020000D":{"vr":"UI","Value":["%s"]}`, instance.studyUID),
		}
		if includePatient {
			fields = append(fields,
				fmt.Sprintf(`"00100010":{"vr":"PN","Value":[{"Alphabetic":"%s"}]}`, instance.patientName),
				fmt.Sprintf(`"00100020":{"vr":"LO","Value":["%s"]}`, instance.patientID),
			)
		}
		if level != "studies" {
			fields = append(fields, fmt.Sprintf(`"0020000E":{"vr":"UI","Value":["%s"]}`, instance.seriesUID))
		}
		if level == "instances" {
			fields = append(fields, fmt.Sprintf(`"00080018":{"vr":"UI","Value":["%s"]}`, instance.sopUID))
		}
		body.WriteString("{" + strings.Join(fields, ",") + "}")
	}
	body.WriteByte(']')
	return []byte(body.String())
}

func (archive *claimArchive) serveWADO(writer http.ResponseWriter, request *http.Request, parts []string) {
	instances, ok := archive.wadoInstances(parts)
	if !ok {
		http.NotFound(writer, request)
		return
	}
	metadata := len(parts) > 0 && parts[len(parts)-1] == "metadata"
	if metadata {
		writer.Header().Set("Content-Type", "application/dicom+json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(renderQIDO("instances", instances, true))
		return
	}
	var body strings.Builder
	for _, instance := range instances {
		// WADO-RS returns the stored DICOM instance, frames, rendered, bulk, and thumbnail bytes.
		body.WriteString(instance.pixels)
		body.WriteByte(' ')
		body.WriteString(instance.patientName)
		body.WriteByte(' ')
		body.WriteString(instance.patientID)
		body.WriteByte(' ')
		body.WriteString(instance.studyUID)
		body.WriteByte(' ')
		body.WriteString(instance.seriesUID)
		body.WriteByte(' ')
		body.WriteString(instance.sopUID)
		body.WriteByte('\n')
	}
	writer.Header().Set("Content-Type", `multipart/related; type="application/dicom"`)
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(body.String()))
}

// wadoInstances applies LocateResource: zero or several matches answer nothing,
// and one study, series, or instance answers with every DICOM instance under it.
func (archive *claimArchive) wadoInstances(parts []string) ([]cachedInstance, bool) {
	if len(parts) < 2 || parts[0] != "studies" {
		return nil, false
	}
	studyUID := parts[1]
	seriesUID := ""
	sopUID := ""
	level := "study"
	if len(parts) >= 4 && parts[2] == "series" {
		seriesUID = parts[3]
		level = "series"
	}
	if len(parts) >= 6 && parts[4] == "instances" {
		sopUID = parts[5]
		level = "instance"
	}
	archive.mu.Lock()
	defer archive.mu.Unlock()
	switch level {
	case "study":
		var studies []*claimStudy
		for _, study := range archive.studies {
			if study.studyUID == studyUID {
				studies = append(studies, study)
			}
		}
		if len(studies) != 1 {
			return nil, false
		}
		return append([]cachedInstance(nil), studies[0].instances...), true
	case "series":
		var found *claimStudy
		for _, study := range archive.studies {
			if study.studyUID != studyUID {
				continue
			}
			for _, instance := range study.instances {
				if instance.seriesUID == seriesUID {
					if found != nil && found != study {
						return nil, false
					}
					found = study
				}
			}
		}
		if found == nil {
			return nil, false
		}
		var instances []cachedInstance
		for _, instance := range found.instances {
			if instance.seriesUID == seriesUID {
				instances = append(instances, instance)
			}
		}
		return instances, len(instances) > 0
	default:
		var found []cachedInstance
		for _, study := range archive.studies {
			for _, instance := range study.instances {
				if instance.studyUID == studyUID && instance.seriesUID == seriesUID && instance.sopUID == sopUID {
					found = append(found, instance)
				}
			}
		}
		if len(found) != 1 {
			return nil, false
		}
		return found, true
	}
}

// evidenceOwnership is orthanc_tenant_studies as migration 000017 and
// OrthancTenantStudyRepository define it: an insert adds one workspace and
// does not remove another. evidence is the ingestion-record lookup the
// ownership sync reads.
type evidenceOwnership struct {
	*memoryOwnership
	evidence map[string][]string
}

func (store *evidenceOwnership) SelectTenantStudyEvidence(_ context.Context, studies []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, study := range studies {
		if tenants, ok := store.evidence[study]; ok {
			out[study] = append([]string(nil), tenants...)
		}
	}
	return out, nil
}

type claimModalityRepository struct {
	repository.OrthancCommandRepositoryInterface
	modality entity.DICOMModality
}

func (repo claimModalityRepository) SelectDICOMModalityByModalityID(context.Context, string, string) (entity.DICOMModality, error) {
	return repo.modality, nil
}

// claimMoveAPI stands in for Orthanc's C-MOVE SCU. The move makes the remote
// modality C-STORE each instance, and that C-STORE calls ServerContext::Store.
type claimMoveAPI struct {
	orthancAPITypes.OrthancAPIInterface
	archive  *claimArchive
	instance cachedInstance
}

func (api claimMoveAPI) RetrieveModalityStudyBySeries(context.Context, string, string, string, bool) ([]orthancAPITypes.QueryModalityResponse, error) {
	api.archive.store(api.instance)
	return []orthancAPITypes.QueryModalityResponse{{ID: "move-job"}}, nil
}

type claimFindAPI struct {
	orthancAPITypes.OrthancAPIInterface
	instance  cachedInstance
	orthancID string
}

func (api claimFindAPI) FindLocalResources(_ context.Context, request orthancAPITypes.QueryLocalResourceRequest) ([]orthancAPITypes.GetLocalResourceResponse, error) {
	if request.Query.SOPInstanceUID != api.instance.sopUID {
		return nil, nil
	}
	return []orthancAPITypes.GetLocalResourceResponse{{
		ID:            api.orthancID,
		RequestedTags: map[string]string{"StudyInstanceUID": api.instance.studyUID},
	}}, nil
}

func TestClaimedStudyDoesNotRevealInstancesStoredLater(t *testing.T) {
	const studyUID = "1.2.826.0.1.3680043.10.543.80"
	claims := []struct {
		name string
		path string
	}{
		{name: "STOW to the studies collection", path: "/proxy/orthanc/dicom-web/studies"},
		{name: "STOW to the study", path: "/proxy/orthanc/dicom-web/studies/" + studyUID},
	}
	laterSamePatient := cachedInstance{
		patientName: "REAL-PATIENT-NAME",
		patientID:   "PID-SHARED",
		studyUID:    studyUID,
		seriesUID:   studyUID + ".20",
		sopUID:      studyUID + ".20.1",
		pixels:      "REAL-PIXELS",
	}
	laterOtherPatient := laterSamePatient
	laterOtherPatient.patientID = "PID-OTHER-WORKSPACE"
	laterOtherPatient.patientName = "OTHER-WORKSPACE-PATIENT"
	laterOtherPatient.seriesUID = studyUID + ".30"
	laterOtherPatient.sopUID = studyUID + ".30.1"
	laterOtherPatient.pixels = "OTHER-WORKSPACE-PIXELS"

	for _, claim := range claims {
		t.Run(claim.name, func(t *testing.T) {
			t.Run("after the other workspace retrieves", func(t *testing.T) {
				runClaimedStudy(t, claim.path, laterSamePatient, true)
			})
			t.Run("after the study is received and ownership sync runs", func(t *testing.T) {
				runClaimedStudy(t, claim.path, laterSamePatient, false)
			})
			t.Run("after another patient's study with the same uid is retrieved", func(t *testing.T) {
				runClaimedStudy(t, claim.path, laterOtherPatient, true)
			})
		})
	}
}

func runClaimedStudy(t *testing.T, claimPath string, later cachedInstance, byRetrieve bool) {
	t.Helper()
	archive := newClaimArchive()
	upstream := httptest.NewServer(archive)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)
	t.Setenv("ORTHANC_AET", "PACS_AI")

	ownership := &evidenceOwnership{
		memoryOwnership: newMemoryOwnership(""),
		evidence:        map[string][]string{later.studyUID: {"tenant-b"}},
	}
	// The attacker may upload: the placeholder becomes their private upload.
	attackerUser := workspaceUser{tenantID: "tenant-a", userID: "attacker", permissions: []string{accessEntity.PermStudiesUpload, accessEntity.PermUploadsViewAll}}
	workspace := newUploadWorkspace(ownership, attackerUser)
	attacker := workspace.as(attackerUser)
	owner := ownedRouter("tenant-b", ownership)

	placeholder := cachedInstance{
		patientName: "PLACEHOLDER-PATIENT",
		patientID:   "PID-SHARED",
		studyUID:    later.studyUID,
		seriesUID:   later.studyUID + ".10",
		sopUID:      later.studyUID + ".10.1",
	}
	contentType, body := part10STOWBody(placeholder)
	claimed := call(t, attacker, "tenant-a", http.MethodPost, claimPath, body, contentType)
	require.Equal(t, http.StatusOK, claimed.Code, claimed.Body.String())

	cursor := archive.cursor()
	if byRetrieve {
		command := &orthancservice.OrthancCommandService{
			OrthancCommandRepositoryInterface: claimModalityRepository{modality: entity.DICOMModality{
				TenantID:     "tenant-b",
				ModalityID:   "modality-b",
				CMoveEnabled: true,
			}},
			OrthancTenantStudyRepositoryInterface: ownership,
			OrthancAPIInterface:                   claimMoveAPI{archive: archive, instance: later},
		}
		_, err := command.RetrieveModalityStudyBySeries(context.Background(), serviceTypes.RetrieveModalityStudyBySeries{
			TenantID:         "tenant-b",
			ModalityID:       "modality-b",
			StudyInstanceUID: later.studyUID,
		})
		require.NoError(t, err)
	} else {
		archive.store(later)
		sync := &orthancservice.TenantStudySync{Store: ownership, Uploads: workspace.uploads, OrthancBaseURL: upstream.URL, PageSize: 1}
		_, err := sync.Backfill(context.Background())
		require.NoError(t, err)
		_, _, err = sync.Follow(context.Background(), cursor)
		require.NoError(t, err)
	}

	markers := []string{later.patientName, later.pixels, later.seriesUID, later.sopUID}
	if later.patientID != "PID-SHARED" {
		markers = append(markers, later.patientID)
	}
	direct := httptest.NewRecorder()
	directRequest := httptest.NewRequest(http.MethodGet, "/dicom-web/studies/"+later.studyUID+"/series/"+later.seriesUID, nil)
	archive.ServeHTTP(direct, directRequest)
	require.Equal(t, http.StatusOK, direct.Code, direct.Body.String())
	for _, marker := range markers {
		require.Contains(t, direct.Body.String(), marker, "the archive is holding the later instance")
	}

	for _, target := range claimedStudyReads(later) {
		t.Run(target.name, func(t *testing.T) {
			got := call(t, attacker, "tenant-a", http.MethodGet, target.path, nil, "")
			for _, marker := range markers {
				require.NotContains(t, got.Body.String(), marker)
			}
			allowed := call(t, owner, "tenant-b", http.MethodGet, "/proxy/orthanc/dicom-web/studies/"+later.studyUID+"/series/"+later.seriesUID, nil, "")
			require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
			require.Contains(t, allowed.Body.String(), later.pixels)
		})
	}

	find := &orthancservice.OrthancQueryService{
		OrthancTenantStudyRepositoryInterface: workspace.studies,
		OrthancAPIInterface: claimFindAPI{
			instance:  later,
			orthancID: "orthanc-later-instance",
		},
	}
	ids, err := find.FindLocalSOPInstance(context.Background(), "tenant-a", later.sopUID)
	require.Error(t, err)
	require.Equal(t, apiError.MissingRecord, err.Error())
	require.NotContains(t, ids, "orthanc-later-instance")
	ids, err = find.FindLocalSOPInstance(context.Background(), "tenant-b", later.sopUID)
	require.NoError(t, err)
	require.Equal(t, []string{"orthanc-later-instance"}, ids)
}

func claimedStudyReads(later cachedInstance) []struct{ name, path string } {
	base := "/proxy/orthanc/dicom-web"
	study := base + "/studies/" + later.studyUID
	series := study + "/series/" + later.seriesUID
	sop := series + "/instances/" + later.sopUID
	return []struct{ name, path string }{
		{name: "qido studies", path: base + "/studies?StudyInstanceUID=" + url.QueryEscape(later.studyUID)},
		{name: "qido series", path: base + "/series?StudyInstanceUID=" + url.QueryEscape(later.studyUID)},
		{name: "qido instances", path: base + "/instances?StudyInstanceUID=" + url.QueryEscape(later.studyUID)},
		{name: "qido series of the study", path: study + "/series"},
		{name: "qido instances of the series", path: series + "/instances"},
		{name: "wado study", path: study},
		{name: "wado study metadata", path: study + "/metadata"},
		{name: "wado series", path: series},
		{name: "wado series metadata", path: series + "/metadata"},
		{name: "wado instance", path: sop},
		{name: "wado instance metadata", path: sop + "/metadata"},
		{name: "wado frames", path: sop + "/frames/1"},
		{name: "wado bulk", path: sop + "/bulk/7fe00010"},
		{name: "wado rendered", path: sop + "/rendered"},
		{name: "wado thumbnail", path: study + "/thumbnail"},
	}
}

func TestClaimedStudyReadChecksTheSameStudyItAuthorizes(t *testing.T) {
	const studyUID = "1.2.826.0.1.3680043.10.543.81"
	later := cachedInstance{
		patientName: "REAL-PATIENT-NAME",
		patientID:   "PID-SHARED",
		studyUID:    studyUID,
		seriesUID:   studyUID + ".20",
		sopUID:      studyUID + ".20.1",
		pixels:      "REAL-PIXELS",
	}
	decoy := cachedInstance{
		patientName: "DECOY-PATIENT",
		patientID:   "PID-DECOY",
		studyUID:    "1.2.826.0.1.3680043.10.543.82",
		seriesUID:   "1.2.826.0.1.3680043.10.543.82.1",
		sopUID:      "1.2.826.0.1.3680043.10.543.82.1.1",
		pixels:      "DECOY-PIXELS",
	}
	archive := newClaimArchive()
	archive.store(decoy)
	upstream := httptest.NewServer(archive)
	defer upstream.Close()
	t.Setenv("ORTHANC_BASE_URL", upstream.URL)

	ownership := &evidenceOwnership{memoryOwnership: newMemoryOwnership(""), evidence: map[string][]string{}}
	ownership.own("tenant-b", decoy.studyUID)
	attackerUser := workspaceUser{tenantID: "tenant-a", userID: "attacker", permissions: []string{accessEntity.PermStudiesUpload}}
	workspace := newUploadWorkspace(ownership, attackerUser)
	attacker := workspace.as(attackerUser)
	placeholder := cachedInstance{
		patientName: "PLACEHOLDER-PATIENT",
		patientID:   later.patientID,
		studyUID:    later.studyUID,
		seriesUID:   later.studyUID + ".10",
		sopUID:      later.studyUID + ".10.1",
	}
	contentType, body := part10STOWBody(placeholder)
	claimed := call(t, attacker, "tenant-a", http.MethodPost, "/proxy/orthanc/dicom-web/studies", body, contentType)
	require.Equal(t, http.StatusOK, claimed.Code, claimed.Body.String())
	// A study with the same UID arrives without a tenant (C-STORE push): the
	// upload now holds instances it did not store and grants nothing.
	archive.store(later)

	request := httptest.NewRequest(
		http.MethodGet,
		"/proxy/orthanc/dicom-web/studies/"+later.studyUID+"/series/"+later.seriesUID+"?StudyInstanceUID="+decoy.studyUID,
		nil,
	)
	recorder := httptest.NewRecorder()
	attacker.ServeHTTP(recorder, request)
	require.NotContains(t, recorder.Body.String(), later.pixels)
	require.NotContains(t, recorder.Body.String(), later.patientName)
	require.NotContains(t, recorder.Body.String(), decoy.pixels)
	require.NotContains(t, recorder.Body.String(), decoy.patientName)
	require.NotContains(t, recorder.Body.String(), decoy.studyUID)
}
