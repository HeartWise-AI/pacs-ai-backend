package service

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// ErrUploadRefused: the upload ended while the request was storing instances.
// What it may have stored stays private; the client must be told that nothing
// was accepted.
var ErrUploadRefused = errors.New("the upload ended before the request did")

// UploadRequests follows the requests that change what an upload holds in
// Orthanc. Each one is accepted with entity.AcceptUploadRequest before
// Orthanc is touched, and ended with End.
type UploadRequests struct {
	Uploads repository.OrthancStudyUploadRepositoryInterface
	Owners  StudyOwners
	// OrthancBaseURL is Orthanc's REST root.
	OrthancBaseURL string
	Client         *http.Client
	Now            func() time.Time
}

func (requests *UploadRequests) now() time.Time {
	if requests.Now != nil {
		return requests.Now()
	}
	return time.Now()
}

func (requests *UploadRequests) instances() *uploadInstances {
	return &uploadInstances{uploads: requests.Uploads, orthancBaseURL: requests.OrthancBaseURL, client: requests.Client}
}

// Continues reports whether the upload, claimed or live, may take more
// instances: its study holds nothing but its own. It brings the record of
// them up to date: some may be gone, or older than the record.
//
// It asks Orthanc for the count only while that is the upload's. One of a PACS
// in place of one that is gone is found when the study is read (UploadIntegrity).
func (requests *UploadRequests) Continues(ctx context.Context, upload entity.StudyUpload) (bool, error) {
	if upload.AcceptedRequests > 0 || upload.InstanceCount == 0 {
		held, err := requests.instances().count(ctx, instanceQuery(upload.StudyInstanceUID))
		if err != nil || held == upload.InstanceCount {
			return err == nil, err
		}
	}
	own, others, gone, err := requests.instances().split(ctx, upload, false)
	if err != nil {
		return false, err
	}
	if len(others) > 0 {
		current, err := requests.read(ctx, upload)
		if err == nil && (current.Status != upload.Status || current.AcceptedRequests != upload.AcceptedRequests) {
			err = entity.ErrUploadTransitionLost // another request is storing them
		}
		return false, err
	}
	recorded, err := requests.Uploads.SelectUploadInstances(ctx, upload.ID)
	if err != nil {
		return false, err
	}
	unrecorded := slices.DeleteFunc(instanceIDs(own), func(id string) bool { return slices.Contains(recorded, id) })
	if len(unrecorded)+len(gone) > 0 {
		change := entity.RecordInstances(upload, unrecorded, gone, requests.now())
		change.SettledAfter = &upload.AcceptedRequests
		_, err = requests.Uploads.TransitionUpload(ctx, change)
	}
	return err == nil, err
}

// Begin returns the instances (Orthanc IDs) of the study that are not known to
// be the upload's, for End, once a request is accepted and before Orthanc is
// sent it; nil when nobody else ever uploaded the study.
func (requests *UploadRequests) Begin(ctx context.Context, accepted entity.StudyUpload) (map[string]bool, error) {
	only, err := requests.instances().onlyUploader(ctx, accepted)
	if err != nil || only {
		return nil, err
	}
	_, others, _, err := requests.instances().split(ctx, accepted, false)
	if err != nil {
		return nil, err
	}
	before := map[string]bool{}
	for _, instance := range others {
		before[instance.ID] = true
	}
	return before, nil
}

// End records what a STOW-RS request stored, and returns the upload after it.
// accepted is the row returned when the request was accepted, before what Begin
// returned, status and answer are Orthanc's. The last open request settles the
// upload.
//
// When the answer does not tell what was stored (Orthanc may have stored some
// instances, or still be storing) the upload stays in receiving until the
// retention job settles it, whatever later requests do.
func (requests *UploadRequests) End(ctx context.Context, accepted entity.StudyUpload, before map[string]bool, status int, answer []byte) (entity.StudyUpload, error) {
	uids, told := storedUIDs(status, answer)
	var stored []string
	var err error
	switch {
	case !told:
		var own []orthancInstance
		own, _, _, err = requests.instances().split(ctx, accepted, true)
		stored = instanceIDs(own)
	case len(uids) > 0:
		stored, err = requests.instances().named(ctx, accepted, before, uids)
	}
	if err != nil {
		log.Printf("[study-uploads] cannot tell what a request of upload %s stored, left to the retention job: %v", accepted.ID, err)
		told = false
	}
	return requests.end(ctx, accepted, stored, nil, told)
}

func (requests *UploadRequests) end(ctx context.Context, accepted entity.StudyUpload, stored, dropped []string, certain bool) (entity.StudyUpload, error) {
	change := entity.EndUploadRequest(accepted, stored, dropped, certain, requests.now())
	for attempt := 0; ; attempt++ {
		current, err := requests.Uploads.TransitionUpload(ctx, change)
		if err == nil {
			if change.Requests > 0 { // accepted again, see below
				return requests.end(ctx, current, stored, dropped, certain)
			}
			return requests.settle(ctx, current)
		}
		if !errors.Is(err, entity.ErrUploadTransitionLost) {
			return entity.StudyUpload{}, err
		}
		select { // another request won: give it a moment, longer each time
		case <-ctx.Done():
			return entity.StudyUpload{}, ctx.Err()
		case <-time.After(min(time.Duration(attempt)*10*time.Millisecond, time.Second)):
		}
		// The retention job settled or closed the upload without the request.
		if current, err = requests.read(ctx, accepted); err != nil {
			return entity.StudyUpload{}, err
		}
		now := requests.now()
		switch {
		case !current.Readable() || (current.Status == entity.UploadClaimed && !current.Accepts(now)):
			return current, requests.refuse(ctx, current)
		case certain && len(stored)+len(dropped) == 0:
			return current, nil
		case current.Status == entity.UploadReceiving:
			change = entity.RecordInstances(current, stored, dropped, now)
			change.Uncertain = !certain
		case current.Status == entity.UploadLive && (certain || !current.Accepts(now)):
			change = entity.RecordInstances(current, stored, dropped, now)
		default:
			change = entity.AcceptUploadRequest(current.ID, now)
		}
	}
}

// settle ends receiving if no request is open. Another request that is
// accepted meanwhile settles the upload in its turn.
func (requests *UploadRequests) settle(ctx context.Context, current entity.StudyUpload) (entity.StudyUpload, error) {
	if current.Status != entity.UploadReceiving || current.OpenRequests > 0 || current.UncertainUntil != nil {
		return current, nil
	}
	settled, err := requests.Uploads.TransitionUpload(ctx, entity.SettleUpload(current, requests.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return current, nil
	}
	return settled, err
}

// read returns the upload as it is now.
func (requests *UploadRequests) read(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, error) {
	private, err := requests.Uploads.SelectPrivateUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, err
	}
	for _, candidate := range private {
		if candidate.ID == upload.ID {
			return candidate, nil
		}
	}
	upload.Status, upload.ClosedReason = entity.UploadClosed, entity.UploadClosedPromoted
	return upload, nil
}

// refuse handles a request that outlived its upload. UploadRequestLimit keeps
// it from happening. What the request stored can no longer be told from what
// others stored since: nothing is deleted on a guess, and the ended upload
// keeps it private. When a tenant came to own the study, the instances are the
// tenant's, like any store into its studies.
func (requests *UploadRequests) refuse(ctx context.Context, upload entity.StudyUpload) error {
	owned, err := requests.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err == nil && len(owned) > 0 {
		return nil
	}
	log.Printf("[study-uploads] a request outlived upload %s: images it stored, if any, stay in Orthanc, private and without an expiry", upload.ID)
	return errors.Join(ErrUploadRefused, err)
}
