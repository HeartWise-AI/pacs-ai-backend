package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

// DeploymentWriter persists deployment facts through MedLog using durable
// intents (A7.2). It is selected explicitly; A5 remains the default writer.
type DeploymentWriter struct {
	Store      DeploymentStore
	Operations OperationSequenceReader // optional; used by reconciliation
	SiteID     string
	OwnerID    string
	Lease      time.Duration // zero => DefaultWriterLease
	Now        func() time.Time
	NewID      func() string

	unavailable atomic.Bool
	mu          sync.Mutex
	lastError   string
	ownerOnce   sync.Once
	ownerValue  string
	recovering  atomic.Bool // single-flight for RunRecovery passes

	// Test hooks for crash-boundary injection. Nil means no injection.
	FailBeforePrepare func() error
	FailAfterPrepare  func() error
	FailBeforeAppend  func() error
	FailAfterAppend   func() error
	FailBeforeAck     func() error
}

// DeploymentAttributionInput mirrors A5 attribution fields before pseudonymization.
type DeploymentAttributionInput struct {
	RequestingHuman    string
	AgentID            string
	EffectivePrincipal string
	ApproverID         string
	DelegatedHuman     string
	Origin             string
}

func (w *DeploymentWriter) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now().UTC()
}

func (w *DeploymentWriter) newID() string {
	if w.NewID != nil {
		return w.NewID()
	}
	return uuid.NewString()
}

func (w *DeploymentWriter) ownerID() string {
	if trimmed := strings.TrimSpace(w.OwnerID); trimmed != "" {
		return trimmed
	}
	w.ownerOnce.Do(func() {
		w.ownerValue = w.newID()
	})
	return w.ownerValue
}

func (w *DeploymentWriter) writerLease() time.Duration {
	if w.Lease > 0 {
		return w.Lease
	}
	return DefaultWriterLease
}

// assertLiveWriterOwnership renews the lease for the preparing writer and
// rejects mutations after another worker has claimed recovery ownership.
func (w *DeploymentWriter) assertLiveWriterOwnership(ctx context.Context, intent *DeploymentIntent) error {
	if intent == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	owner := w.ownerID()
	if intent.OwnerID != "" && intent.OwnerID != owner {
		w.markFailure(ErrCodeLeaseHeld)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.OwnerID == "" {
		intent.OwnerID = owner
	}
	if intent.FencingToken <= 0 {
		intent.FencingToken = 1
	}
	ok, err := w.Store.RenewWriterLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken, w.now(), w.writerLease())
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		w.markFailure(ErrCodeLeaseHeld)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (w *DeploymentWriter) siteID() (string, error) {
	site := strings.TrimSpace(w.SiteID)
	if site == "" {
		site = strings.TrimSpace(identity.SiteID())
	}
	normalized, err := NormalizeCutoverSiteID(site)
	if err != nil {
		return "", ErrWriterMisconfigured
	}
	return normalized, nil
}

func (w *DeploymentWriter) markFailure(code string) {
	w.unavailable.Store(true)
	w.mu.Lock()
	w.lastError = code
	w.mu.Unlock()
}

func (w *DeploymentWriter) markSuccess() {
	w.unavailable.Store(false)
	w.mu.Lock()
	w.lastError = ""
	w.mu.Unlock()
}

// LastErrorCode returns the allowlisted latch code (never free text).
func (w *DeploymentWriter) LastErrorCode() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastError
}

// Available reports whether local durability is currently succeeding.
func (w *DeploymentWriter) Available() bool {
	return w != nil && w.Store != nil && !w.unavailable.Load()
}

// RequireAvailable refuses new Start mutations when local durability is down.
func (w *DeploymentWriter) RequireAvailable() error {
	if w == nil || w.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if _, err := w.siteID(); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !w.unavailable.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.Store.Healthy(ctx); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	w.markSuccess()
	return nil
}

func (w *DeploymentWriter) requireConfigured() error {
	if w == nil || w.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if _, err := w.siteID(); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

// PrepareTransition validates and persists a durable intent before mutation.
func (w *DeploymentWriter) PrepareTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAttributionInput,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	if w.FailBeforePrepare != nil {
		if err := w.FailBeforePrepare(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	siteID, err := w.siteID()
	if err != nil {
		w.markFailure(ErrCodeSiteRequired)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	blocking, err := w.Store.HasBlockingIntent(ctx, siteID, operation.TenantID, operation.ID)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if blocking {
		w.markFailure(ErrCodeUnsafeContinuation)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	// Idempotent prepare of the same fact is allowed; any other open intent
	// for this operation must be reconciled first.
	_, getErr := w.Store.GetIntentByFact(ctx, siteID, operation.TenantID, operation.ID, operation.Sequence, FactCommitted)
	switch {
	case getErr == nil:
		// Same fact key — persistIntent distinguishes replay vs conflict.
	case errors.Is(getErr, sql.ErrNoRows):
		open, openErr := w.Store.HasOpenIntent(ctx, siteID, operation.TenantID, operation.ID)
		if openErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if open {
			w.markFailure(ErrCodeUnsafeContinuation)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	default:
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}

	draft, principal, err := w.draftFromOperation(operation, attr, FactCommitted)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	doc, err := BuildDeployment(draft, principal, w.now())
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.persistIntent(ctx, doc, entity.TransitionDigestFromOperation(operation)); err != nil {
		return err
	}
	if w.FailAfterPrepare != nil {
		if err := w.FailAfterPrepare(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	return nil
}

// AbortTransition records that the Firestore mutation did not commit.
// After the rejected outbox fact is durable, the intent is retired from the
// committed fact key so later legitimate transitions at the same sequence
// (or the next sequence) are not quarantined as conflicting replays.
func (w *DeploymentWriter) AbortTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	siteID, _ := w.siteID()
	intent, err := w.Store.GetIntentByFact(ctx, siteID, operation.TenantID, operation.ID, operation.Sequence, FactCommitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return nil
	}
	if err := w.assertLiveWriterOwnership(ctx, &intent); err != nil {
		if refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID); getErr == nil &&
			(refreshed.State == IntentAcknowledged || refreshed.State == IntentQuarantined) {
			return nil
		}
		return err
	}
	if intent.State != IntentFirestoreAborted {
		ok, casErr := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, intent.State, IntentFirestoreAborted, "", intent.OwnerID, intent.FencingToken)
		if casErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if !ok {
			// Concurrent acknowledgement or quarantine won.
			return nil
		}
		intent.State = IntentFirestoreAborted
	}
	return w.reconcileAborted(ctx, intent)
}

// MarkUncertain records an unknown Firestore outcome and blocks continuation.
func (w *DeploymentWriter) MarkUncertain(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	siteID, _ := w.siteID()
	intent, err := w.Store.GetIntentByFact(ctx, siteID, operation.TenantID, operation.ID, operation.Sequence, FactCommitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		w.markFailure(ErrCodeUnsafeContinuation)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.assertLiveWriterOwnership(ctx, &intent); err != nil {
		if refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID); getErr == nil &&
			(refreshed.State == IntentAcknowledged || refreshed.State == IntentQuarantined) {
			w.markFailure(ErrCodeUnsafeContinuation)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return err
	}
	ok, casErr := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, intent.State, IntentFirestoreUncertain, ErrCodeFirestoreUncertain, intent.OwnerID, intent.FencingToken)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.appendUncertainFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
		return err
	}
	w.markFailure(ErrCodeFirestoreUncertain)
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

// RecordTransition appends the MedLog fact after a proven Firestore commit.
func (w *DeploymentWriter) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAttributionInput,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	siteID, err := w.siteID()
	if err != nil {
		w.markFailure(ErrCodeSiteRequired)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	intent, err := w.Store.GetIntentByFact(ctx, siteID, operation.TenantID, operation.ID, operation.Sequence, FactCommitted)
	if errors.Is(err, sql.ErrNoRows) {
		// Intent-less path (denials use dedicated methods). Prepare was skipped
		// — fail closed rather than invent history.
		w.markFailure(ErrCodeIntentMissing)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentQuarantined {
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentAcknowledged {
		w.markSuccess()
		return nil
	}
	if err := w.assertLiveWriterOwnership(ctx, &intent); err != nil {
		// Concurrent ack may have released the lease between load and renew.
		if refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID); getErr == nil && refreshed.State == IntentAcknowledged {
			w.markSuccess()
			return nil
		}
		return err
	}
	if intent.State != IntentFirestoreCommitted && intent.State != IntentMedLogAppended {
		ok, casErr := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, intent.State, IntentFirestoreCommitted, "", intent.OwnerID, intent.FencingToken)
		if casErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if !ok {
			refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID)
			if getErr != nil {
				w.markFailure(ErrCodeLocalUnavailable)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
			intent = refreshed
			if intent.State == IntentAcknowledged {
				w.markSuccess()
				return nil
			}
			if intent.State == IntentQuarantined {
				w.markFailure(ErrCodeConflictingReplay)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
			if intent.State != IntentFirestoreCommitted && intent.State != IntentMedLogAppended {
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		} else {
			intent.State = IntentFirestoreCommitted
		}
	}
	if w.FailBeforeAppend != nil {
		if err := w.FailBeforeAppend(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if intent.State != IntentMedLogAppended {
		var doc Document
		if err := json.Unmarshal(intent.Document, &doc); err != nil {
			w.markFailure(ErrCodeValidationRejected)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		doc.EventID = DeploymentEvidenceEventID(intent.EventID, FactCommitted)
		if err := w.appendDocument(ctx, &doc, intent.PayloadDigest, intent.DedupeKey, &intent); err != nil {
			return err
		}
		ok, casErr := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, IntentFirestoreCommitted, IntentMedLogAppended, "", intent.OwnerID, intent.FencingToken)
		if casErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if !ok {
			refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID)
			if getErr != nil {
				w.markFailure(ErrCodeLocalUnavailable)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
			intent = refreshed
			if intent.State == IntentAcknowledged {
				w.markSuccess()
				return nil
			}
			if intent.State == IntentQuarantined {
				w.markFailure(ErrCodeConflictingReplay)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
			if intent.State != IntentMedLogAppended {
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		} else {
			intent.State = IntentMedLogAppended
		}
	}
	if w.FailAfterAppend != nil {
		if err := w.FailAfterAppend(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if w.FailBeforeAck != nil {
		if err := w.FailBeforeAck(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	ok, casErr := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, IntentMedLogAppended, IntentAcknowledged, "", intent.OwnerID, intent.FencingToken)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		refreshed, getErr := w.Store.GetIntentByEventID(ctx, intent.EventID)
		if getErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if refreshed.State == IntentAcknowledged {
			w.markSuccess()
			return nil
		}
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	_ = w.Store.ReleaseLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken)
	w.markSuccess()
	_ = attr // attribution already sealed into the prepared document
	return nil
}

// RecordDenied records an authorization denial before an operation exists.
func (w *DeploymentWriter) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAttributionInput,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	siteID, err := w.siteID()
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	correlation := w.newID()
	draft := DeploymentDraft{
		EventID:        w.newID(),
		SiteID:         siteID,
		TenantID:       tenantID,
		CorrelationID:  correlation,
		RegistrationID: registrationID,
		A5Kind:         A5KindDenied,
		Outcome:        "DENIED",
		FactKind:       FactRejected,
		ReasonCode:     allowReason(reasonCode),
		OccurredAt:     w.now(),
	}
	principal := principalFromAttr(tenantID, siteID, attr)
	doc, err := BuildDeployment(draft, principal, w.now())
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.persistIntent(ctx, doc, ""); err != nil {
		return err
	}
	if w.FailAfterPrepare != nil {
		if err := w.FailAfterPrepare(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	ok, casErr := w.Store.UpdateIntentStateCAS(ctx, doc.EventID, IntentPersisted, IntentFirestoreCommitted, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if w.FailBeforeAppend != nil {
		if err := w.FailBeforeAppend(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, doc.Deployment.FactKind)
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	intentEventID := doc.EventID
	out := *doc
	out.EventID = DeploymentEvidenceEventID(intentEventID, doc.Deployment.FactKind)
	ownership := &DeploymentIntent{
		EventID: intentEventID, SiteID: doc.Deployment.SiteID,
		OwnerID: w.ownerID(), FencingToken: 1, State: IntentFirestoreCommitted,
	}
	if err := w.appendDocument(ctx, &out, digest, dedupe, ownership); err != nil {
		return err
	}
	ok, casErr = w.Store.UpdateIntentStateCAS(ctx, intentEventID, IntentFirestoreCommitted, IntentMedLogAppended, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ok, casErr = w.Store.UpdateIntentStateCAS(ctx, intentEventID, IntentMedLogAppended, IntentAcknowledged, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	_ = w.Store.ReleaseLease(ctx, intentEventID, w.ownerID(), 1)
	w.markSuccess()
	return nil
}

// RecordUnknownHostChange records an unattributed host observation.
func (w *DeploymentWriter) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	siteID, err := w.siteID()
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	correlation := w.newID()
	draft := DeploymentDraft{
		EventID:        w.newID(),
		SiteID:         siteID,
		TenantID:       tenantID,
		CorrelationID:  correlation,
		RegistrationID: registrationID,
		A5Kind:         A5KindUnknownHostChange,
		Outcome:        "OBSERVED",
		FactKind:       FactUncertain,
		ReasonCode:     allowReason(reasonCode),
		OccurredAt:     w.now(),
		Target: DeploymentArtifact{
			CatalogVersionID: observed.CatalogVersionID,
			ImageReference:   observed.ImageReference,
			ImageDigest:      observed.ImageDigest,
			LocalImageID:     observed.LocalImageID,
			ContainerID:      observed.ContainerID,
			ModelVersion:     observed.ModelVersion,
		},
	}
	doc, err := BuildDeployment(draft, identity.Principal{}, w.now())
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.persistIntent(ctx, doc, ""); err != nil {
		return err
	}
	if w.FailAfterPrepare != nil {
		if err := w.FailAfterPrepare(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	ok, casErr := w.Store.UpdateIntentStateCAS(ctx, doc.EventID, IntentPersisted, IntentFirestoreCommitted, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if w.FailBeforeAppend != nil {
		if err := w.FailBeforeAppend(); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, doc.Deployment.FactKind)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	intentEventID := doc.EventID
	out := *doc
	out.EventID = DeploymentEvidenceEventID(intentEventID, doc.Deployment.FactKind)
	ownership := &DeploymentIntent{
		EventID: intentEventID, SiteID: doc.Deployment.SiteID,
		OwnerID: w.ownerID(), FencingToken: 1, State: IntentFirestoreCommitted,
	}
	if err := w.appendDocument(ctx, &out, digest, dedupe, ownership); err != nil {
		return err
	}
	ok, casErr = w.Store.UpdateIntentStateCAS(ctx, intentEventID, IntentFirestoreCommitted, IntentMedLogAppended, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ok, casErr = w.Store.UpdateIntentStateCAS(ctx, intentEventID, IntentMedLogAppended, IntentAcknowledged, "", w.ownerID(), 1)
	if casErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	_ = w.Store.ReleaseLease(ctx, intentEventID, w.ownerID(), 1)
	w.markSuccess()
	return nil
}

func (w *DeploymentWriter) persistIntent(ctx context.Context, doc *Document, transitionDigest string) error {
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, doc.Deployment.FactKind)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	lastSeq, err := w.Store.LastOperationSeq(ctx, doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	// Correlation facts (denied/host) are standalone seq=1; succession applies
	// only to real operation ids.
	if !IsCorrelationOperationID(doc.Deployment.OperationID) {
		if err := ValidateOperationOrder(lastSeq, doc.Deployment.OperationSeq); err != nil {
			// Idempotent prepare of the same next seq is handled by unique key.
			if doc.Deployment.OperationSeq != lastSeq+1 && doc.Deployment.OperationSeq != lastSeq {
				w.markFailure(ErrCodeSuccessionRejected)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	leaseExpires := w.now().Add(w.writerLease())
	intent := DeploymentIntent{
		IntentID:         w.newID(),
		EventID:          doc.EventID,
		SiteID:           doc.Deployment.SiteID,
		TenantID:         doc.TenantID,
		OperationID:      doc.Deployment.OperationID,
		OperationSeq:     doc.Deployment.OperationSeq,
		FactKind:         doc.Deployment.FactKind,
		AttemptID:        w.newID(),
		PayloadDigest:    digest,
		TransitionDigest: strings.TrimSpace(transitionDigest),
		State:            IntentPersisted,
		Document:         raw,
		DedupeKey:        dedupe,
		OwnerID:          w.ownerID(),
		LeaseExpiresAt:   &leaseExpires,
		FencingToken:     1,
		MaxRetries:       DefaultMaxRecoveryRetries,
	}
	err = w.Store.InsertIntent(ctx, intent)
	if errors.Is(err, ErrDuplicateDeploymentFact) {
		existing, getErr := w.Store.GetIntentByFact(ctx, intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq, intent.FactKind)
		if getErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if existing.PayloadDigest != digest {
			return w.quarantineConflict(ctx, existing)
		}
		// Same digest under any unresolved foreign ownership: reject without
		// claiming ownership or quarantining the owner. Expired leases still
		// require atomic fencing takeover via recovery — duplicate prepare must
		// not succeed first. Same-owner idempotency and acknowledged replay remain allowed.
		if existing.State != IntentAcknowledged &&
			existing.OwnerID != "" &&
			existing.OwnerID != w.ownerID() {
			w.markFailure(ErrCodeLeaseHeld)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		w.markSuccess()
		return nil
	}
	if errors.Is(err, ErrConflictingReplay) {
		existing, getErr := w.Store.GetIntentByFact(ctx, intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq, intent.FactKind)
		if getErr == nil {
			return w.quarantineConflict(ctx, existing)
		}
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	w.markSuccess()
	return nil
}

func (w *DeploymentWriter) appendDocument(ctx context.Context, doc *Document, digest, dedupeKey string, ownership *DeploymentIntent) error {
	err := w.Store.AppendOutbox(ctx, doc, digest, dedupeKey)
	if errors.Is(err, ErrDuplicateDeploymentFact) {
		w.markSuccess()
		return nil
	}
	if errors.Is(err, ErrOutboxEvidenceMissing) {
		w.markFailure(ErrCodeOutboxEvidence)
		return ErrOutboxEvidenceMissing
	}
	if errors.Is(err, ErrConflictingReplay) {
		if ownership != nil {
			return w.quarantineConflict(ctx, *ownership)
		}
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (w *DeploymentWriter) quarantineConflict(ctx context.Context, intent DeploymentIntent) error {
	// Never quarantine with another worker's fencing credentials.
	if intent.OwnerID != "" && intent.OwnerID != w.ownerID() {
		w.markFailure(ErrCodeLeaseHeld)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		w.markFailure(ErrCodeConflictingReplay)
		log.Printf("[medlog-deployment] event=quarantine reason_code=%s site_id=%s", ErrCodeConflictingReplay, intent.SiteID)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ok, err := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, intent.State, IntentQuarantined, ErrCodeConflictingReplay, intent.OwnerID, intent.FencingToken)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if ok {
		_ = w.Store.IncrementQuarantine(ctx, intent.SiteID, ErrCodeConflictingReplay)
	}
	w.markFailure(ErrCodeConflictingReplay)
	log.Printf("[medlog-deployment] event=quarantine reason_code=%s site_id=%s", ErrCodeConflictingReplay, intent.SiteID)
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (w *DeploymentWriter) appendRejectedFromIntent(ctx context.Context, intent DeploymentIntent) error {
	rejected, err := w.buildRejectedFromIntent(intent)
	if err != nil {
		return err
	}
	return w.appendDocument(ctx, rejected.doc, rejected.digest, rejected.dedupe, &intent)
}

func (w *DeploymentWriter) appendUncertainFromIntent(ctx context.Context, intent DeploymentIntent) error {
	var doc Document
	if err := json.Unmarshal(intent.Document, &doc); err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if doc.Deployment == nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	// Fact-kind-scoped event identity: stable across crash/replay, never collides
	// with committed or rejected evidence for the same intent.
	doc.EventID = DeploymentEvidenceEventID(intent.EventID, FactUncertain)
	doc.ReceivedTime = FormatTime(w.now())
	doc.Deployment.FactKind = FactUncertain
	outcome := strings.TrimSpace(doc.Deployment.Outcome)
	if outcome == "" {
		outcome = "FAILED"
	}
	syncDeploymentOutcome(&doc, outcome)
	bindAttemptIdentity(&doc, intent.AttemptID)
	if err := doc.Validate(w.now()); err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentAttemptDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, FactUncertain, intent.AttemptID)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return w.appendDocument(ctx, &doc, digest, dedupe, &intent)
}

func rejectedOutcome(current string) string {
	switch strings.TrimSpace(current) {
	case "DENIED":
		return "DENIED"
	case "INTERRUPTED":
		return "INTERRUPTED"
	default:
		// Never seal COMPLETED (or other success/in-flight outcomes) on FactRejected.
		return "FAILED"
	}
}

func syncDeploymentOutcome(doc *Document, outcome string) {
	if doc == nil || doc.Deployment == nil {
		return
	}
	doc.Deployment.Outcome = outcome
	doc.Status = &Code{System: SystemDeploymentOutcome, Code: outcome}
}

func (w *DeploymentWriter) draftFromOperation(
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAttributionInput,
	factKind string,
) (DeploymentDraft, identity.Principal, error) {
	siteID, err := w.siteID()
	if err != nil {
		return DeploymentDraft{}, identity.Principal{}, err
	}
	kind := A5KindTransition
	cleanupWarning := strings.TrimSpace(operation.CleanupWarning) != ""
	switch {
	case operation.Status == entity.InferenceModelDeploymentOperationInterrupted:
		kind = A5KindCancelled
	case cleanupWarning:
		kind = A5KindCleanupWarning
	}
	draft := DeploymentDraft{
		EventID:        w.newID(),
		SiteID:         siteID,
		TenantID:       operation.TenantID,
		OperationID:    operation.ID,
		OperationSeq:   operation.Sequence,
		RegistrationID: operation.ModelID,
		A5Kind:         kind,
		Stage:          string(operation.Stage),
		Outcome:        string(operation.Status),
		FactKind:       factKind,
		ReasonCode:     allowReason(operation.ErrorCode),
		ModelVersion:   operation.RequestedVersion,
		Generation:     0,
		OccurredAt:     time.UnixMilli(operation.UpdatedAt).UTC(),
		Source: DeploymentArtifact{
			CatalogVersionID: operation.Source.CatalogVersionID,
			ImageReference:   operation.Source.ImageReference,
			ImageDigest:      operation.Source.ImageDigest,
			LocalImageID:     operation.Source.LocalImageID,
			ContainerID:      operation.Source.ContainerID,
			ModelVersion:     operation.Source.ModelVersion,
		},
		Target: DeploymentArtifact{
			CatalogVersionID: operation.CatalogVersionID,
			ImageReference:   operation.RequestedImage,
			ImageDigest:      operation.RequestedImageDigest,
			ModelVersion:     operation.RequestedVersion,
		},
		CleanupWarning:  cleanupWarning,
		ApproverSubject: attr.ApproverID,
	}
	if operation.Active != nil {
		draft.Target = DeploymentArtifact{
			CatalogVersionID: firstNonEmpty(operation.Active.CatalogVersionID, operation.CatalogVersionID),
			ImageReference:   operation.Active.ImageReference,
			ImageDigest:      operation.Active.ImageDigest,
			LocalImageID:     operation.Active.LocalImageID,
			ContainerID:      operation.Active.ContainerID,
			ModelVersion:     firstNonEmpty(operation.Active.ModelVersion, operation.RequestedVersion),
			Generation:       operation.Active.Generation,
		}
		draft.ActivationID = operation.Active.ActivationID
		draft.ActivationSeq = operation.Active.ActivationSeq
		draft.Generation = operation.Active.Generation
		draft.ModelName = firstNonEmpty(operation.Active.ModelName, draft.ModelName)
		draft.ModelVersion = firstNonEmpty(operation.Active.ModelVersion, draft.ModelVersion)
	} else if operation.RestoredActivation != nil {
		// Failed upgrade that restored an earlier image: record the restoration
		// activation, never the failed candidate target (A7.3).
		restored := operation.RestoredActivation
		draft.Target = DeploymentArtifact{
			CatalogVersionID: firstNonEmpty(restored.CatalogVersionID, operation.Source.CatalogVersionID),
			ImageReference:   restored.ImageReference,
			ImageDigest:      restored.ImageDigest,
			LocalImageID:     restored.LocalImageID,
			ContainerID:      restored.ContainerID,
			ModelVersion:     firstNonEmpty(restored.ModelVersion, operation.Source.ModelVersion),
			Generation:       restored.Generation,
		}
		draft.ActivationID = restored.ActivationID
		draft.ActivationSeq = restored.ActivationSeq
		draft.Generation = restored.Generation
		draft.ModelName = firstNonEmpty(restored.ModelName, draft.ModelName)
		draft.ModelVersion = firstNonEmpty(restored.ModelVersion, draft.ModelVersion)
	}
	if draft.OccurredAt.IsZero() {
		draft.OccurredAt = w.now()
	}
	principal := principalFromAttr(operation.TenantID, siteID, attr)
	return draft, principal, nil
}

func principalFromAttr(tenantID, siteID string, attr DeploymentAttributionInput) identity.Principal {
	origin := strings.TrimSpace(attr.Origin)
	switch origin {
	case "agent":
		if strings.TrimSpace(attr.DelegatedHuman) != "" {
			return identity.Principal{
				Kind: identity.KindDelegated, Subject: attr.AgentID, ServiceID: attr.AgentID,
				OnBehalfOf: attr.DelegatedHuman, TenantID: tenantID, SiteID: siteID,
			}
		}
		return identity.Principal{
			Kind: identity.KindMachine, Subject: attr.AgentID, ServiceID: attr.AgentID,
			TenantID: tenantID, SiteID: siteID,
		}
	case "automatic":
		return identity.Principal{
			Kind: identity.KindSystem, Subject: firstNonEmpty(attr.AgentID, "system"),
			ServiceID: firstNonEmpty(attr.AgentID, "system"), TenantID: tenantID, SiteID: siteID,
		}
	case "authenticated":
		return identity.Principal{
			Kind: identity.KindUser, Subject: firstNonEmpty(attr.RequestingHuman, attr.EffectivePrincipal),
			TenantID: tenantID, SiteID: siteID,
		}
	default:
		if attr.DelegatedHuman != "" && attr.AgentID != "" {
			return identity.Principal{
				Kind: identity.KindDelegated, Subject: attr.AgentID, ServiceID: attr.AgentID,
				OnBehalfOf: attr.DelegatedHuman, TenantID: tenantID, SiteID: siteID,
			}
		}
		if attr.RequestingHuman != "" || attr.EffectivePrincipal != "" {
			return identity.Principal{
				Kind: identity.KindUser, Subject: firstNonEmpty(attr.RequestingHuman, attr.EffectivePrincipal),
				TenantID: tenantID, SiteID: siteID,
			}
		}
		return identity.Principal{}
	}
}

func allowReason(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	if deploymentReasonCodes[code] {
		return code
	}
	// Unknown codes are dropped rather than remapped to DENIED, which would
	// mislabel non-authorization failures as access denials.
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
