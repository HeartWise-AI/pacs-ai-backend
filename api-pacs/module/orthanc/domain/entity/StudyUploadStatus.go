package entity

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// UploadStatus is the state of a study upload (tenant_study_uploads.status).
type UploadStatus string

// States of a study upload.
const (
	// UploadClaimed: recorded, nothing stored yet.
	UploadClaimed UploadStatus = "claimed"
	// UploadReceiving: requests are storing instances, or one ended without a
	// trusted instance count. The retention job settles it after LeaseUntil.
	UploadReceiving UploadStatus = "receiving"
	// UploadLive: instances stored, InstanceCount is what the upload stored.
	UploadLive UploadStatus = "live"
	// UploadPurging: the retention job is deleting the study from Orthanc. A
	// pass that died is taken over after LeaseUntil.
	UploadPurging UploadStatus = "purging"
	// UploadClosed: ended, see UploadClosedReason. Final.
	UploadClosed UploadStatus = "closed"
)

// UploadStatuses lists every state.
var UploadStatuses = []UploadStatus{UploadClaimed, UploadReceiving, UploadLive, UploadPurging, UploadClosed}

// UploadClosedReason says why an upload was closed.
type UploadClosedReason string

// Reasons an upload is closed.
const (
	// UploadClosedAbandoned: it stored nothing for AbandonedUploadAge. It
	// makes nobody the study's uploader. An upload that ever recorded an
	// instance is never abandoned: AI results may exist for it.
	UploadClosedAbandoned UploadClosedReason = "abandoned"
	// UploadClosedDeleted: expired, the study was deleted from Orthanc.
	UploadClosedDeleted UploadClosedReason = "deleted"
	// UploadClosedKept: expired, the study stays in Orthanc (a tenant owns it,
	// or it holds instances the upload did not store).
	UploadClosedKept UploadClosedReason = "kept"
	// UploadClosedMissing: expired, the study was already gone.
	UploadClosedMissing UploadClosedReason = "missing"
	// UploadClosedPromoted: the tenant owns the study now.
	UploadClosedPromoted UploadClosedReason = "promoted"
	// UploadClosedLegacy: closed before reasons were recorded (migration
	// 000026). Never written by the application.
	UploadClosedLegacy UploadClosedReason = "legacy"
)

// uploadTransitions is the transition table: the states each state may move
// to. A state listed under itself may be written without changing it (another
// request, a corrected count, a purge taken over).
//
// Claimed never becomes live directly: instances are stored in receiving
// only, so whatever Orthanc holds for a claimed upload came some other way.
var uploadTransitions = map[UploadStatus][]UploadStatus{
	UploadClaimed:   {UploadReceiving, UploadClosed},
	UploadReceiving: {UploadReceiving, UploadLive, UploadClaimed, UploadClosed},
	UploadLive:      {UploadReceiving, UploadLive, UploadPurging, UploadClosed},
	UploadPurging:   {UploadPurging, UploadClosed},
	UploadClosed:    {},
}

// CanBecome reports whether the table allows moving from status to next.
func (status UploadStatus) CanBecome(next UploadStatus) bool {
	for _, allowed := range uploadTransitions[status] {
		if allowed == next {
			return true
		}
	}
	return false
}

func (status UploadStatus) reachableFrom(from UploadStatus) bool { return from.CanBecome(status) }

// UploadSources returns the states the table allows to become status.
func UploadSources(status UploadStatus) []UploadStatus {
	var sources []UploadStatus
	for _, from := range UploadStatuses {
		if from.CanBecome(status) {
			sources = append(sources, from)
		}
	}
	return sources
}

// UploadRequestLimit bounds one request that stores instances into an upload.
// UploadReceivingLease is how long after the last accepted request the upload
// is left alone: longer than the limit, so that retention never judges or
// purges a study while instances may still land. Requests are accepted until
// ExpiresAt only, so an upload leaves receiving at the latest one request, one
// lease and one sweep after it.
const (
	UploadRequestLimit   = 45 * time.Minute
	UploadReceivingLease = time.Hour
)

// UploadPurgeLimit bounds the purge of one upload. UploadPurgeLease is how
// long after its start another pass may take it over: longer than the limit,
// so two passes never purge the same upload, and shorter than the interval, so
// the next pass resumes a failed one.
const (
	UploadPurgeLimit = 20 * time.Minute
	UploadPurgeLease = 30 * time.Minute
)

// UploadSweepInterval is how often the retention job runs. An upload still
// purging after it is a purge that failed or was interrupted.
const UploadSweepInterval = time.Hour

// ErrUploadTransitionLost: the upload was no longer in an expected state, so
// nothing was written. The caller must read it again and decide.
var ErrUploadTransitionLost = errors.New("study upload transition lost")

// ErrUploadTransitionInvalid: the transition table does not allow the change.
var ErrUploadTransitionInvalid = errors.New("invalid study upload transition")

// UploadTransition is one conditional change of an upload. Build it with the
// functions below; the repository's TransitionUpload is the only writer.
type UploadTransition struct {
	ID string
	// From lists the states the change expects.
	From []UploadStatus
	To   UploadStatus
	At   time.Time
	// Reason is set when To is closed, and only then.
	Reason UploadClosedReason
	// InstanceCount replaces the recorded count when set. Zero never replaces
	// a positive one: an upload that stored something stays one that did.
	InstanceCount *int
	// Requests is +1 when a request is accepted, -1 when one ended.
	Requests int
	// SettledAfter, when set, requires that no request is open and that none
	// was accepted since AcceptedRequests had this value.
	SettledAfter *int
	// Uncertain: the request ended without Orthanc's answer, so it may still
	// be storing. No request settles the upload for UploadReceivingLease.
	Uncertain bool
	// Landed: instances landed during the purge, which must look again.
	Landed bool
	// Idle requires that the upload is past LeaseUntil.
	Idle bool
}

// Lease returns until when the state is held after the change, nil when the
// change does not extend it.
func (change UploadTransition) Lease() *time.Time {
	var until time.Time
	switch {
	case change.To == UploadReceiving && (change.Requests > 0 || change.Uncertain):
		until = change.At.Add(UploadReceivingLease)
	case change.To == UploadPurging && !change.Landed:
		until = change.At.Add(UploadPurgeLease)
	default:
		return nil
	}
	return &until
}

// AcceptUploadRequest lets one more request store instances, unless the
// upload expired.
func AcceptUploadRequest(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: UploadSources(UploadReceiving), To: UploadReceiving, At: at, Requests: 1}
}

// ChangeUpload is AcceptUploadRequest for a request that rewrites what a live
// upload stored.
func ChangeUpload(id string, at time.Time) UploadTransition {
	change := AcceptUploadRequest(id, at)
	change.From = []UploadStatus{UploadLive}
	return change
}

// EndUploadRequest records that an accepted request ended, certain when
// Orthanc answered it. The upload stays in receiving until its instances are
// counted.
func EndUploadRequest(id string, certain bool, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadReceiving}, To: UploadReceiving, At: at, Requests: -1, Uncertain: !certain}
}

// CountUploadInProgress updates the count shown while requests are open.
func CountUploadInProgress(id string, count int, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadReceiving}, To: UploadReceiving, At: at, InstanceCount: &count}
}

// SettleUpload records the count of the upload's study, taken after upload was
// read with no request open.
func SettleUpload(upload StudyUpload, count int, at time.Time) UploadTransition {
	change := settled(UploadTransition{ID: upload.ID, At: at, SettledAfter: &upload.AcceptedRequests}, upload, count)
	if change.To == UploadLive {
		// The retention job may have settled it while this request counted.
		change.From = append(change.From, UploadLive)
	}
	return change
}

// SettleIdleUpload settles an upload whose requests never reported back
// (a crash, a lost connection, a count that failed).
func SettleIdleUpload(upload StudyUpload, count int, at time.Time) UploadTransition {
	return settled(UploadTransition{ID: upload.ID, At: at, Idle: true}, upload, count)
}

// settled: live, or claimed when the upload never stored anything. One that
// did stays live with its last count when its images are gone: its uploader
// may store them again, and it is closed as missing at its expiry.
func settled(change UploadTransition, upload StudyUpload, count int) UploadTransition {
	change.From, change.InstanceCount = []UploadStatus{UploadReceiving}, &count
	change.To = UploadLive
	if count == 0 && upload.InstanceCount == 0 {
		change.To = UploadClaimed
	}
	return change
}

// PurgeUpload takes an expired upload for deletion from Orthanc.
func PurgeUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadLive}, To: UploadPurging, At: at}
}

// ResumePurge takes over a purge that failed or was interrupted.
func ResumePurge(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadPurging}, To: UploadPurging, At: at, Idle: true}
}

// LandDuringPurge tells the purge under way that instances landed, so that it
// does not close the upload on what it saw before.
func LandDuringPurge(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadPurging}, To: UploadPurging, At: at, Landed: true}
}

// FinishPurge closes an upload being purged, unless instances landed since
// upload was read.
func FinishPurge(upload StudyUpload, reason UploadClosedReason, at time.Time) UploadTransition {
	return UploadTransition{ID: upload.ID, From: []UploadStatus{UploadPurging}, To: UploadClosed, At: at, Reason: reason, SettledAfter: &upload.AcceptedRequests}
}

// AbandonUpload closes an upload that stored nothing and has no request open.
func AbandonUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadClaimed, UploadReceiving}, To: UploadClosed, At: at, Reason: UploadClosedAbandoned, Idle: true}
}

// PromoteUpload closes an upload whose study its tenant now owns. A purge
// under way is not interrupted: it closes the upload itself.
func PromoteUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: promotable, To: UploadClosed, At: at, Reason: UploadClosedPromoted}
}

var promotable = []UploadStatus{UploadClaimed, UploadReceiving, UploadLive}

// closableFrom lists the states an upload is closed from for each reason.
var closableFrom = map[UploadClosedReason][]UploadStatus{
	UploadClosedAbandoned: {UploadClaimed, UploadReceiving},
	UploadClosedDeleted:   {UploadPurging},
	UploadClosedKept:      {UploadPurging},
	UploadClosedMissing:   {UploadPurging},
	UploadClosedPromoted:  promotable,
}

// Validate refuses a change the transition table does not allow, or that no
// row could satisfy.
func (change UploadTransition) Validate() error {
	refuse := func(format string, details ...interface{}) error {
		return fmt.Errorf("%w: "+format, append([]interface{}{ErrUploadTransitionInvalid}, details...)...)
	}
	if change.ID == "" || len(change.From) == 0 || change.At.IsZero() {
		return refuse("incomplete")
	}
	for _, from := range change.From {
		if !from.CanBecome(change.To) {
			return refuse("%s to %s", from, change.To)
		}
		if change.To == UploadClosed && !slices.Contains(closableFrom[change.Reason], from) {
			return refuse("%s closed as %q", from, change.Reason)
		}
		if change.To == UploadReceiving && from != UploadReceiving && change.Requests != 1 {
			return refuse("%s to receiving without a request", from)
		}
	}
	switch {
	case change.To != UploadClosed && change.Reason != "":
		return refuse("only a closed upload has a reason")
	case change.Reason == UploadClosedAbandoned && !change.Idle:
		return refuse("abandoned while a request may be open")
	case change.Requests < -1 || change.Requests > 1 || (change.Requests != 0 && change.To != UploadReceiving):
		return refuse("one request at a time, in receiving only")
	case change.Uncertain && change.To != UploadReceiving:
		return refuse("uncertain outside receiving")
	case change.Landed && change.To != UploadPurging:
		return refuse("landed outside a purge")
	case change.InstanceCount != nil && (*change.InstanceCount < 0 || (change.To == UploadClaimed && *change.InstanceCount != 0)):
		return refuse("%s with %d instances", change.To, *change.InstanceCount)
	}
	return nil
}

// UploadStateCount is the number of uploads in a state; Overdue those the
// retention job should already have moved on.
type UploadStateCount struct {
	Status  UploadStatus `db:"status"`
	Uploads int          `db:"uploads"`
	Overdue int          `db:"overdue"`
}
