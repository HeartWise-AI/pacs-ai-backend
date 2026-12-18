package deploymentaudit

import (
	"context"
	"errors"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// WriterGate checks whether A5 appends are still allowed for the site.
type WriterGate interface {
	AssertWriterAllowed(ctx context.Context, selection string) error
}

// FencedRecorder wraps Recorder and refuses A5 appends once cutover quiesces
// or activates MedLog for the site.
type FencedRecorder struct {
	Recorder  *Recorder
	Gate      WriterGate
	Selection string
}

func (r *FencedRecorder) RequireAvailable() error {
	if r == nil || r.Recorder == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := r.assertAllowed(context.Background()); err != nil {
		return err
	}
	return r.Recorder.RequireAvailable()
}

func (r *FencedRecorder) assertAllowed(ctx context.Context) error {
	if r.Gate == nil {
		return nil
	}
	selection := r.Selection
	if selection == "" {
		selection = "a5"
	}
	return r.Gate.AssertWriterAllowed(ctx, selection)
}

func (r *FencedRecorder) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr Attribution,
) error {
	if err := r.assertAllowed(ctx); err != nil {
		return err
	}
	return r.Recorder.RecordTransition(ctx, operation, attr)
}

func (r *FencedRecorder) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr Attribution,
) error {
	if err := r.assertAllowed(ctx); err != nil {
		return err
	}
	return r.Recorder.RecordDenied(ctx, tenantID, registrationID, reasonCode, attr)
}

func (r *FencedRecorder) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed ArtifactIdentity,
) error {
	if err := r.assertAllowed(ctx); err != nil {
		return err
	}
	return r.Recorder.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed)
}
