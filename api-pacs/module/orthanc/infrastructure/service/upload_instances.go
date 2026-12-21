package service

import (
	"bytes"
	"context"
	"encoding/json"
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
		// Origin is how it was stored: "Plugins" for STOW-RS, "RestApi" for a
		// modification, "DicomProtocol" for a C-STORE (a PACS). Orthanc keeps
		// the first copy, and its origin, when an instance is sent again.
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

func (instances *uploadInstances) post(ctx context.Context, path string, body, answer interface{}) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(instances.orthancBaseURL, "/")+path, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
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
		_, err = io.Copy(io.Discard, response.Body)
		return err
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

// list returns the instances of the study, with sop only those of that SOP
// Instance UID.
func (instances *uploadInstances) list(ctx context.Context, studyInstanceUID, sop string) ([]orthancInstance, error) {
	query := map[string]string{"StudyInstanceUID": studyInstanceUID}
	if sop != "" {
		query["SOPInstanceUID"] = sop
	}
	var found []orthancInstance
	err := instances.post(ctx, "/tools/find", map[string]interface{}{
		"Level": "Instance", "Query": query, "ResponseContent": []string{"MainDicomTags", "Metadata", "Parent"},
	}, &found)
	return found, err
}

func (instances *uploadInstances) delete(ctx context.Context, ids []string) error {
	return instances.post(ctx, "/tools/bulk-delete", map[string]interface{}{"Resources": ids}, nil)
}

// split lists the study and returns the upload's instances, the others, and
// the recorded ones Orthanc no longer holds.
//
// adopt adds those a request stored without recording them (a crash, no
// answer from Orthanc): instances that arrived through STOW-RS and can only be
// this uploader's, as nobody else ever uploaded the study.
func (instances *uploadInstances) split(ctx context.Context, upload entity.StudyUpload, adopt bool) (own, others []orthancInstance, gone []string, err error) {
	ids, err := instances.uploads.SelectUploadInstances(ctx, upload.ID, false)
	if err != nil {
		return nil, nil, nil, err
	}
	listed, err := instances.list(ctx, upload.StudyInstanceUID, "")
	if err != nil {
		return nil, nil, nil, err
	}
	recorded := map[string]bool{}
	for _, id := range ids {
		recorded[id] = true
	}
	// An upload older than the record of instances (migration 000026), and not
	// changed since, has a count only.
	unrecorded := len(ids) == 0 && upload.InstanceCount > 0 && upload.AcceptedRequests == 0
	uploaded := 0
	for _, instance := range listed {
		if instance.Metadata.Origin == "Plugins" || instance.Metadata.ModifiedFrom != "" {
			uploaded++
		}
	}
	if adopt && !unrecorded {
		if adopt, err = instances.onlyUploader(ctx, upload); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, instance := range listed {
		stowed, modified := instance.Metadata.Origin == "Plugins", instance.Metadata.ModifiedFrom != ""
		mine := (stowed || modified) && (recorded[instance.ID] || recorded[instance.Metadata.ModifiedFrom])
		switch {
		case unrecorded:
			mine = (stowed || modified) && uploaded <= upload.InstanceCount
		case adopt:
			mine = mine || stowed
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

// stored returns the Orthanc IDs of the instances a STOW-RS request stored,
// from the SOP Instance UIDs of its answer. An instance a PACS had stored
// before is not the request's, and a UID held by several instances (different
// patients) does not tell which one is: neither is returned.
func (instances *uploadInstances) stored(ctx context.Context, studyInstanceUID string, sops []string) ([]string, error) {
	if len(sops) == 0 {
		return nil, nil
	}
	only := ""
	if len(sops) == 1 {
		only = sops[0]
	}
	listed, err := instances.list(ctx, studyInstanceUID, only)
	if err != nil {
		return nil, err
	}
	found := map[string][]orthancInstance{}
	for _, instance := range listed {
		found[instance.MainDicomTags.SOPInstanceUID] = append(found[instance.MainDicomTags.SOPInstanceUID], instance)
	}
	var ids []string
	for sop := range found {
		if len(found[sop]) == 1 && found[sop][0].Metadata.Origin == "Plugins" && slices.Contains(sops, sop) {
			ids = append(ids, found[sop][0].ID)
		}
	}
	return ids, nil
}

// deleteRefused deletes the instances stored through the upload after it
// ended, and nothing else: not those of a study a tenant owns now, nor those
// the open upload of the study stored too.
func (instances *uploadInstances) deleteRefused(ctx context.Context, upload entity.StudyUpload) error {
	refused, err := instances.uploads.SelectUploadInstances(ctx, upload.ID, true)
	if err != nil || len(refused) == 0 {
		return err
	}
	open, err := instances.uploads.SelectOpenUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return err
	}
	var kept []string
	for _, other := range open {
		ids, err := instances.uploads.SelectUploadInstances(ctx, other.ID, false)
		if err != nil {
			return err
		}
		kept = append(kept, ids...)
	}
	listed, err := instances.list(ctx, upload.StudyInstanceUID, "")
	if err != nil {
		return err
	}
	var doomed []string
	for _, instance := range listed {
		fromPACS := instance.Metadata.Origin != "Plugins" && instance.Metadata.ModifiedFrom == ""
		if slices.Contains(refused, instance.ID) && !slices.Contains(kept, instance.ID) && !fromPACS {
			doomed = append(doomed, instance.ID)
		}
	}
	owned, err := instances.owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return err
	}
	if len(owned) == 0 && len(doomed) > 0 {
		if err := instances.delete(ctx, doomed); err != nil {
			return err
		}
		log.Printf("[study-uploads] deleted %d instances stored after upload %s ended", len(doomed), upload.ID)
	}
	return instances.uploads.ForgetRefusedInstances(ctx, upload.ID, refused)
}

// StoredSOPInstances reads the SOP Instance UIDs a STOW-RS answer (DICOM JSON)
// lists as stored, whatever its status. It reports false when the answer does
// not tell.
func StoredSOPInstances(answer []byte) ([]string, bool) {
	type uids struct {
		Value []string `json:"Value"`
	}
	var body struct {
		// Referenced SOP Sequence, and in it Referenced SOP Instance UID.
		Stored *struct {
			Value []struct {
				SOPInstanceUID uids `json:"00081155"`
			} `json:"Value"`
		} `json:"00081199"`
	}
	if json.Unmarshal(answer, &body) != nil || body.Stored == nil {
		return nil, false
	}
	var sops []string
	for _, item := range body.Stored.Value {
		if len(item.SOPInstanceUID.Value) != 1 || item.SOPInstanceUID.Value[0] == "" {
			return nil, false
		}
		sops = append(sops, item.SOPInstanceUID.Value[0])
	}
	return sops, true
}
