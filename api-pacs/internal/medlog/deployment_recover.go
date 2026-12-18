package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

const actionableIntentPageSize = 100

// OperationSequenceReader looks up the durable Firestore operation for
// reconciliation. Implementations must not perform Docker or routing side effects.
type OperationSequenceReader interface {
	SelectInferenceModelDeploymentOperation(ctx context.Context, operationID string) (entity.InferenceModelDeploymentOperation, error)
}

// OperationTransitionProver supplies immutable per-sequence commit receipts.
type OperationTransitionProver interface {
	OperationSequenceReader
	SelectDeploymentTransitionReceipt(ctx context.Context, operationID string, sequence int64) (entity.DeploymentTransitionReceipt, error)
}

// ReconcileInterruptedWrites appends missing MedLog evidence for open intents.
// It never repeats Docker commands, route changes, or inference.
// Site-scoped, paginated, and fair across tenants; quarantined rows are excluded.
func (w *DeploymentWriter) ReconcileInterruptedWrites(ctx context.Context) error {
	if err := w.requireConfigured(); err != nil {
		return errors.Join(ErrSystemicRecovery, err)
	}
	if err := w.Store.Healthy(ctx); err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.Join(ErrSystemicRecovery, errors.New(apiError.InferenceDeploymentAuditUnavailable))
	}
	siteID, err := w.siteID()
	if err != nil {
		w.markFailure(ErrCodeSiteRequired)
		return errors.Join(ErrSystemicRecovery, errors.New(apiError.InferenceDeploymentAuditUnavailable))
	}

	now := w.now()
	var (
		joined         error
		afterUpdatedAt time.Time
		afterIntentID  string
		seen           int
		seenEvents     = map[string]struct{}{}
	)
	for {
		page, listErr := w.Store.ListActionableIntents(ctx, siteID, actionableIntentPageSize, afterUpdatedAt, afterIntentID, now)
		if listErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.Join(ErrSystemicRecovery, errors.New(apiError.InferenceDeploymentAuditUnavailable))
		}
		if len(page) == 0 {
			break
		}
		for _, intent := range page {
			if _, already := seenEvents[intent.EventID]; already {
				continue
			}
			seenEvents[intent.EventID] = struct{}{}

			owned, err := w.reconcileOne(ctx, w.Operations, intent, now)
			if err == nil {
				seen++
				continue
			}
			if errors.Is(err, ErrSystemicRecovery) || errors.Is(err, ErrLocalDurability) {
				return err
			}
			if errors.Is(err, ErrWriterLeaseHeld) {
				// Active writer still owns the intent — skip without failing hard.
				continue
			}
			if errors.Is(err, ErrRetriesExhausted) {
				joined = errors.Join(joined, err)
				continue
			}
			// Use only the ownership claimed by THIS worker — never reload and
			// adopt another worker's fencing credentials from the store.
			if scheduleErr := w.scheduleOrExhaustRetry(ctx, owned, now, err); scheduleErr != nil {
				joined = errors.Join(joined, err, scheduleErr)
			} else {
				joined = errors.Join(joined, err)
			}
			seen++
		}
		last := page[len(page)-1]
		afterUpdatedAt = last.UpdatedAt
		afterIntentID = last.IntentID
		if len(page) < actionableIntentPageSize {
			break
		}
	}
	if joined == nil && seen > 0 {
		w.markSuccess()
	}
	return joined
}

func (w *DeploymentWriter) scheduleOrExhaustRetry(ctx context.Context, intent DeploymentIntent, now time.Time, cause error) error {
	// Ownership must be the immutable claim from this recovery pass. Reloading
	// would let a stale worker adopt another worker's fencing token.
	if intent.OwnerID == "" || intent.OwnerID != w.ownerID() || intent.FencingToken <= 0 {
		return ErrStaleFencingToken
	}
	maxRetries := intent.MaxRetries
	if maxRetries <= 0 {
		maxRetries = DefaultMaxRecoveryRetries
	}
	errorCode := w.LastErrorCode()
	if errorCode == "" {
		errorCode = ErrCodeLocalUnavailable
	}
	if intent.RetryCount >= maxRetries {
		if markErr := w.Store.MarkRetriesExhausted(ctx, intent.EventID, ErrCodeRetriesExhausted, intent.OwnerID, intent.FencingToken); markErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.Join(ErrRetriesExhausted, markErr)
		}
		w.markFailure(ErrCodeRetriesExhausted)
		return ErrRetriesExhausted
	}
	if scheduleErr := w.Store.ScheduleRetry(ctx, intent.EventID, now, errorCode, intent.OwnerID, intent.FencingToken); scheduleErr != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return scheduleErr
	}
	_ = cause
	return nil
}

// BlocksUnsafeContinuation reports whether open or quarantined audit state
// forbids Docker recovery or interrupt advancement for this operation.
func (w *DeploymentWriter) BlocksUnsafeContinuation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) (bool, error) {
	if err := w.requireConfigured(); err != nil {
		return true, err
	}
	siteID, err := w.siteID()
	if err != nil {
		return true, err
	}
	blocking, err := w.Store.HasBlockingIntent(ctx, siteID, operation.TenantID, operation.ID)
	if err != nil {
		return true, err
	}
	if blocking {
		return true, nil
	}
	open, err := w.Store.HasOpenIntent(ctx, siteID, operation.TenantID, operation.ID)
	if err != nil {
		return true, err
	}
	return open, nil
}

func (w *DeploymentWriter) reconcileOne(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
	now time.Time,
) (DeploymentIntent, error) {
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return intent, nil
	}
	owned, err := w.ensureRecoveryOwnership(ctx, intent, now)
	if err != nil {
		return owned, err
	}
	intent = owned
	switch intent.State {
	case IntentMedLogAppended:
		ok, err := w.casIntentState(ctx, intent, IntentMedLogAppended, IntentAcknowledged, "")
		if err != nil {
			return intent, err
		}
		if !ok {
			return intent, nil
		}
		_ = w.Store.ReleaseLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken)
		return intent, nil
	case IntentFirestoreCommitted:
		return intent, w.reconcileAppend(ctx, intent)
	case IntentFirestoreAborted:
		return intent, w.reconcileAborted(ctx, intent)
	case IntentFirestoreUncertain:
		return intent, w.reconcileUncertain(ctx, operations, intent, now)
	case IntentPersisted:
		return intent, w.reconcilePersisted(ctx, operations, intent, now)
	default:
		log.Printf("[medlog-deployment] event=reconcile_unknown_state site_id=%s", intent.SiteID)
		return intent, nil
	}
}

func (w *DeploymentWriter) ensureRecoveryOwnership(
	ctx context.Context,
	intent DeploymentIntent,
	now time.Time,
) (DeploymentIntent, error) {
	if intent.OwnerID == w.ownerID() && intent.FencingToken > 0 && !intentLeaseHeld(intent, now) {
		// Same recovery worker reclaiming after expiry — bump fencing.
	} else if intent.OwnerID == w.ownerID() && intentLeaseHeld(intent, now) {
		_, _ = w.Store.RenewWriterLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken, now, w.writerLease())
		return intent, nil
	} else if intentLeaseHeld(intent, now) {
		return intent, ErrWriterLeaseHeld
	}
	claimed, ok, err := w.Store.ClaimRecoveryOwnership(ctx, intent.EventID, w.ownerID(), now, w.writerLease())
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return intent, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !ok {
		return intent, ErrWriterLeaseHeld
	}
	return claimed, nil
}

func (w *DeploymentWriter) foreignLeaseHeld(intent DeploymentIntent, now time.Time) bool {
	return intent.OwnerID != w.ownerID() && intentLeaseHeld(intent, now)
}

func (w *DeploymentWriter) reconcilePersisted(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
	now time.Time,
) error {
	if w.foreignLeaseHeld(intent, now) {
		return ErrWriterLeaseHeld
	}
	if IsCorrelationOperationID(intent.OperationID) {
		return w.reconcileCorrelation(ctx, intent)
	}
	if operations == nil {
		return w.markIntentUncertain(ctx, intent)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			if w.foreignLeaseHeld(intent, now) {
				return ErrWriterLeaseHeld
			}
			return w.abortPersistedIntent(ctx, intent)
		}
		// Transient operation lookup failure: keep intent_persisted and let
		// bounded retry reschedule. Do not append an uncertain fact yet.
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.TenantID != intent.TenantID {
		return w.quarantineIntent(ctx, intent)
	}
	proven, conflicting, proveErr := w.proveIntentTransition(ctx, operations, intent)
	if proveErr != nil {
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if conflicting {
		return w.quarantineIntent(ctx, intent)
	}
	if proven {
		ok, casErr := w.casIntentState(ctx, intent, IntentPersisted, IntentFirestoreCommitted, "")
		if casErr != nil {
			return casErr
		}
		if !ok {
			return nil
		}
		intent.State = IntentFirestoreCommitted
		return w.reconcileAppend(ctx, intent)
	}
	if op.Sequence < intent.OperationSeq {
		if w.foreignLeaseHeld(intent, now) {
			return ErrWriterLeaseHeld
		}
		return w.abortPersistedIntent(ctx, intent)
	}
	// Sequence advanced without transition-specific proof — stay uncertain.
	return w.markIntentUncertain(ctx, intent)
}

func (w *DeploymentWriter) reconcileCorrelation(ctx context.Context, intent DeploymentIntent) error {
	// Standalone denials / host observations never touch Firestore operations.
	// Recover the original validated fact; never invent a rejection.
	ok, err := w.casIntentState(ctx, intent, intent.State, IntentFirestoreCommitted, "")
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	intent.State = IntentFirestoreCommitted
	return w.reconcileAppend(ctx, intent)
}

func (w *DeploymentWriter) abortPersistedIntent(ctx context.Context, intent DeploymentIntent) error {
	ok, err := w.casIntentState(ctx, intent, intent.State, IntentFirestoreAborted, "")
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	intent.State = IntentFirestoreAborted
	return w.reconcileAborted(ctx, intent)
}

func (w *DeploymentWriter) reconcileAborted(ctx context.Context, intent DeploymentIntent) error {
	rejected, err := w.buildRejectedFromIntent(intent)
	if err != nil {
		return err
	}
	if err := w.appendDocument(ctx, rejected.doc, rejected.digest, rejected.dedupe, &intent); err != nil {
		if errors.Is(err, ErrOutboxEvidenceMissing) {
			w.markFailure(ErrCodeOutboxEvidence)
			return err
		}
		if !errors.Is(err, ErrDuplicateDeploymentFact) {
			return err
		}
		// Duplicate-key alone is not proof — verify digest identity.
		stored, found, digErr := w.Store.GetOutboxDigest(ctx, rejected.doc.EventID)
		if digErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if !found || stored != rejected.digest {
			if !found {
				stored, found, digErr = w.lookupRejectedOutboxDigest(ctx, rejected)
				if digErr != nil {
					return digErr
				}
			}
			if !found || stored != rejected.digest {
				return w.quarantineIntent(ctx, intent)
			}
		}
	}
	if err := w.Store.RetireAbortedIntent(ctx, intent.EventID, rejected.digest, rejected.raw, rejected.dedupe, intent.OwnerID, intent.FencingToken); err != nil {
		if errors.Is(err, ErrIntentStateConflict) {
			return nil
		}
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	_ = w.Store.ReleaseLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken)
	w.markSuccess()
	return nil
}

func (w *DeploymentWriter) reconcileUncertain(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
	now time.Time,
) error {
	if w.foreignLeaseHeld(intent, now) {
		return ErrWriterLeaseHeld
	}
	if operations == nil {
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			if w.foreignLeaseHeld(intent, now) {
				return ErrWriterLeaseHeld
			}
			ok, casErr := w.casIntentState(ctx, intent, IntentFirestoreUncertain, IntentFirestoreAborted, "")
			if casErr != nil {
				return casErr
			}
			if !ok {
				return nil
			}
			intent.State = IntentFirestoreAborted
			return w.reconcileAborted(ctx, intent)
		}
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.TenantID != intent.TenantID {
		return w.quarantineIntent(ctx, intent)
	}
	proven, conflicting, proveErr := w.proveIntentTransition(ctx, operations, intent)
	if proveErr != nil {
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if conflicting {
		return w.quarantineIntent(ctx, intent)
	}
	if proven {
		ok, casErr := w.casIntentState(ctx, intent, IntentFirestoreUncertain, IntentFirestoreCommitted, "")
		if casErr != nil {
			return casErr
		}
		if !ok {
			return nil
		}
		intent.State = IntentFirestoreCommitted
		return w.reconcileAppend(ctx, intent)
	}
	if op.Sequence < intent.OperationSeq {
		if w.foreignLeaseHeld(intent, now) {
			return ErrWriterLeaseHeld
		}
		ok, casErr := w.casIntentState(ctx, intent, IntentFirestoreUncertain, IntentFirestoreAborted, "")
		if casErr != nil {
			return casErr
		}
		if !ok {
			return nil
		}
		intent.State = IntentFirestoreAborted
		return w.reconcileAborted(ctx, intent)
	}
	// Later sequence without proof of this transition — keep uncertain.
	w.markFailure(ErrCodeFirestoreUncertain)
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (w *DeploymentWriter) reconcileAppend(ctx context.Context, intent DeploymentIntent) error {
	factKind := intent.FactKind
	if factKind == "" {
		factKind = FactCommitted
	}
	evidenceID := DeploymentEvidenceEventID(intent.EventID, factKind)
	stored, found, err := w.Store.GetOutboxDigest(ctx, evidenceID)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if found {
		if stored != intent.PayloadDigest {
			return w.quarantineIntent(ctx, intent)
		}
	} else {
		var doc Document
		if err := json.Unmarshal(intent.Document, &doc); err != nil {
			w.markFailure(ErrCodeValidationRejected)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		doc.EventID = evidenceID
		if err := w.appendDocument(ctx, &doc, intent.PayloadDigest, intent.DedupeKey, &intent); err != nil {
			if errors.Is(err, ErrOutboxEvidenceMissing) {
				w.markFailure(ErrCodeOutboxEvidence)
				return err
			}
			if errors.Is(err, ErrDuplicateDeploymentFact) {
				stored, found, digErr := w.Store.GetOutboxDigest(ctx, evidenceID)
				if digErr != nil {
					w.markFailure(ErrCodeLocalUnavailable)
					return errors.New(apiError.InferenceDeploymentAuditUnavailable)
				}
				if !found || stored != intent.PayloadDigest {
					return w.quarantineIntent(ctx, intent)
				}
			} else {
				return err
			}
		}
	}
	ok, err := w.casIntentState(ctx, intent, intent.State, IntentMedLogAppended, "")
	if err != nil {
		return err
	}
	if !ok {
		// Stale worker lost the race after acknowledgement or quarantine.
		return nil
	}
	ok, err = w.casIntentState(ctx, intent, IntentMedLogAppended, IntentAcknowledged, "")
	if err != nil {
		return err
	}
	if ok {
		_ = w.Store.ReleaseLease(ctx, intent.EventID, intent.OwnerID, intent.FencingToken)
		w.markSuccess()
	}
	return nil
}

func (w *DeploymentWriter) proveIntentTransition(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
) (proven bool, conflicting bool, err error) {
	prover, ok := operations.(OperationTransitionProver)
	if !ok {
		// Without receipts we cannot prove transition identity.
		return false, false, nil
	}
	receipt, receiptErr := prover.SelectDeploymentTransitionReceipt(ctx, intent.OperationID, intent.OperationSeq)
	if receiptErr != nil {
		if receiptErr.Error() == apiError.MissingRecord {
			return false, false, nil
		}
		return false, false, receiptErr
	}
	wantDigest := strings.TrimSpace(intent.TransitionDigest)
	gotDigest := strings.TrimSpace(receipt.TransitionDigest)
	if wantDigest == "" || gotDigest == "" {
		return false, true, nil
	}
	if receipt.OperationID != intent.OperationID ||
		receipt.TenantID != intent.TenantID ||
		receipt.Sequence != intent.OperationSeq ||
		gotDigest != wantDigest {
		return false, true, nil
	}
	return true, false, nil
}

func (w *DeploymentWriter) casIntentState(ctx context.Context, intent DeploymentIntent, fromState, toState, errorCode string) (bool, error) {
	ok, err := w.Store.UpdateIntentStateCAS(ctx, intent.EventID, fromState, toState, errorCode, intent.OwnerID, intent.FencingToken)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return false, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return ok, nil
}

func (w *DeploymentWriter) markIntentUncertain(ctx context.Context, intent DeploymentIntent) error {
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		w.markFailure(ErrCodeUnsafeContinuation)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ok, err := w.casIntentState(ctx, intent, intent.State, IntentFirestoreUncertain, ErrCodeFirestoreUncertain)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := w.appendUncertainFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
		return err
	}
	w.markFailure(ErrCodeFirestoreUncertain)
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

func (w *DeploymentWriter) quarantineIntent(ctx context.Context, intent DeploymentIntent) error {
	if intent.OwnerID != "" && intent.OwnerID != w.ownerID() {
		w.markFailure(ErrCodeLeaseHeld)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ok, err := w.casIntentState(ctx, intent, intent.State, IntentQuarantined, ErrCodeConflictingReplay)
	if err != nil {
		return err
	}
	if ok {
		_ = w.Store.IncrementQuarantine(ctx, intent.SiteID, ErrCodeConflictingReplay)
	}
	w.markFailure(ErrCodeConflictingReplay)
	return errors.New(apiError.InferenceDeploymentAuditUnavailable)
}

type rejectedFact struct {
	doc    *Document
	raw    []byte
	digest string
	dedupe string
}

func (w *DeploymentWriter) buildRejectedFromIntent(intent DeploymentIntent) (rejectedFact, error) {
	var doc Document
	if err := json.Unmarshal(intent.Document, &doc); err != nil || doc.Deployment == nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	// Fact-kind-scoped event identity: stable across crash/replay, never collides
	// with uncertain or committed evidence for the same intent.
	doc.EventID = DeploymentEvidenceEventID(intent.EventID, FactRejected)
	doc.ReceivedTime = FormatTime(w.now())
	doc.Deployment.FactKind = FactRejected
	syncDeploymentOutcome(&doc, rejectedOutcome(doc.Deployment.Outcome))
	bindAttemptIdentity(&doc, intent.AttemptID)
	if err := doc.Validate(w.now()); err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentAttemptDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, FactRejected, intent.AttemptID)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	raw, err := json.Marshal(&doc)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return rejectedFact{doc: &doc, raw: raw, digest: digest, dedupe: dedupe}, nil
}

// bindAttemptIdentity stamps attempt_id into sealed rejected/uncertain evidence
// so digests differ across retries without changing committed transition identity.
func bindAttemptIdentity(doc *Document, attemptID string) {
	if doc == nil || doc.Deployment == nil {
		return
	}
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return
	}
	if doc.Deployment.Legacy == nil {
		doc.Deployment.Legacy = &LegacyProvenance{}
	}
	doc.Deployment.Legacy.LegacyEventID = attemptID
	if doc.Deployment.Legacy.LegacySchema == "" {
		doc.Deployment.Legacy.LegacySchema = "medlog.attempt_id/1"
	}
}

func (w *DeploymentWriter) lookupRejectedOutboxDigest(ctx context.Context, rejected rejectedFact) (string, bool, error) {
	// AppendOutbox already resolves duplicates by fact key; probe via a no-op
	// GetIntent is insufficient. Re-run AppendOutbox classification through store.
	err := w.Store.AppendOutbox(ctx, rejected.doc, rejected.digest, rejected.dedupe)
	if errors.Is(err, ErrDuplicateDeploymentFact) {
		return rejected.digest, true, nil
	}
	if errors.Is(err, ErrOutboxEvidenceMissing) {
		w.markFailure(ErrCodeOutboxEvidence)
		return "", false, err
	}
	if errors.Is(err, ErrConflictingReplay) {
		return "", true, nil
	}
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return "", false, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return rejected.digest, true, nil
}
