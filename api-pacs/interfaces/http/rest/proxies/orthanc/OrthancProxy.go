package orthanc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	dicomUtils "api-pacs/internal/dicom"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
	userTypes "api-pacs/module/user/infrastructure/service/types"
)

// stowHeaderMaxBytes bounds what a STOW-RS request without a study is read
// ahead to find the Study Instance UID of its first instance.
const stowHeaderMaxBytes = 16 * 1024 * 1024

// OrthancProxy serves the DICOMweb API of the Orthanc that all tenants share.
// A tenant only reaches its studies (TenantStudies): the ones it retrieved, or
// that its ingestion records or the install's default tenant assign to it,
// plus the studies the signed-in user uploaded (see
// UploadAwareTenantStudies). Without TenantStudies no study is reachable.
type OrthancProxy struct {
	TenantStudies repository.OrthancTenantStudyRepositoryInterface
	// Uploads records the studies users store with STOW-RS. Without it every
	// STOW-RS request is refused.
	Uploads repository.OrthancStudyUploadRepositoryInterface
	// UploaderNames resolves the name recorded with an upload (optional).
	UploaderNames UploaderNameResolver
	// Audit records each upload without patient identifiers (optional).
	Audit orthancService.UploadAuditLogger
	// Now returns the current time (tests); time.Now when nil.
	Now func() time.Time
}

// UploaderNameResolver returns a tenant user's display name.
type UploaderNameResolver interface {
	GetTenantUserByID(ctx context.Context, tenantID, id string) (userTypes.GetTenantUser, error)
}

// dicomWebPath is a DICOMweb path under /studies, /series or /instances.
// Every segment has been checked, and studyInstanceUID is set for the paths
// under /studies/{StudyInstanceUID}.
type dicomWebPath struct {
	segments         []string
	studyInstanceUID string
}

func parseDICOMWebPath(path string) (dicomWebPath, bool) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for _, segment := range segments {
		if !validPathSegment(segment) {
			return dicomWebPath{}, false
		}
	}
	switch {
	case len(segments) == 1 && (segments[0] == "studies" || segments[0] == "series" || segments[0] == "instances"):
		return dicomWebPath{segments: segments}, true
	case len(segments) >= 2 && segments[0] == "studies" && inputlimits.ValidDICOMUID(segments[1]):
		return dicomWebPath{segments: segments, studyInstanceUID: segments[1]}, true
	default:
		return dicomWebPath{}, false
	}
}

// validPathSegment accepts UIDs, keywords, frame lists and bulk data tags:
// letters, digits, dots and commas, and not only dots.
func validPathSegment(segment string) bool {
	if strings.Trim(segment, ".") == "" {
		return false
	}
	for _, character := range segment {
		switch {
		case character >= '0' && character <= '9',
			character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character == '.', character == ',':
		default:
			return false
		}
	}
	return true
}

// isQIDO reports whether the path is a QIDO-RS search: all studies, series or
// instances, the series of a study, or the instances of a series.
func (path dicomWebPath) isQIDO() bool {
	segments := path.segments
	return len(segments) == 1 ||
		(len(segments) == 3 && segments[2] == "series") ||
		(len(segments) == 5 && segments[2] == "series" && segments[4] == "instances")
}

func (path dicomWebPath) String() string {
	return "/" + strings.Join(path.segments, "/")
}

// DICOMWebProxy is the proxy for the DICOM web
func (proxy *OrthancProxy) DICOMWebProxy() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// construct the target container URL
		target := fmt.Sprintf("%s/dicom-web", os.Getenv("ORTHANC_BASE_URL"))
		targetURL, err := url.Parse(target)
		if err != nil {
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusInternalServerError,
				Success:   false,
				Message:   "Invalid target orthanc URL.",
				ErrorCode: apiError.ServerError,
			}

			response.JSON(w)
			return
		}

		tenantID := r.Context().Value(iamTypes.TenantIDCtx).(string)

		path, ok := parseDICOMWebPath(strings.TrimPrefix(r.URL.Path, "/proxy/orthanc/dicom-web"))
		if !ok {
			writeNotFound(w)
			return
		}

		switch {
		case r.Method == http.MethodGet && path.isQIDO():
			proxy.serveQIDO(w, r, targetURL, tenantID, path)
		case r.Method == http.MethodGet && path.studyInstanceUID != "":
			if !proxy.tenantRetrievedStudy(w, r, tenantID, path.studyInstanceUID) {
				return
			}
			forward(w, r, targetURL, path)
		case r.Method == http.MethodPost && path.segments[0] == "studies" && len(path.segments) <= 2:
			proxy.serveSTOW(w, r, targetURL, tenantID, path)
		default:
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusMethodNotAllowed,
				Success:   false,
				Message:   "Method not allowed.",
				ErrorCode: apiError.InvalidRequestPayload,
			}

			response.JSON(w)
		}
	}
}

// forward sends the request to Orthanc at the checked path.
func forward(w http.ResponseWriter, r *http.Request, targetURL *url.URL, path dicomWebPath) {
	reverseProxy := httputil.NewSingleHostReverseProxy(targetURL)

	r.URL.Path = path.String()
	r.URL.RawPath = ""
	r.URL.Host = targetURL.Host
	r.URL.Scheme = targetURL.Scheme
	r.Header.Set("X-Forwarded-Host", r.Host)
	r.Header.Set("X-Forwarded-For", r.RemoteAddr)
	r.Host = targetURL.Host

	reverseProxy.ServeHTTP(w, r)
}

// tenantRetrievedStudy answers 404 and returns false unless the tenant
// retrieved the study.
func (proxy *OrthancProxy) tenantRetrievedStudy(w http.ResponseWriter, r *http.Request, tenantID, studyInstanceUID string) bool {
	retrieved, err := proxy.retrievedStudies(r, tenantID, []string{studyInstanceUID})
	if err != nil {
		writeServerError(w)
		return false
	}
	if _, ok := retrieved[studyInstanceUID]; !ok {
		writeNotFound(w)
		return false
	}
	return true
}

func (proxy *OrthancProxy) retrievedStudies(r *http.Request, tenantID string, studyInstanceUIDs []string) (map[string]struct{}, error) {
	retrieved := map[string]struct{}{}
	if proxy.TenantStudies == nil || len(studyInstanceUIDs) == 0 {
		return retrieved, nil
	}
	studies, err := proxy.TenantStudies.SelectTenantStudies(r.Context(), tenantID, studyInstanceUIDs)
	if err != nil {
		log.Printf("[dicom-web] cannot list the studies of tenant %s: %v", tenantID, err)
		return nil, err
	}
	for _, study := range studies {
		retrieved[study] = struct{}{}
	}
	return retrieved, nil
}

// qidoChunk is the page size the proxy asks Orthanc for while it filters a
// search across the whole store. It stays under Orthanc's LimitFindResults
// (200 on MHI), which would otherwise cut a search short.
const qidoChunk = 100

// qidoDefaultMax bounds the answer of a filtered search that sets no limit.
const qidoDefaultMax = 1000

// qidoClient bounds each page asked of Orthanc.
var qidoClient = &http.Client{Timeout: 2 * time.Minute}

// qidoMaxScanned bounds how many results of other tenants' studies one search
// may skip over.
const qidoMaxScanned = 100000

// ownership returns the repository's install-wide answers, or nil.
func (proxy *OrthancProxy) ownership() repository.OrthancTenantStudyOwnershipInterface {
	ownership, _ := proxy.TenantStudies.(repository.OrthancTenantStudyOwnershipInterface)
	return ownership
}

// seesEveryStudy reports whether every study of the shared Orthanc is the
// tenant's (the default tenant of a single-tenant install).
func (proxy *OrthancProxy) seesEveryStudy(r *http.Request, tenantID string) bool {
	ownership := proxy.ownership()
	if ownership == nil {
		return false
	}
	every, err := ownership.SeesEveryStudy(r.Context(), tenantID)
	if err != nil {
		log.Printf("[dicom-web] cannot check the owners of the shared Orthanc: %v", err)
		return false
	}
	return every
}

// serveQIDO runs the search in Orthanc and answers only the results of the
// tenant's studies. A search under /studies/{StudyInstanceUID} only matches
// that study, which was checked. A search across the store is sent as is when
// every study is the tenant's; otherwise it is run in pages of qidoChunk and
// limit and offset are applied here, after other studies' results are removed.
func (proxy *OrthancProxy) serveQIDO(w http.ResponseWriter, r *http.Request, targetURL *url.URL, tenantID string, path dicomWebPath) {
	if path.studyInstanceUID != "" {
		if !proxy.tenantRetrievedStudy(w, r, tenantID, path.studyInstanceUID) {
			return
		}
		forward(w, r, targetURL, path)
		return
	}

	query := r.URL.Query()
	limit, limitErr := qidoBound(query.Get("limit"))
	offset, offsetErr := qidoBound(query.Get("offset"))
	if limitErr != nil || offsetErr != nil {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusBadRequest,
			Success:   false,
			Message:   "Invalid limit or offset.",
			ErrorCode: apiError.InvalidRequestPayload,
		}

		response.JSON(w)
		return
	}
	if proxy.seesEveryStudy(r, tenantID) {
		forward(w, r, targetURL, path)
		return
	}
	query.Del("limit")
	query.Del("offset")
	if limit == 0 || limit > qidoDefaultMax {
		limit = qidoDefaultMax
	}

	visible := make([]json.RawMessage, 0)
	want := offset + limit
	scanned := 0
	for upstreamOffset := 0; scanned < qidoMaxScanned; upstreamOffset += qidoChunk {
		query.Set("limit", strconv.Itoa(qidoChunk))
		query.Set("offset", strconv.Itoa(upstreamOffset))
		results, status, err := qidoPage(r, targetURL, path, query)
		if err != nil {
			log.Println("[dicom-web] QIDO-RS request failed:", err)
			writeServerError(w)
			return
		}
		if status != http.StatusOK && status != http.StatusNoContent {
			w.Header().Set("Content-Type", "application/dicom+json")
			w.WriteHeader(status)
			return
		}
		scanned += len(results)

		studyOf := make([]string, len(results))
		var studies []string
		seen := map[string]struct{}{}
		for index, result := range results {
			study := resultStudyInstanceUID(result)
			studyOf[index] = study
			if _, duplicate := seen[study]; study != "" && !duplicate {
				seen[study] = struct{}{}
				studies = append(studies, study)
			}
		}
		retrieved, err := proxy.retrievedStudies(r, tenantID, studies)
		if err != nil {
			writeServerError(w)
			return
		}
		for index, result := range results {
			if _, ok := retrieved[studyOf[index]]; ok && len(visible) < want {
				visible = append(visible, result)
			}
		}
		if len(results) < qidoChunk || len(visible) >= want {
			break
		}
	}

	if offset >= len(visible) {
		visible = visible[:0]
	} else {
		visible = visible[offset:]
	}
	if limit < len(visible) {
		visible = visible[:limit]
	}

	w.Header().Set("Content-Type", "application/dicom+json")
	w.WriteHeader(http.StatusOK)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(visible)
}

// qidoPage runs one page of a QIDO-RS search in Orthanc.
func qidoPage(r *http.Request, targetURL *url.URL, path dicomWebPath, query url.Values) ([]json.RawMessage, int, error) {
	upstreamURL := *targetURL
	upstreamURL.Path = strings.TrimSuffix(targetURL.Path, "/") + path.String()
	upstreamURL.RawPath = ""
	upstreamURL.RawQuery = query.Encode()

	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	upstream.Header = r.Header.Clone()
	upstream.Header.Del("Authorization")
	upstream.Header.Set("Accept", "application/dicom+json")
	upstream.Header.Del("Accept-Encoding")
	upstream.Header.Set("X-Forwarded-Host", r.Host)
	upstream.Header.Set("X-Forwarded-For", r.RemoteAddr)

	resp, err := qidoClient.Do(upstream)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, resp.StatusCode, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, resp.StatusCode, nil
	}
	var results []json.RawMessage
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, resp.StatusCode, nil
	}
	if err := json.Unmarshal(body, &results); err != nil {
		return nil, 0, fmt.Errorf("cannot decode QIDO-RS answer: %w", err)
	}
	return results, resp.StatusCode, nil
}

func qidoBound(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	bound, err := strconv.ParseUint(value, 10, 31)
	return int(bound), err
}

// resultStudyInstanceUID returns the Study Instance UID (0020000D) of a
// QIDO-RS result in DICOM JSON, or "" when it has none.
func resultStudyInstanceUID(result json.RawMessage) string {
	var attributes map[string]json.RawMessage
	if err := json.Unmarshal(result, &attributes); err != nil {
		return ""
	}
	var study struct {
		Value []string `json:"Value"`
	}
	if err := json.Unmarshal(attributes["0020000D"], &study); err != nil || len(study.Value) != 1 {
		return ""
	}
	return study.Value[0]
}

// serveSTOW stores DICOM instances. The request is always sent to
// /studies/{StudyInstanceUID}, where Orthanc refuses, without storing them,
// the instances of any other study; a request without a study is sent to the
// study of its first instance.
//
// Into a study the caller's tenant owns (a retrieved hospital study, where
// OHIF saves SR or SEG objects) the request is forwarded as before uploads
// existed: no studies.upload needed, no upload record, no ownership change.
//
// Anything else is an upload and needs studies.upload. Only a new study, or
// the caller's own upload in progress, is accepted: any other study already
// in PACS-AI (in Orthanc, owned by another tenant, or uploaded by someone
// else) answers 409, so nobody reaches an existing study by uploading into
// it. The upload is recorded (tenant_study_uploads) before the instances are
// forwarded, which keeps the new study private to its uploader from its first
// instance on; it never makes the study the tenant's.
func (proxy *OrthancProxy) serveSTOW(w http.ResponseWriter, r *http.Request, targetURL *url.URL, tenantID string, path dicomWebPath) {
	study := path.studyInstanceUID
	if study == "" {
		var err error
		study, err = firstSTOWInstanceStudy(r)
		if err != nil || !inputlimits.ValidDICOMUID(study) {
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusBadRequest,
				Success:   false,
				Message:   "Cannot read the study of the first DICOM instance.",
				ErrorCode: apiError.DICOMParseError,
			}

			response.JSON(w)
			return
		}
	}
	target := dicomWebPath{segments: []string{"studies", study}, studyInstanceUID: study}

	owned, err := proxy.tenantOwnsStudy(r, tenantID, study)
	if err != nil {
		writeServerError(w)
		return
	}
	if owned {
		forward(w, r, targetURL, target)
		return
	}

	access, err := accessctx.Get(r.Context())
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusServiceUnavailable,
			Success:   false,
			Message:   "Access verification is temporarily unavailable.",
			ErrorCode: apiError.AccessUnavailable,
		}
		response.JSON(w)
		return
	}
	if !access.Has(accessEntity.PermStudiesUpload) {
		response := viewmodels.HTTPResponseVM{
			Status:    http.StatusForbidden,
			Success:   false,
			Message:   "You do not have permission to upload studies",
			ErrorCode: apiError.ForbiddenAccess,
		}
		response.JSON(w)
		return
	}
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	if proxy.Uploads == nil || userID == "" {
		writeServerError(w)
		return
	}

	upload, ok := proxy.claimUpload(w, r, targetURL, tenantID, userID, study)
	if !ok {
		return
	}
	recorder := &statusRecorder{ResponseWriter: w}
	forward(recorder, r, targetURL, target)
	proxy.recordUpload(r.Context(), targetURL, upload, recorder.status)
}

// tenantOwnsStudy reports whether the caller's tenant owns the study in
// orthanc_tenant_studies (a retrieve, ingestion records, the ownership sync).
// An unowned study the default tenant merely reads, or an upload, is not owned.
func (proxy *OrthancProxy) tenantOwnsStudy(r *http.Request, tenantID, study string) (bool, error) {
	ownership := proxy.ownership()
	if ownership == nil {
		return false, nil
	}
	ownedByAny, err := ownership.SelectOwnedStudies(r.Context(), []string{study})
	if err != nil || len(ownedByAny) == 0 {
		return false, err
	}
	// The study has an owner, so the tenant reads it only as one of its owners
	// (the default tenant's rule and uploads cover unowned studies only).
	readable, err := ownership.SelectTenantStudies(r.Context(), tenantID, []string{study})
	if err != nil {
		return false, err
	}
	for _, uid := range readable {
		if uid == study {
			return true, nil
		}
	}
	return false, nil
}

// claimUpload answers 409 unless the study is new or the caller's own upload,
// and returns the caller's live upload of the study.
func (proxy *OrthancProxy) claimUpload(w http.ResponseWriter, r *http.Request, targetURL *url.URL, tenantID, userID, study string) (entity.StudyUpload, bool) {
	ctx := r.Context()
	ownership := proxy.ownership()
	if ownership == nil {
		writeServerError(w)
		return entity.StudyUpload{}, false
	}
	owned, err := ownership.SelectOwnedStudies(ctx, []string{study})
	if err != nil {
		writeServerError(w)
		return entity.StudyUpload{}, false
	}
	if len(owned) > 0 {
		writeStudyExists(w)
		return entity.StudyUpload{}, false
	}
	live, err := proxy.Uploads.SelectLiveUploads(ctx, []string{study})
	if err != nil {
		writeServerError(w)
		return entity.StudyUpload{}, false
	}
	now := time.Now()
	if proxy.Now != nil {
		now = proxy.Now()
	}
	var abandoned []entity.StudyUpload
	for _, upload := range live {
		switch {
		case upload.IsBy(tenantID, userID):
			return upload, true // the caller continues their upload
		case upload.Abandoned(now):
			abandoned = append(abandoned, upload)
		default:
			writeStudyExists(w)
			return entity.StudyUpload{}, false
		}
	}

	_, exists, err := orthancService.CountStudyInstances(ctx, qidoClient, targetURL.String(), study)
	if err != nil {
		log.Println("[dicom-web] cannot check whether an uploaded study exists:", err)
		writeServerError(w)
		return entity.StudyUpload{}, false
	}
	if exists {
		writeStudyExists(w)
		return entity.StudyUpload{}, false
	}
	// Someone else's first upload stored nothing over an hour ago and the
	// study is not in Orthanc: close it so it does not hold the study UID.
	for _, upload := range abandoned {
		if err := proxy.Uploads.MarkUploadDeleted(ctx, upload.ID, now); err != nil {
			writeServerError(w)
			return entity.StudyUpload{}, false
		}
		if proxy.Audit != nil {
			proxy.Audit.LogUpload(ctx, orthancService.UploadAuditEvent{
				Event:          orthancService.UploadEventAbandoned,
				TenantID:       upload.TenantID,
				UserID:         upload.UploadedByUserID,
				UploadID:       upload.ID,
				StudyHash:      orthancService.StudyUIDHash(upload.StudyInstanceUID),
				StudyPseudonym: orthancService.StudyPseudonym(upload.TenantID, upload.StudyInstanceUID),
			})
		}
	}

	claimed, _, err := proxy.Uploads.ClaimUpload(ctx, entity.StudyUpload{
		TenantID:         tenantID,
		StudyInstanceUID: study,
		UploadedByUserID: userID,
		UploadedByName:   proxy.uploaderName(ctx, tenantID, userID),
		UploadedAt:       now,
		ExpiresAt:        now.Add(entity.UploadRetention()),
	})
	if err != nil {
		writeServerError(w)
		return entity.StudyUpload{}, false
	}
	if !claimed.IsBy(tenantID, userID) {
		writeStudyExists(w) // someone else started uploading it meanwhile
		return entity.StudyUpload{}, false
	}
	return claimed, true
}

func (proxy *OrthancProxy) uploaderName(ctx context.Context, tenantID, userID string) string {
	if proxy.UploaderNames == nil {
		return ""
	}
	user, err := proxy.UploaderNames.GetTenantUserByID(ctx, tenantID, userID)
	if err != nil {
		log.Printf("[dicom-web] cannot read the name of uploader %s: %v", userID, err)
		return ""
	}
	return user.Name
}

// recordUpload stores the number of instances the study now holds and
// audits what the request added. A claim that stored nothing is kept (with
// no instances): another request of the same upload may be in flight, and
// the retention job closes it.
func (proxy *OrthancProxy) recordUpload(requestCtx context.Context, targetURL *url.URL, upload entity.StudyUpload, status int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 2*time.Minute)
	defer cancel()
	count, _, err := orthancService.CountStudyInstances(ctx, qidoClient, targetURL.String(), upload.StudyInstanceUID)
	if err != nil {
		log.Printf("[dicom-web] cannot count the instances of upload %s: %v", upload.ID, err)
		return
	}
	if count != upload.InstanceCount {
		if err := proxy.Uploads.UpdateInstanceCount(ctx, upload.ID, count); err != nil {
			return
		}
	}
	if proxy.Audit != nil && (count != upload.InstanceCount || status < http.StatusBadRequest) {
		proxy.Audit.LogUpload(ctx, orthancService.UploadAuditEvent{
			Event:          orthancService.UploadEventStored,
			TenantID:       upload.TenantID,
			UserID:         upload.UploadedByUserID,
			UploadID:       upload.ID,
			StudyHash:      orthancService.StudyUIDHash(upload.StudyInstanceUID),
			StudyPseudonym: orthancService.StudyPseudonym(upload.TenantID, upload.StudyInstanceUID),
			InstanceCount:  count,
			InstancesAdded: count - upload.InstanceCount,
			Reason:         "status " + strconv.Itoa(status),
		})
	}
}

// statusRecorder remembers the status Orthanc answered a STOW-RS request with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	if recorder.status == 0 {
		recorder.status = status
	}
	recorder.ResponseWriter.WriteHeader(status)
}

func (recorder *statusRecorder) Write(body []byte) (int, error) {
	if recorder.status == 0 {
		recorder.status = http.StatusOK
	}
	return recorder.ResponseWriter.Write(body)
}

func (recorder *statusRecorder) Flush() {
	if flusher, ok := recorder.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writeStudyExists(w http.ResponseWriter) {
	response := viewmodels.HTTPResponseVM{
		Status:    http.StatusConflict,
		Success:   false,
		Message:   "This study already exists in PACS-AI",
		ErrorCode: apiError.StudyAlreadyExists,
	}
	response.JSON(w)
}

// firstSTOWInstanceStudy reads the Study Instance UID of the first instance of
// a STOW-RS request. What it reads is put back in front of the body, which is
// then forwarded unchanged.
func firstSTOWInstanceStudy(r *http.Request) (string, error) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return "", err
	}
	if mediaType != "multipart/related" || params["boundary"] == "" {
		return "", fmt.Errorf("unexpected STOW-RS content type %q", mediaType)
	}

	var head bytes.Buffer
	body := r.Body
	reader := multipart.NewReader(io.TeeReader(io.LimitReader(body, stowHeaderMaxBytes), &head), params["boundary"])
	defer func() {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(head.Bytes()), body), body}
	}()

	part, err := reader.NextPart()
	if err != nil {
		return "", err
	}
	uids, err := dicomUtils.ReadPart10UIDs(part)
	if err != nil {
		return "", err
	}
	return uids.StudyInstanceUID, nil
}

func writeNotFound(w http.ResponseWriter) {
	response := viewmodels.HTTPResponseVM{
		Status:    http.StatusNotFound,
		Success:   false,
		Message:   "Not found.",
		ErrorCode: apiError.MissingRecord,
	}
	response.JSON(w)
}

func writeServerError(w http.ResponseWriter) {
	response := viewmodels.HTTPResponseVM{
		Status:    http.StatusInternalServerError,
		Success:   false,
		Message:   "Server error.",
		ErrorCode: apiError.ServerError,
	}
	response.JSON(w)
}
