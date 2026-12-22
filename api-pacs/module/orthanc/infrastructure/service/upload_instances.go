package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// orthancInstance is an instance as POST /tools/find lists it.
type orthancInstance struct {
	ID           string `json:"ID"`
	ParentSeries string `json:"ParentSeries"`
	Metadata     struct {
		// Origin is how it was stored: "Plugins" for STOW-RS, "RestApi" for a
		// modification or POST /instances (a report written back), "DicomProtocol" for a C-STORE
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
	orthancBaseURL string
	client         *http.Client
}

// uploaded: stored by a user's STOW-RS request or modified by api-pacs, not
// received from a PACS.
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
	if answer == nil {
		_, err := io.Copy(io.Discard, response.Body)
		return err
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

// list returns every instance of the study, or those with one of the SOP
// Instance UIDs. Orthanc cuts the list short,
// whatever limit is asked for, when its option LimitFindInstances is set (not
// LimitFindResults): that is an error, as one left out may be a PACS's. The
// count has no limit, and is read first since instances may be arriving.
func (instances *uploadInstances) list(ctx context.Context, studyInstanceUID string, sopInstanceUIDs ...string) ([]orthancInstance, error) {
	filter := map[string]string{"StudyInstanceUID": studyInstanceUID}
	if len(sopInstanceUIDs) > 0 {
		filter["SOPInstanceUID"] = strings.Join(sopInstanceUIDs, `\`)
	}
	query := map[string]interface{}{"Level": "Instance", "Query": filter}
	var held struct {
		Count int `json:"Count"`
	}
	if err := instances.post(ctx, "/tools/count-resources", query, &held); err != nil {
		return nil, err
	}
	query["ResponseContent"] = []string{"Metadata", "Parent"}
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

// named returns the instances the answer to a request of an open upload names
// that STOW-RS stored. Orthanc names one that was there before like a new one,
// but only the upload's own requests can have put it there: a study has one open
// upload at a time, which begins with nothing else in Orthanc, and no request
// outlives its upload (UploadReceivingLease).
func (instances *uploadInstances) named(ctx context.Context, upload entity.StudyUpload, uids []string) ([]string, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	listed, err := instances.list(ctx, upload.StudyInstanceUID, uids...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, instance := range listed {
		if instance.Metadata.Origin == "Plugins" {
			ids = append(ids, instance.ID)
		}
	}
	return ids, nil
}

// split lists the study and returns the upload's instances, the others, and
// the recorded ones Orthanc no longer holds.
//
// adopt adds those of STOW-RS no answer named (a crash, a lost connection),
// when nobody else ever uploaded the study.
func (instances *uploadInstances) split(ctx context.Context, upload entity.StudyUpload, adopt bool) (own, others []orthancInstance, gone []string, err error) {
	ids, err := instances.uploads.SelectUploadInstances(ctx, upload.ID)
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
	// An upload older than the record of instances (migration 000031), and not
	// changed since, has a count only.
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
	}
	for _, instance := range listed {
		mine := instance.uploaded() && (recorded[instance.ID] || recorded[instance.Metadata.ModifiedFrom])
		if unrecorded {
			mine = instance.uploaded() && uploaded <= upload.InstanceCount
		} else if adopt && instance.Metadata.Origin == "Plugins" {
			mine = true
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
