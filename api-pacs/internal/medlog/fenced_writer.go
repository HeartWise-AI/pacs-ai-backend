package medlog

import (
	"context"
	"errors"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// WriterGate checks whether the selected deployment audit writer may mutate.
type WriterGate interface {
	AssertWriterAllowed(ctx context.Context, selection string) error
}

// FencedDeploymentWriter wraps DeploymentWriter and refuses writes unless the
// cutover gate is active for MedLog.
type FencedDeploymentWriter struct {
	Writer    *DeploymentWriter
	Gate      WriterGate
	Selection string
}

func (w *FencedDeploymentWriter) RequireAvailable() error {
	if w == nil || w.Writer == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := w.assertAllowed(context.Background()); err != nil {
		return err
	}
	return w.Writer.RequireAvailable()
}

func (w *FencedDeploymentWriter) assertAllowed(ctx context.Context) error {
	if w.Gate == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	selection := w.Selection
	if selection == "" {
		selection = WriterMedLog
	}
	return w.Gate.AssertWriterAllowed(ctx, selection)
}

func (w *FencedDeploymentWriter) PrepareTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAttributionInput,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.PrepareTransition(ctx, operation, attr)
}

func (w *FencedDeploymentWriter) AbortTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.AbortTransition(ctx, operation)
}

func (w *FencedDeploymentWriter) MarkUncertain(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.MarkUncertain(ctx, operation)
}

func (w *FencedDeploymentWriter) ReconcileInterruptedWrites(ctx context.Context) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.RecoveryPass(ctx)
}

func (w *FencedDeploymentWriter) BlocksUnsafeContinuation(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
) (bool, error) {
	if err := w.assertAllowed(ctx); err != nil {
		return true, err
	}
	return w.Writer.BlocksUnsafeContinuation(ctx, operation)
}

func (w *FencedDeploymentWriter) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAttributionInput,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.RecordTransition(ctx, operation, attr)
}

func (w *FencedDeploymentWriter) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAttributionInput,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.RecordDenied(ctx, tenantID, registrationID, reasonCode, attr)
}

func (w *FencedDeploymentWriter) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed)
}

// RecoveryPass exposes the underlying writer's recovery for background loops.
func (w *FencedDeploymentWriter) RecoveryPass(ctx context.Context) error {
	if err := w.assertAllowed(ctx); err != nil {
		return err
	}
	return w.Writer.RecoveryPass(ctx)
}

// Underlying returns the wrapped writer for lifecycle hooks that need it.
func (w *FencedDeploymentWriter) Underlying() *DeploymentWriter {
	if w == nil {
		return nil
	}
	return w.Writer
}
