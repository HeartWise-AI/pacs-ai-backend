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

	var (
		joined         error
		afterUpdatedAt time.Time
		afterIntentID  string
		seen           int
	)
	for {
		page, listErr := w.Store.ListActionableIntents(ctx, siteID, actionableIntentPageSize, afterUpdatedAt, afterIntentID)
		if listErr != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.Join(ErrSystemicRecovery, errors.New(apiError.InferenceDeploymentAuditUnavailable))
		}
		if len(page) == 0 {
			break
		}
		for _, intent := range page {
			if err := w.reconcileOne(ctx, w.Operations, intent); err != nil {
				if errors.Is(err, ErrSystemicRecovery) || errors.Is(err, ErrLocalDurability) {
					return err
				}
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
) error {
	switch intent.State {
	case IntentAcknowledged:
		return nil
	case IntentQuarantined:
		// Operator resolution only — never auto-overwrite.
		return nil
	case IntentMedLogAppended:
		ok, err := w.casIntentState(ctx, intent.EventID, IntentMedLogAppended, IntentAcknowledged, "")
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		return nil
	case IntentFirestoreCommitted:
		return w.reconcileAppend(ctx, intent)
	case IntentFirestoreAborted:
		return w.reconcileAborted(ctx, intent)
	case IntentFirestoreUncertain:
		return w.reconcileUncertain(ctx, operations, intent)
	case IntentPersisted:
		return w.reconcilePersisted(ctx, operations, intent)
	default:
		log.Printf("[medlog-deployment] event=reconcile_unknown_state site_id=%s", intent.SiteID)
		return nil
	}
}

func (w *DeploymentWriter) reconcilePersisted(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
) error {
	if IsCorrelationOperationID(intent.OperationID) {
		return w.reconcileCorrelation(ctx, intent)
	}
	if operations == nil {
		return w.markIntentUncertain(ctx, intent)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return w.abortPersistedIntent(ctx, intent)
		}
		return w.markIntentUncertain(ctx, intent)
	}
	if op.TenantID != intent.TenantID {
		return w.quarantineIntent(ctx, intent)
	}
	proven, conflicting, proveErr := w.proveIntentTransition(ctx, operations, intent)
	if proveErr != nil {
		return w.markIntentUncertain(ctx, intent)
	}
	if conflicting {
		return w.quarantineIntent(ctx, intent)
	}
	if proven {
		ok, casErr := w.casIntentState(ctx, intent.EventID, IntentPersisted, IntentFirestoreCommitted, "")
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
		return w.abortPersistedIntent(ctx, intent)
	}
	// Sequence advanced without transition-specific proof — stay uncertain.
	return w.markIntentUncertain(ctx, intent)
}

func (w *DeploymentWriter) reconcileCorrelation(ctx context.Context, intent DeploymentIntent) error {
	// Standalone denials / host observations never touch Firestore operations.
	// Recover the original validated fact; never invent a rejection.
	ok, err := w.casIntentState(ctx, intent.EventID, intent.State, IntentFirestoreCommitted, "")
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
	ok, err := w.casIntentState(ctx, intent.EventID, intent.State, IntentFirestoreAborted, "")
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
	if err := w.appendDocument(ctx, rejected.doc, rejected.digest, rejected.dedupe); err != nil {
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
			// Fall back to fact-key lookup via AppendOutbox resolver path.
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
	if err := w.Store.RetireAbortedIntent(ctx, intent.EventID, rejected.digest, rejected.raw, rejected.dedupe); err != nil {
		if errors.Is(err, ErrIntentStateConflict) {
			return nil
		}
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	w.markSuccess()
	return nil
}

func (w *DeploymentWriter) reconcileUncertain(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
) error {
	if operations == nil {
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			ok, casErr := w.casIntentState(ctx, intent.EventID, IntentFirestoreUncertain, IntentFirestoreAborted, "")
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
		ok, casErr := w.casIntentState(ctx, intent.EventID, IntentFirestoreUncertain, IntentFirestoreCommitted, "")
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
		ok, casErr := w.casIntentState(ctx, intent.EventID, IntentFirestoreUncertain, IntentFirestoreAborted, "")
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
	stored, found, err := w.Store.GetOutboxDigest(ctx, intent.EventID)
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
		if err := w.appendDocument(ctx, &doc, intent.PayloadDigest, intent.DedupeKey); err != nil {
			if errors.Is(err, ErrDuplicateDeploymentFact) {
				stored, found, digErr := w.Store.GetOutboxDigest(ctx, intent.EventID)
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
	ok, err := w.casIntentState(ctx, intent.EventID, intent.State, IntentMedLogAppended, "")
	if err != nil {
		return err
	}
	if !ok {
		// Stale worker lost the race after acknowledgement or quarantine.
		return nil
	}
	ok, err = w.casIntentState(ctx, intent.EventID, IntentMedLogAppended, IntentAcknowledged, "")
	if err != nil {
		return err
	}
	if ok {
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
	var doc Document
	if err := json.Unmarshal(intent.Document, &doc); err != nil || doc.Deployment == nil {
		return false, true, nil
	}
	if receipt.TenantID != intent.TenantID || receipt.Sequence != intent.OperationSeq {
		return false, true, nil
	}
	if receipt.Status != doc.Deployment.Outcome || receipt.Stage != doc.Deployment.Stage {
		return false, true, nil
	}
	if !receiptDigestMatchesIntent(receipt, doc.Deployment, intent.OperationSeq) {
		return false, true, nil
	}
	return true, false, nil
}

func receiptDigestMatchesIntent(
	receipt entity.DeploymentTransitionReceipt,
	payload *DeploymentPayload,
	sequence int64,
) bool {
	if payload == nil {
		return false
	}
	for _, candidate := range candidateTransitionDigests(payload, sequence, receipt.ErrorCode) {
		if candidate == receipt.TransitionDigest {
			return true
		}
	}
	return false
}

func candidateTransitionDigests(payload *DeploymentPayload, sequence int64, receiptErrorCode string) []string {
	requested := ""
	active := ""
	if payload.Target != nil {
		requested = strings.TrimSpace(payload.Target.ImageDigest)
	}
	if payload.Source != nil {
		active = strings.TrimSpace(payload.Source.ImageDigest)
	}
	errorCodes := []string{strings.TrimSpace(payload.ReasonCode), strings.TrimSpace(receiptErrorCode)}
	var out []string
	seen := map[string]bool{}
	add := func(errorCode, req, act string) {
		op := entity.InferenceModelDeploymentOperation{
			Status:               entity.InferenceModelDeploymentOperationStatus(payload.Outcome),
			Stage:                entity.InferenceModelDeploymentOperationStage(payload.Stage),
			ErrorCode:            errorCode,
			RequestedImageDigest: req,
			Sequence:             sequence,
		}
		if act != "" {
			op.Active = &entity.InferenceModelDeployment{ImageDigest: act}
		}
		digest := entity.TransitionDigestFromOperation(op)
		if !seen[digest] {
			seen[digest] = true
			out = append(out, digest)
		}
	}
	for _, errorCode := range errorCodes {
		add(errorCode, requested, "")
		add(errorCode, requested, requested)
		if active != "" {
			add(errorCode, requested, active)
		}
	}
	return out
}

func (w *DeploymentWriter) casIntentState(ctx context.Context, eventID, fromState, toState, errorCode string) (bool, error) {
	ok, err := w.Store.UpdateIntentStateCAS(ctx, eventID, fromState, toState, errorCode)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return false, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return ok, nil
}

func (w *DeploymentWriter) markIntentUncertain(ctx context.Context, intent DeploymentIntent) error {
	ok, err := w.casIntentState(ctx, intent.EventID, intent.State, IntentFirestoreUncertain, ErrCodeFirestoreUncertain)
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
	ok, err := w.casIntentState(ctx, intent.EventID, intent.State, IntentQuarantined, ErrCodeConflictingReplay)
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
	doc.EventID = w.newID()
	doc.ReceivedTime = FormatTime(w.now())
	doc.Deployment.FactKind = FactRejected
	syncDeploymentOutcome(&doc, rejectedOutcome(doc.Deployment.Outcome))
	if err := doc.Validate(w.now()); err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	digest, err := DeploymentPayloadDigest(doc.Deployment)
	if err != nil {
		w.markFailure(ErrCodeValidationRejected)
		return rejectedFact{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	dedupe, err := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, FactRejected)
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

func (w *DeploymentWriter) lookupRejectedOutboxDigest(ctx context.Context, rejected rejectedFact) (string, bool, error) {
	// AppendOutbox already resolves duplicates by fact key; probe via a no-op
	// GetIntent is insufficient. Re-run AppendOutbox classification through store.
	err := w.Store.AppendOutbox(ctx, rejected.doc, rejected.digest, rejected.dedupe)
	if errors.Is(err, ErrDuplicateDeploymentFact) {
		return rejected.digest, true, nil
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
