package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// orthancInstance is an instance as POST /tools/find lists it.
type orthancInstance struct {
	ID            string `json:"ID"`
	ParentSeries  string `json:"ParentSeries"`
	MainDicomTags struct {
		SOPInstanceUID string `json:"SOPInstanceUID"`
	} `json:"MainDicomTags"`
	Metadata struct {
		// Origin is how it was stored: "RestApi" for POST /instances or a
		// modification, "Plugins" for STOW-RS, "DicomProtocol" for a C-STORE
		// (a PACS). Orthanc keeps the first copy, and its origin, when an
		// instance is sent again.
		Origin       string `json:"Origin"`
		ModifiedFrom string `json:"ModifiedFrom"`
	} `json:"Metadata"`
}

// uploadInstances tells an upload's instances from the others in its study.
// An upload owns the instances its own requests stored: those recorded for it,
// if they did not come from a PACS. The Orthanc ID tells apart instances of
// different patients sent under the same UIDs.
type uploadInstances struct {
	uploads        repository.OrthancStudyUploadRepositoryInterface
	owners         StudyOwners
	orthancBaseURL string
	client         *http.Client
}

// uploaded: stored by a user's request (POST /instances, or STOW-RS before
// migration 000026) or modified by api-pacs, not received from a PACS.
func (instance orthancInstance) uploaded() bool {
	return instance.Metadata.Origin == "RestApi" || instance.Metadata.Origin == "Plugins"
}

func (instances *uploadInstances) post(ctx context.Context, path string, body, answer interface{}) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return instances.send(ctx, http.MethodPost, path, "application/json", bytes.NewReader(encoded), int64(len(encoded)), answer)
}

func (instances *uploadInstances) send(ctx context.Context, method, path, contentType string, body io.Reader, size int64, answer interface{}) error {
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(instances.orthancBaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	if body != nil {
		request.ContentLength = size
		request.Header.Set("Content-Type", contentType)
	}
	client := instances.client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return orthancStatusError{path: path, status: response.StatusCode}
	}
	return answerOf(response, answer)
}

// list returns every instance of the study. Orthanc cuts the list short,
// whatever limit is asked for, when its option LimitFindInstances is set (not
// LimitFindResults): that is an error, as one left out may be a PACS's. The
// count has no limit, and is read first since instances may be arriving.
func (instances *uploadInstances) list(ctx context.Context, studyInstanceUID string) ([]orthancInstance, error) {
	query := map[string]interface{}{"Level": "Instance", "Query": map[string]string{"StudyInstanceUID": studyInstanceUID}}
	var held struct {
		Count int `json:"Count"`
	}
	if err := instances.post(ctx, "/tools/count-resources", query, &held); err != nil {
		return nil, err
	}
	query["ResponseContent"] = []string{"MainDicomTags", "Metadata", "Parent"}
	var found []orthancInstance
	if err := instances.post(ctx, "/tools/find", query, &found); err != nil {
		return nil, err
	}
	if len(found) < held.Count {
		return nil, fmt.Errorf("Orthanc lists %d of %d instances of a study", len(found), held.Count) //nolint:staticcheck // a name
	}
	return found, nil
}

func (instances *uploadInstances) delete(ctx context.Context, ids []string) error {
	return instances.post(ctx, "/tools/bulk-delete", map[string]interface{}{"Resources": ids}, nil)
}

// split lists the study and returns the upload's instances, the others, and
// the recorded ones Orthanc no longer holds.
//
// adopt adds those a request stored without recording them (a crash, no
// answer from Orthanc): uploaded instances that can only be this uploader's,
// as nobody else ever uploaded the study.
func (instances *uploadInstances) split(ctx context.Context, upload entity.StudyUpload, adopt bool) (own, others []orthancInstance, gone []string, err error) {
	ids, err := instances.uploads.SelectUploadInstances(ctx, upload.ID, false)
	if err != nil {
		return nil, nil, nil, err
	}
	listed, err := instances.list(ctx, upload.StudyInstanceUID)
	if err != nil {
		return nil, nil, nil, err
	}
	recorded := map[string]bool{}
	for _, id := range ids {
		recorded[id] = true
	}
	// An upload older than the record of instances (migration 000026), and not
	// changed since, has a count only.
	refused := map[string]bool{}
	unrecorded := len(ids) == 0 && upload.InstanceCount > 0 && upload.AcceptedRequests == 0
	uploaded := 0
	for _, instance := range listed {
		if instance.uploaded() {
			uploaded++
		}
	}
	if adopt && !unrecorded {
		if adopt, err = instances.onlyUploader(ctx, upload); err != nil {
			return nil, nil, nil, err
		}
		if adopt { // those of the user's earlier uploads are to be deleted
			if refused, err = instances.refused(ctx, upload.StudyInstanceUID); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	for _, instance := range listed {
		mine := instance.uploaded() && (recorded[instance.ID] || recorded[instance.Metadata.ModifiedFrom])
		switch {
		case unrecorded:
			mine = instance.uploaded() && uploaded <= upload.InstanceCount
		case adopt:
			mine = mine || (instance.uploaded() && instance.Metadata.ModifiedFrom == "" && !refused[instance.ID])
		}
		delete(recorded, instance.ID)
		if mine {
			own = append(own, instance)
		} else {
			others = append(others, instance)
		}
	}
	for id := range recorded {
		gone = append(gone, id)
	}
	return own, others, gone, nil
}

// refused returns the instances refused by any upload of the study.
func (instances *uploadInstances) refused(ctx context.Context, studyInstanceUID string) (map[string]bool, error) {
	private, err := instances.uploads.SelectPrivateUploads(ctx, []string{studyInstanceUID})
	if err != nil {
		return nil, err
	}
	refused := map[string]bool{}
	for _, upload := range private {
		ids, err := instances.uploads.SelectUploadInstances(ctx, upload.ID, true)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			refused[id] = true
		}
	}
	return refused, nil
}

// onlyUploader reports whether nobody but the upload's user ever uploaded the study.
func (instances *uploadInstances) onlyUploader(ctx context.Context, upload entity.StudyUpload) (bool, error) {
	private, err := instances.uploads.SelectPrivateUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(private, func(other entity.StudyUpload) bool {
		return !other.IsBy(upload.TenantID, upload.UploadedByUserID)
	}), nil
}

// deleteRefused deletes the instances stored through the upload after it
// ended, and nothing else, unless a tenant owns the study. It leaves them to a
// later pass while an upload of the study receives instances, which may
// include them.
//
// It holds a lease meanwhile, taken before the owners are read. A retrieve
// records its owner first and looks for a lease next
// (OrthancCommandService.waitForPurge), as for a purge.
func (instances *uploadInstances) deleteRefused(ctx context.Context, upload entity.StudyUpload, at time.Time) error {
	leased, err := instances.uploads.LeaseRefusedDeletion(ctx, upload.ID, at, at.Add(entity.UploadPurgeLease))
	if err != nil || !leased {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, entity.UploadPurgeLimit)
	defer cancel()
	refused, err := instances.uploads.SelectUploadInstances(ctx, upload.ID, true)
	if err != nil {
		return err
	}
	owned, err := instances.owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return err
	}
	if len(owned) == 0 && upload.ClosedReason != entity.UploadClosedPromoted {
		listed, err := instances.list(ctx, upload.StudyInstanceUID)
		if err != nil {
			return err
		}
		var doomed []string
		for _, instance := range listed {
			if slices.Contains(refused, instance.ID) && instance.uploaded() {
				doomed = append(doomed, instance.ID)
			}
		}
		if len(doomed) > 0 {
			if err := instances.delete(ctx, doomed); err != nil {
				return err
			}
			log.Printf("[study-uploads] deleted %d instances stored after upload %s ended", len(doomed), upload.ID)
		}
	}
	return instances.uploads.ForgetRefusedInstances(ctx, upload.ID, refused)
}
