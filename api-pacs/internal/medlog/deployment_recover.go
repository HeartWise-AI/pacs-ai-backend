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
		if err := w.appendRejectedFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
			return err
		}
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
	if IsCorrelationOperationID(intent.OperationID) {
		// Correlation facts never land in Firestore operations; abort locally.
		return w.abortPersistedIntent(ctx, intent)
	}
	if operations == nil {
		// Fail closed: never invent an abort without probing Firestore.
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreUncertain, ErrCodeFirestoreUncertain); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if err := w.appendUncertainFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
			return err
		}
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	op, err := operations.SelectInferenceModelDeploymentOperation(ctx, intent.OperationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return w.abortPersistedIntent(ctx, intent)
		}
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreUncertain, ErrCodeFirestoreUncertain); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if err := w.appendUncertainFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
			return err
		}
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.TenantID != intent.TenantID {
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentQuarantined, ErrCodeConflictingReplay); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if err := w.Store.IncrementQuarantine(ctx, intent.SiteID, ErrCodeConflictingReplay); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.Sequence >= intent.OperationSeq {
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreCommitted, ""); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return w.reconcileAppend(ctx, intent)
	}
	return w.abortPersistedIntent(ctx, intent)
}

func (w *DeploymentWriter) abortPersistedIntent(ctx context.Context, intent DeploymentIntent) error {
	if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, ""); err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.appendRejectedFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
		return err
	}
	return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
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
			if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, ""); err != nil {
				w.markFailure(ErrCodeLocalUnavailable)
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
			if err := w.appendRejectedFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
				return err
			}
			return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
		}
		w.markFailure(ErrCodeFirestoreUncertain)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.TenantID != intent.TenantID {
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentQuarantined, ErrCodeConflictingReplay); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if err := w.Store.IncrementQuarantine(ctx, intent.SiteID, ErrCodeConflictingReplay); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		w.markFailure(ErrCodeConflictingReplay)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if op.Sequence >= intent.OperationSeq {
		if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreCommitted, ""); err != nil {
			w.markFailure(ErrCodeLocalUnavailable)
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return w.reconcileAppend(ctx, intent)
	}
	if err := w.Store.UpdateIntentState(ctx, intent.EventID, IntentFirestoreAborted, ""); err != nil {
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.appendRejectedFromIntent(ctx, intent); err != nil && !errors.Is(err, ErrDuplicateDeploymentFact) {
		return err
	}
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
		w.markFailure(ErrCodeLocalUnavailable)
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return w.Store.UpdateIntentState(ctx, intent.EventID, IntentAcknowledged, "")
}
