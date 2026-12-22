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
	// UploadReceiving: requests are storing instances, or one ended without
	// telling which it stored. The retention job settles it after LeaseUntil.
	UploadReceiving UploadStatus = "receiving"
	// UploadLive: instances stored, each one recorded (UploadTransition.Stored).
	UploadLive UploadStatus = "live"
	// UploadPurging: the retention job is deleting its instances from Orthanc. A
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
	// UploadClosedDeleted: expired, its instances were deleted from Orthanc.
	UploadClosedDeleted UploadClosedReason = "deleted"
	// UploadClosedKept: expired, the study stays in Orthanc (a tenant owns it,
	// or it holds instances the upload did not store; its own are deleted).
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
// request, instances recorded, a purge taken over).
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

// UploadPurgeLimit bounds the purge of one upload, and the deletion of the
// instances refused by one (StudyUpload.DeletingUntil). UploadPurgeLease is how
// long after its start another pass may take it over, and a retrieve of the
// study need not wait for it: longer than the limit, so that no deletion is
// under way any more.
const (
	UploadPurgeLimit = 5 * time.Minute
	UploadPurgeLease = 10 * time.Minute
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
	// Stored are the Orthanc IDs of instances a request of the upload just
	// stored, recorded with the change; Found those that were in Orthanc and
	// are taken for the upload's, unless another upload has them. Dropped are
	// those it recorded that are gone.
	// InstanceCount follows, but never returns to zero: an upload that stored
	// something stays one that did.
	Stored, Found, Dropped []string
	// Epoch, when set, requires that the upload has been in its state since
	// then: a request does not end one the retention job settled without it.
	Epoch *time.Time
	// Requests is +1 when a request is accepted, -1 when one ended.
	Requests int
	// SettledAfter, when set, requires that no request is open and that none
	// was accepted since AcceptedRequests had this value.
	SettledAfter *int
	// Uncertain: the request ended without Orthanc's answer, so it may still
	// be storing. Only the retention job, which looks for what it stored,
	// settles the upload, after UploadReceivingLease.
	Uncertain bool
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
	case change.To == UploadPurging:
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

// ChangeUpload is AcceptUploadRequest for a request that replaces the
// instances of a live upload; found are those it holds.
func ChangeUpload(id string, found []string, at time.Time) UploadTransition {
	change := AcceptUploadRequest(id, at)
	change.From, change.Found = []UploadStatus{UploadLive}, found
	return change
}

// EndUploadRequest records that a request ended and what it stored, certain
// when that is all of it. accepted is the upload as it was accepted.
func EndUploadRequest(accepted StudyUpload, stored, dropped []string, certain bool, at time.Time) UploadTransition {
	return UploadTransition{ID: accepted.ID, From: []UploadStatus{UploadReceiving}, To: UploadReceiving, At: at,
		Requests: -1, Epoch: &accepted.StatusChangedAt, Stored: stored, Dropped: dropped, Uncertain: !certain}
}

// RecordInstances records instances of a receiving or live upload that no open
// request accounts for: its request outlived the lease.
func RecordInstances(upload StudyUpload, stored, dropped []string, at time.Time) UploadTransition {
	return UploadTransition{ID: upload.ID, From: []UploadStatus{upload.Status}, To: upload.Status, At: at, Stored: stored, Dropped: dropped}
}

// FindInstances records instances of the upload that were in Orthanc already.
func FindInstances(upload StudyUpload, found, dropped []string, at time.Time) UploadTransition {
	return UploadTransition{ID: upload.ID, From: []UploadStatus{upload.Status}, To: upload.Status, At: at, Found: found, Dropped: dropped}
}

// SettleUpload ends receiving once upload was read with no request open.
func SettleUpload(upload StudyUpload, at time.Time) UploadTransition {
	return settled(UploadTransition{ID: upload.ID, At: at, SettledAfter: &upload.AcceptedRequests}, upload)
}

// SettleIdleUpload settles an upload whose requests never reported back (a
// crash, a lost connection) with the instances found to be its own.
func SettleIdleUpload(upload StudyUpload, found, dropped []string, at time.Time) UploadTransition {
	return settled(UploadTransition{ID: upload.ID, At: at, Idle: true, Found: found, Dropped: dropped}, upload)
}

// settled: live, or claimed when the upload never stored anything. One that
// did stays live when its images are gone: its uploader may store them again,
// and it is closed as missing at its expiry.
func settled(change UploadTransition, upload StudyUpload) UploadTransition {
	change.From, change.To = []UploadStatus{UploadReceiving}, UploadLive
	if len(change.Found) == 0 && upload.InstanceCount == 0 {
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

// FinishPurge closes an upload being purged.
func FinishPurge(id string, reason UploadClosedReason, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadPurging}, To: UploadClosed, At: at, Reason: reason}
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
	case len(change.Stored)+len(change.Found) > 0 && change.To != UploadReceiving && change.To != UploadLive:
		return refuse("%s with instances", change.To)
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
