package deploymentaudit

import (
	"context"
	"log"
	"time"
)

// Indexer creates one document with a fixed ID. created=false with no error
// means the document already existed, so a resend is idempotent.
type Indexer interface {
	CreateDocument(ctx context.Context, index, id string, body []byte) (created bool, err error)
}

// Worker forwards sealed outbox rows to the independently protected site log.
type Worker struct {
	Store   Store
	Indexer Indexer
	// Index overrides IndexName when set (tests).
	Index string
	Batch int
	Now   func() time.Time
}

func (worker *Worker) batch() int {
	if worker.Batch > 0 {
		return worker.Batch
	}
	return 100
}

func (worker *Worker) index() string {
	if worker.Index != "" {
		return worker.Index
	}
	return IndexName
}

// Run ships every interval until ctx ends.
func (worker *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := worker.Step(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[deployment-audit] %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Step ships one batch of unshipped events in outbox order.
func (worker *Worker) Step(ctx context.Context) (shipped int, err error) {
	if worker == nil || worker.Store == nil || worker.Indexer == nil {
		return 0, nil
	}
	rows, err := worker.Store.ListUnshipped(ctx, worker.batch())
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		_, shipErr := worker.Indexer.CreateDocument(ctx, worker.index(), row.EventID, row.Document)
		if shipErr != nil {
			_ = worker.Store.MarkShipAttempt(ctx, row.Seq, shipErr.Error())
			return shipped, shipErr
		}
		if markErr := worker.Store.MarkShipped(ctx, row.Seq); markErr != nil {
			return shipped, markErr
		}
		shipped++
	}
	return shipped, nil
}
