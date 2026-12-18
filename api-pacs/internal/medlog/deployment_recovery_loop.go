package medlog

import (
	"context"
	"log"
	"time"
)

// RunRecovery repeatedly reconciles expired leases and due retries until ctx
// is cancelled. Passes are single-flight and never invoke Docker, routing, or
// inference. A5 deployments do not start this loop.
func (w *DeploymentWriter) RunRecovery(ctx context.Context, interval time.Duration) {
	if w == nil || w.Store == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultRecoveryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.recoveryPass(ctx)
		}
	}
}

// RecoveryPass runs one bounded reconcile if no other pass is in flight.
// Exported for fake-clock tests.
func (w *DeploymentWriter) RecoveryPass(ctx context.Context) error {
	return w.recoveryPass(ctx)
}

func (w *DeploymentWriter) recoveryPass(ctx context.Context) error {
	if !w.recovering.CompareAndSwap(false, true) {
		return nil
	}
	defer w.recovering.Store(false)
	err := w.ReconcileInterruptedWrites(ctx)
	if err != nil {
		log.Printf("[medlog-deployment] event=recovery_pass_incomplete site_id=%s", w.SiteID)
	}
	return err
}
