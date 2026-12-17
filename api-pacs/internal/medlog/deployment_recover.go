package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"log"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// OperationSequenceReader looks up the durable Firestore operation sequence for
// reconciliation. Implementations must not perform Docker or routing side effects.
type OperationSequenceReader interface {
	SelectInferenceModelDeploymentOperation(ctx context.Context, operationID string) (entity.InferenceModelDeploymentOperation, error)
}

// ReconcileInterruptedWrites appends missing MedLog evidence for open intents.
// It never repeats Docker commands, route changes, or inference.
func (w *DeploymentWriter) ReconcileInterruptedWrites(ctx context.Context) error {
	if err := w.requireConfigured(); err != nil {
		return err
	}
	open, err := w.Store.ListOpenIntents(ctx, 200)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	var joined error
	for _, intent := range open {
		if err := w.reconcileOne(ctx, w.Operations, intent); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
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
		return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
	case IntentFirestoreCommitted:
		return w.reconcileAppend(ctx, intent)
	case IntentFirestoreAborted:
		_ = w.appendRejectedFromIntent(ctx, intent)
		return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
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
	if operations == nil || IsCorrelationOperationID(intent.OperationID) {
		// No FS probe available: abort rather than invent a commit.
		_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, "")
		_ = w.appendRejectedFromIntent(ctx, intent)
		return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		// Missing operation means the mutation never landed — abort.
		// Other read failures are uncertain and block unsafe continuation.
		if err.Error() == apiError.MissingRecord {
			_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, "")
			_ = w.appendRejectedFromIntent(ctx, intent)
			return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
		}
		_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreUncertain, ErrCodeFirestoreUncertain)
		_ = w.appendUncertainFromIntent(ctx, intent)
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.TenantID != intent.TenantID {
		_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentQuarantined, ErrCodeConflictingReplay)
		_ = w.Store.IncrementQuarantine(ctx, intent.SiteID, ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.Sequence >= intent.OperationSeq {
		_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreCommitted, "")
		return w.reconcileAppend(ctx, intent)
	}
	// Firestore never reached this sequence — abort; do not invent success.
	_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, "")
	_ = w.appendRejectedFromIntent(ctx, intent)
	return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
}

func (w *DeploymentWriter) reconcileUncertain(
	ctx context.Context,
	operations OperationSequenceReader,
	intent DeploymentIntent,
) error {
	if operations == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.Sequence >= intent.OperationSeq {
		_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreCommitted, "")
		return w.reconcileAppend(ctx, intent)
	}
	_ = w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, "")
	_ = w.appendRejectedFromIntent(ctx, intent)
	return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
}

func (w *DeploymentWriter) reconcileAppend(ctx context.Context, intent DeploymentIntent) error {
	exists, err := w.Store.OutboxExists(ctx, intent.EventID)
	if err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !exists {
		var doc Document
		if err := json.Unmarshal(intent.Document, &doc); err != nil {
			w.markFailure(ErrCodeValidationRejected)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if err := w.appendDocument(ctx, &doc, intent.PayloadDigest, intent.DedupeKey); err != nil {
			return err
		}
	}
	if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentMedLogAppended, ""); err != nil {
		return err
	}
	return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
}
