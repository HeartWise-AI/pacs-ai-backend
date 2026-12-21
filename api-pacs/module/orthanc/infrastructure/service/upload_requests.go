package service

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// ErrUploadRefused: the upload ended while the request was storing instances.
// What it stored is private and deleted; the client must be told that nothing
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
	return &uploadInstances{uploads: requests.Uploads, owners: requests.Owners, orthancBaseURL: requests.OrthancBaseURL, client: requests.Client}
}

// Continues reports whether the upload, claimed or live, may take more
// instances: its study holds nothing but its own. It brings the record of
// them up to date: some may be gone, or older than the record.
func (requests *UploadRequests) Continues(ctx context.Context, upload entity.StudyUpload) (bool, error) {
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
	if len(own)+len(gone) > 0 {
		change := entity.RecordInstances(upload, instanceIDs(own), gone, requests.now())
		change.SettledAfter = &upload.AcceptedRequests
		_, err = requests.Uploads.TransitionUpload(ctx, change)
	}
	return err == nil, err
}

// End records the instances a STOW-RS request stored, and those only, and
// returns the upload after it. accepted is the row returned when the request
// was accepted, sops what Orthanc's answer lists as stored. The last open
// request settles the upload.
//
// With certain false (no answer: Orthanc may still be storing), or when the
// instances cannot be read, the upload stays in receiving until the retention
// job settles it, whatever later requests do.
func (requests *UploadRequests) End(ctx context.Context, accepted entity.StudyUpload, sops []string, certain bool) (entity.StudyUpload, error) {
	stored, lookupErr := requests.instances().stored(ctx, accepted.StudyInstanceUID, sops)
	ended, err := requests.end(ctx, accepted, stored, nil, certain && lookupErr == nil)
	return ended, errors.Join(err, lookupErr)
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
			return current, requests.refuse(ctx, current, stored, certain)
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
	now := requests.now()
	if current.Status != entity.UploadReceiving || current.OpenRequests > 0 || (current.UncertainUntil != nil && current.UncertainUntil.After(now)) {
		return current, nil
	}
	settled, err := requests.Uploads.TransitionUpload(ctx, entity.SettleUpload(current, now))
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

// refuse handles a request that outlived its upload, and deletes exactly what
// it stored; the retention job does when that fails. When a tenant came to own
// the study, the instances are the tenant's, like any store into its studies.
func (requests *UploadRequests) refuse(ctx context.Context, upload entity.StudyUpload, stored []string, certain bool) error {
	owned, err := requests.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		log.Printf("[study-uploads] cannot read the owners of the study of upload %s: %v", upload.ID, err)
	} else if len(owned) > 0 {
		return nil
	}
	if !certain {
		// What Orthanc may have stored is unknown: nothing is deleted on a
		// guess. The ended upload keeps it private.
		log.Printf("[study-uploads] a request ended without an answer after upload %s did", upload.ID)
	}
	if len(stored) == 0 {
		return ErrUploadRefused
	}
	if err := requests.Uploads.RefuseInstances(ctx, upload.ID, stored); err != nil {
		return errors.Join(ErrUploadRefused, err)
	}
	if err := requests.instances().deleteRefused(ctx, upload); err != nil {
		log.Printf("[study-uploads] cannot delete the instances refused by upload %s, left to the retention job: %v", upload.ID, err)
	}
	return ErrUploadRefused
}
