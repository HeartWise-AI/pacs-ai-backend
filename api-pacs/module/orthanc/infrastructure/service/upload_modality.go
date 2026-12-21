package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// UploadEventModalityChanged records a change of the exam type of an upload.
const UploadEventModalityChanged = "study_upload_modality_changed"

// UploadModalities are the exam types an uploaded study may be given.
var UploadModalities = map[string]bool{"DX": true, "CR": true, "US": true, "XA": true, "OT": true}

// Errors of UploadModality.ChangeModality.
var (
	// ErrUploadModalityInvalid: the exam type is not one of UploadModalities.
	ErrUploadModalityInvalid = errors.New("invalid exam type")
	// ErrUploadNotFound: no readable upload of the study the caller may change.
	ErrUploadNotFound = errors.New("upload not found")
	// ErrUploadNotChangeable: a tenant owns the study, it holds instances the
	// upload did not store, or the upload is still receiving instances.
	ErrUploadNotChangeable = errors.New("upload cannot be changed")
)

// UploadModality changes the exam type (Modality) of every instance of an
// uploaded study in Orthanc. The study keeps its StudyInstanceUID, so its
// upload record, links and expiry stay; its series and instances get new UIDs
// (Orthanc's OverwriteInstances is off) and the originals are deleted.
type UploadModality struct {
	Uploads        repository.OrthancStudyUploadRepositoryInterface
	Owners         StudyOwners
	OrthancBaseURL string
	Client         *http.Client
	Audit          UploadAuditLogger
}

func (changer *UploadModality) orthanc() *UploadRetention {
	client := changer.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	return &UploadRetention{OrthancBaseURL: changer.OrthancBaseURL, Client: client}
}

// ChangeModality sets the exam type of the caller's uploaded study (any
// upload of the tenant with viewAll).
func (changer *UploadModality) ChangeModality(ctx context.Context, tenantID, userID string, viewAll bool, studyInstanceUID, modality string) (failure error) {
	modality = strings.ToUpper(strings.TrimSpace(modality))
	if !UploadModalities[modality] {
		return ErrUploadModalityInvalid
	}
	studyInstanceUID = strings.TrimSpace(studyInstanceUID)
	if studyInstanceUID == "" {
		return ErrUploadNotFound
	}
	uploads, err := changer.Uploads.SelectOpenUploads(ctx, []string{studyInstanceUID})
	if err != nil {
		return err
	}
	var upload *entity.StudyUpload
	for i := range uploads {
		candidate := uploads[i]
		if candidate.TenantID == tenantID && candidate.Readable() && (viewAll || candidate.IsBy(tenantID, userID)) {
			upload = &candidate
			break
		}
	}
	if upload == nil {
		return ErrUploadNotFound
	}
	if upload.Status != entity.UploadLive {
		return ErrUploadNotChangeable // what it stored is not known yet
	}
	owned, err := changer.Owners.SelectOwnedStudies(ctx, []string{studyInstanceUID})
	if err != nil {
		return err
	}
	if len(owned) > 0 {
		return ErrUploadNotChangeable
	}

	orthanc := changer.orthanc()
	studies, total, err := orthanc.countStudy(ctx, studyInstanceUID)
	if err != nil {
		return err
	}
	if len(studies) == 0 {
		return ErrUploadNotFound
	}
	if total > upload.InstanceCount {
		return ErrUploadNotChangeable
	}
	// Orthanc stores the changed instances as new ones: the retention job must
	// not purge the study meanwhile.
	accepted, err := changer.Uploads.TransitionUpload(ctx, entity.ChangeUpload(upload.ID, time.Now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return ErrUploadNotFound // expired, closed, or changing
	}
	if err != nil {
		return err
	}
	modifyErr := errors.New("the exam type change did not finish")
	defer func() { // on a panic too: the upload must not stay open
		endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		requests := &UploadRequests{Uploads: changer.Uploads, Owners: changer.Owners}
		_, err := requests.End(endCtx, accepted, answeredByOrthanc(modifyErr), func(ctx context.Context) (int, error) {
			_, count, err := orthanc.countStudy(ctx, studyInstanceUID)
			return count, err
		})
		if errors.Is(err, ErrUploadRefused) && failure == nil {
			failure = ErrUploadNotFound // it ended meanwhile
		}
		if err != nil {
			log.Printf("[study-uploads] cannot settle upload %s after an exam type change: %v", upload.ID, err)
		}
	}()
	modifyCtx, cancel := context.WithTimeout(ctx, entity.UploadRequestLimit)
	defer cancel()
	for _, id := range studies {
		if modifyErr = changer.modify(modifyCtx, orthanc, id, modality); modifyErr != nil {
			return modifyErr
		}
	}
	if changer.Audit != nil {
		changer.Audit.LogUpload(ctx, UploadAuditEvent{
			Event:          UploadEventModalityChanged,
			TenantID:       upload.TenantID,
			UserID:         userID,
			UploadID:       upload.ID,
			StudyHash:      StudyUIDHash(studyInstanceUID),
			StudyPseudonym: StudyPseudonym(upload.TenantID, studyInstanceUID),
			InstanceCount:  total,
			Reason:         "modality " + modality,
		})
	}
	return nil
}

// answeredByOrthanc reports whether Orthanc itself ended a synchronous call,
// so that it stores nothing more for it. A gateway answers 502 to 504 for it.
func answeredByOrthanc(err error) bool {
	var status orthancStatusError
	return err == nil || (errors.As(err, &status) && (status.status < http.StatusBadGateway || status.status > http.StatusGatewayTimeout))
}

func (changer *UploadModality) modify(ctx context.Context, orthanc *UploadRetention, orthancID, modality string) error {
	body, err := json.Marshal(map[string]interface{}{
		"Replace":     map[string]string{"Modality": modality},
		"Keep":        []string{"StudyInstanceUID"},
		"Force":       true,
		"KeepSource":  false,
		"Synchronous": true,
	})
	if err != nil {
		return err
	}
	path := "/studies/" + url.PathEscape(orthancID) + "/modify"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, orthanc.endpoint(path), strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := orthanc.client().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusOK {
		return orthancStatusError{path: "/studies/{id}/modify", status: response.StatusCode}
	}
	return nil
}
