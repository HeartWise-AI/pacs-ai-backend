package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"slices"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dicomUtils "api-pacs/internal/dicom"
	"api-pacs/module/orthanc/domain/entity"
)

// Failure reasons of a STOW-RS answer (PS3.4 GG.4.2, PS3.7 annex C).
const (
	StoreFailedProcessing = 0x0110
	StoreFailedDuplicate  = 0x0111
)

// ErrUploadBody: the request's body is not what its Content-Type says, or
// broke off.
var ErrUploadBody = errors.New("unreadable STOW-RS body")

// ErrOrthancUnanswered: Orthanc did not say whether it stored an instance.
var ErrOrthancUnanswered = errors.New("no answer from Orthanc")

// uploadPartInMemory is how much of an instance is held in memory; a larger
// one goes through an unlinked temporary file.
const uploadPartInMemory = 32 << 20

// UploadedInstance is an instance of a STOW-RS request; Failure is why it was
// not stored, 0 when it was.
type UploadedInstance struct {
	SOPClassUID, SOPInstanceUID, SeriesInstanceUID string
	Failure                                        int
}

// UploadResult is what a STOW-RS request did.
type UploadResult struct {
	Instances []UploadedInstance
	// Unreadable: a part was not a DICOM file Orthanc can store.
	Unreadable bool
	// Stored are the Orthanc IDs of the instances the request added, all of
	// them when Certain.
	Stored  []string
	Certain bool
}

// Store sends the instances of an accepted STOW-RS request to Orthanc one by
// one with POST /instances. Unlike Orthanc's own STOW-RS, whose answer lists
// an instance that was there as stored, it tells who stored each one, even
// when several requests send it at once. result is up to date at any time, a
// panic included; hand it to End.
func (requests *UploadRequests) Store(ctx context.Context, accepted entity.StudyUpload, body *multipart.Reader, result *UploadResult) error {
	result.Certain = true
	seen := &storeCache{studies: map[string]bool{}}
	for {
		part, err := body.NextRawPart()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUploadBody, err)
		}
		if contentType := part.Header.Get("Content-Type"); contentType != "" {
			if mediaType, _, err := mime.ParseMediaType(contentType); err != nil || mediaType != "application/dicom" {
				continue // as Orthanc does
			}
		}
		if err := requests.storePart(ctx, accepted, part, seen, result); err != nil {
			return err
		}
	}
}

// storeCache keeps what one request need not ask twice.
type storeCache struct {
	// studies tells, by Orthanc ID, whether it is the upload's study.
	studies map[string]bool
	// recorded are the upload's instances when the request first met one.
	recorded []string
}

func (requests *UploadRequests) storePart(ctx context.Context, accepted entity.StudyUpload, part io.Reader, seen *storeCache, result *UploadResult) error {
	file, size, err := spool(part)
	if err != nil {
		return err
	}
	defer file.Close()
	// Orthanc takes a body that starts like a ZIP archive for one, with
	// instances of any study in it.
	magic := make([]byte, 2)
	_, _ = io.ReadFull(file, magic)
	uids, parseErr := dicomUtils.ReadPart10UIDs(io.MultiReader(bytes.NewReader(magic), file))
	if parseErr != nil || uids.SOPInstanceUID == "" || string(magic) == "PK" {
		result.Unreadable = true
		return nil
	}
	instance := UploadedInstance{SOPClassUID: uids.SOPClassUID, SOPInstanceUID: uids.SOPInstanceUID, SeriesInstanceUID: uids.SeriesInstanceUID}
	if uids.StudyInstanceUID != accepted.StudyInstanceUID {
		instance.Failure = StoreFailedProcessing
		result.Instances = append(result.Instances, instance)
		return nil
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // past UploadRequestLimit nothing more may be stored
	}

	result.Certain = false
	answer, err := requests.instances().create(ctx, file, size)
	if err != nil && !answeredByOrthanc(err) {
		return fmt.Errorf("%w: %w", ErrOrthancUnanswered, err)
	}
	result.Certain = true
	switch {
	case err != nil:
		result.Unreadable = true
		return nil
	case answer.Status == orthancAPITypes.UploadDICOMStatusSuccess:
		result.Stored = append(result.Stored, answer.ID)
		if !seen.studies[answer.ParentStudy] {
			same, err := requests.instances().isStudy(ctx, answer.ParentStudy, accepted.StudyInstanceUID)
			if err != nil {
				return err
			}
			seen.studies[answer.ParentStudy] = same
		}
		if !seen.studies[answer.ParentStudy] { // Orthanc read the file differently
			log.Printf("[study-uploads] an instance sent to upload %s went to another study, deleted", accepted.ID)
			if err := requests.instances().delete(ctx, []string{answer.ID}); err != nil {
				return err
			}
			result.Stored = result.Stored[:len(result.Stored)-1]
			instance.Failure = StoreFailedProcessing
		}
	case answer.Status == orthancAPITypes.UploadDICOMStatusAlreadyStored:
		mine := slices.Contains(result.Stored, answer.ID)
		if !mine {
			if seen.recorded == nil {
				if seen.recorded, err = requests.Uploads.SelectUploadInstances(ctx, accepted.ID, false); err != nil {
					return err
				}
			}
			mine = slices.Contains(seen.recorded, answer.ID)
		}
		if !mine {
			if mine, err = requests.adopt(ctx, accepted, answer.ID); err != nil {
				return err
			}
		}
		if !mine {
			instance.Failure = StoreFailedDuplicate
		}
	default: // out of space, filtered out
		instance.Failure = StoreFailedProcessing
	}
	result.Instances = append(result.Instances, instance)
	return nil
}

// adopt records an instance that was in Orthanc and is not recorded (an
// earlier request got no answer), if it can only be this uploader's, and
// reports whether it did.
func (requests *UploadRequests) adopt(ctx context.Context, accepted entity.StudyUpload, id string) (bool, error) {
	only, err := requests.instances().onlyUploader(ctx, accepted)
	if err != nil || !only {
		return false, err
	}
	listed, err := requests.instances().list(ctx, accepted.StudyInstanceUID)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(listed, func(instance orthancInstance) bool { return instance.ID == id && instance.uploaded() }) {
		return false, nil
	}
	_, err = requests.Uploads.TransitionUpload(ctx, entity.FindInstances(accepted, []string{id}, nil, requests.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Another upload may have refused it: then it is about to be deleted.
	recorded, err := requests.Uploads.SelectUploadInstances(ctx, accepted.ID, false)
	return err == nil && slices.Contains(recorded, id), err
}

type createdInstance struct {
	ID          string                            `json:"ID"`
	ParentStudy string                            `json:"ParentStudy"`
	Status      orthancAPITypes.UploadDICOMStatus `json:"Status"`
}

// create stores one DICOM file.
func (instances *uploadInstances) create(ctx context.Context, file io.Reader, size int64) (createdInstance, error) {
	var created createdInstance
	err := instances.send(ctx, http.MethodPost, "/instances", "application/dicom", file, size, &created)
	if err == nil && (created.ID == "" || created.Status == "") {
		err = errors.New("unexpected answer to POST /instances")
	}
	return created, err
}

// isStudy reports whether the Orthanc study has the Study Instance UID.
func (instances *uploadInstances) isStudy(ctx context.Context, id, studyInstanceUID string) (bool, error) {
	var study struct {
		MainDicomTags struct {
			StudyInstanceUID string `json:"StudyInstanceUID"`
		} `json:"MainDicomTags"`
	}
	err := instances.send(ctx, http.MethodGet, "/studies/"+id, "", nil, 0, &study)
	return study.MainDicomTags.StudyInstanceUID == studyInstanceUID, err
}

type spooled struct {
	io.ReadSeeker
	io.Closer
}

// spool holds a part so that Orthanc is sent all of it or nothing.
func spool(part io.Reader) (spooled, int64, error) {
	var head bytes.Buffer
	size, err := io.CopyN(&head, part, uploadPartInMemory)
	if errors.Is(err, io.EOF) {
		return spooled{bytes.NewReader(head.Bytes()), io.NopCloser(nil)}, size, nil
	}
	if err != nil {
		return spooled{}, 0, fmt.Errorf("%w: %w", ErrUploadBody, err)
	}
	file, err := os.CreateTemp("", "upload-")
	if err != nil {
		return spooled{}, 0, err
	}
	if err = os.Remove(file.Name()); err == nil {
		if _, err = file.Write(head.Bytes()); err == nil {
			var rest int64
			if rest, err = io.Copy(file, part); err == nil {
				size += rest
				_, err = file.Seek(0, io.SeekStart)
			}
		}
	}
	if err != nil {
		file.Close()
		return spooled{}, 0, err
	}
	return spooled{file, file}, size, nil
}

// answerOf decodes Orthanc's JSON answer.
func answerOf(response *http.Response, answer interface{}) error {
	if answer == nil {
		_, err := io.Copy(io.Discard, response.Body)
		return err
	}
	return json.NewDecoder(response.Body).Decode(answer)
}
