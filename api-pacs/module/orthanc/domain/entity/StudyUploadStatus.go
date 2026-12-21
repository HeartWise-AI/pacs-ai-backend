package entity

import (
	"errors"
	"fmt"
	"time"
)

// UploadStatus is the state of a study upload (tenant_study_uploads.status).
type UploadStatus string

// States of a study upload.
const (
	// UploadClaimed: recorded, nothing stored yet.
	UploadClaimed UploadStatus = "claimed"
	// UploadReceiving: requests are storing instances, or one ended without a
	// trusted instance count. The retention job settles it after ReceivingUntil.
	UploadReceiving UploadStatus = "receiving"
	// UploadLive: instances stored, InstanceCount is what the upload stored.
	UploadLive UploadStatus = "live"
	// UploadPurging: the retention job is deleting the study from Orthanc.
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
	// UploadClosedAbandoned: it stored nothing for AbandonedUploadAge.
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
// request, a corrected count).
var uploadTransitions = map[UploadStatus][]UploadStatus{
	UploadClaimed:   {UploadReceiving, UploadLive, UploadClosed},
	UploadReceiving: {UploadReceiving, UploadLive, UploadClaimed, UploadClosed},
	UploadLive:      {UploadReceiving, UploadLive, UploadPurging, UploadClosed},
	UploadPurging:   {UploadClosed},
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
// purges a study while instances may still land.
const (
	UploadRequestLimit   = 45 * time.Minute
	UploadReceivingLease = time.Hour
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
	// InstanceCount replaces the recorded count when set.
	InstanceCount *int
	// Requests is +1 when a request is accepted, -1 when one ended.
	Requests int
	// SettledAfter, when set, requires that no request is open and that none
	// was accepted since AcceptedRequests had this value.
	SettledAfter *int
	// Idle requires that a receiving upload is past ReceivingUntil.
	Idle bool
}

// AcceptUploadRequest lets one more request store instances, unless the
// upload expired.
func AcceptUploadRequest(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: UploadSources(UploadReceiving), To: UploadReceiving, At: at, Requests: 1}
}

// EndUploadRequest records that an accepted request ended. The upload stays in
// receiving until its instances are counted.
func EndUploadRequest(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadReceiving}, To: UploadReceiving, At: at, Requests: -1}
}

// CountUploadInProgress updates the count shown while requests are open.
func CountUploadInProgress(id string, count int, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadReceiving}, To: UploadReceiving, At: at, InstanceCount: &count}
}

// SettleUpload records the count taken when no request was open and
// acceptedRequests had been accepted: live, or claimed when nothing is stored.
func SettleUpload(id string, count, acceptedRequests int, at time.Time) UploadTransition {
	change := settled(UploadTransition{ID: id, At: at, SettledAfter: &acceptedRequests}, count)
	if count > 0 {
		// The retention job may have settled it while this request counted.
		change.From = append(change.From, UploadLive)
	}
	return change
}

// SettleIdleUpload settles an upload whose requests never reported back
// (a crash, a lost connection, a count that failed).
func SettleIdleUpload(id string, count int, at time.Time) UploadTransition {
	return settled(UploadTransition{ID: id, At: at, Idle: true}, count)
}

func settled(change UploadTransition, count int) UploadTransition {
	change.InstanceCount = &count
	if count > 0 {
		change.From = []UploadStatus{UploadClaimed, UploadReceiving}
		change.To = UploadLive
		return change
	}
	change.From = []UploadStatus{UploadReceiving}
	change.To = UploadClaimed
	return change
}

// PurgeUpload takes an expired upload for deletion from Orthanc.
func PurgeUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadLive}, To: UploadPurging, At: at}
}

// FinishPurge closes an upload being purged.
func FinishPurge(id string, reason UploadClosedReason, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadPurging}, To: UploadClosed, At: at, Reason: reason}
}

// AbandonUpload closes an upload that stored nothing and has no request open.
func AbandonUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: []UploadStatus{UploadClaimed, UploadReceiving}, To: UploadClosed, At: at, Reason: UploadClosedAbandoned, Idle: true}
}

// PromoteUpload closes an upload whose study its tenant now owns.
func PromoteUpload(id string, at time.Time) UploadTransition {
	return UploadTransition{ID: id, From: UploadSources(UploadClosed), To: UploadClosed, At: at, Reason: UploadClosedPromoted}
}

// Validate refuses a change the transition table does not allow.
func (change UploadTransition) Validate() error {
	if change.ID == "" || len(change.From) == 0 || change.At.IsZero() {
		return fmt.Errorf("%w: incomplete", ErrUploadTransitionInvalid)
	}
	for _, from := range change.From {
		if !from.CanBecome(change.To) {
			return fmt.Errorf("%w: %s to %s", ErrUploadTransitionInvalid, from, change.To)
		}
	}
	if (change.To == UploadClosed) != (change.Reason != "") {
		return fmt.Errorf("%w: a closed upload, and only that, has a reason", ErrUploadTransitionInvalid)
	}
	if change.Requests != 0 && change.To != UploadReceiving {
		return fmt.Errorf("%w: requests are counted in receiving only", ErrUploadTransitionInvalid)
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
