package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Indexer creates one document with a fixed ID. It reports created=false,
// with no error, when a document with that ID already exists, so a resend
// is accepted without a duplicate.
type Indexer interface {
	CreateDocument(ctx context.Context, index, id string, body []byte) (created bool, err error)
}

// IndexPrefix names the per-tenant data streams.
const IndexPrefix = "medlog-events-"

var indexUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// IndexName is the data stream of a tenant.
func IndexName(tenantID string) string {
	name := indexUnsafe.ReplaceAllString(strings.ToLower(strings.TrimSpace(tenantID)), "-")
	return IndexPrefix + strings.Trim(name, "-_")
}

// Worker chains and ships outbox events.
type Worker struct {
	DB      *sqlx.DB
	Indexer Indexer
	// Archive, when set, writes each finished day to write-once files.
	Archive *Archive
	// Batch bounds the events handled per step (default 500).
	Batch int
	Now   func() time.Time
}

// workerLock is the advisory lock that keeps one chainer per database.
const workerLock = 0x6d65646c6f67 // "medlog"

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) batch() int {
	if w.Batch > 0 {
		return w.Batch
	}
	return 500
}

// Run chains and ships every interval until ctx ends.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, _, err := w.Step(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[medlog] %v", err)
		}
		if w.Archive != nil {
			if err := w.Archive.Run(ctx, w.DB, w.now()); err != nil && ctx.Err() == nil {
				log.Printf("[medlog] archive: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Step chains then ships one batch; it returns how many events it chained
// and shipped.
func (w *Worker) Step(ctx context.Context) (chained, shipped int, err error) {
	chained, err = w.Chain(ctx)
	if err != nil {
		return chained, 0, fmt.Errorf("chain: %w", err)
	}
	shipped, err = w.Ship(ctx)
	if err != nil {
		return chained, shipped, fmt.Errorf("ship: %w", err)
	}
	return chained, shipped, nil
}

type head struct {
	seq  int64
	hash string
	new  bool
}

// Chain pseudonymises the next unchained events and links them into their
// tenant's chain, in outbox order, in one transaction. An event that does
// not validate is set aside (rejected_at, last_error) and the chain goes on.
func (w *Worker) Chain(ctx context.Context) (int, error) {
	tx, err := w.DB.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var locked bool
	if err := tx.GetContext(ctx, &locked, `SELECT pg_try_advisory_xact_lock($1)`, workerLock); err != nil {
		return 0, err
	}
	if !locked {
		return 0, nil
	}
	var rows []OutboxRow
	if err := tx.SelectContext(ctx, &rows, `
		SELECT seq, event_id::text AS event_id, tenant_id, event_type, run_id,
		       parent_event_id::text AS parent_event_id, event_time, COALESCE(source, '{}'::jsonb) AS source
		  FROM medlog_outbox
		 WHERE hash IS NULL AND rejected_at IS NULL
		 ORDER BY seq
		 LIMIT $1`, w.batch()); err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	heads := map[string]*head{}
	received := w.now()
	chained := 0
	for _, row := range rows {
		h, ok := heads[row.TenantID]
		if !ok {
			h = &head{}
			err := tx.QueryRowxContext(ctx, `SELECT last_seq, last_hash FROM medlog_chain WHERE tenant_id = $1 FOR UPDATE`, row.TenantID).Scan(&h.seq, &h.hash)
			if errors.Is(err, sql.ErrNoRows) {
				h = &head{seq: 0, hash: GenesisHash, new: true}
			} else if err != nil {
				return 0, err
			}
			heads[row.TenantID] = h
		}
		document, err := buildOutboxDocument(row, received)
		if err == nil && document.ParentEventID != "" {
			err = parentInChain(ctx, tx, row)
		}
		if err != nil {
			errText := truncate(err.Error())
			if row.EventType == Deployment {
				// Deployment sealing failures store an allowlisted code only.
				errText = ErrCodeValidationRejected
			}
			if _, uerr := tx.ExecContext(ctx, `UPDATE medlog_outbox SET rejected_at = now(), last_error = $2 WHERE seq = $1`, row.Seq, errText); uerr != nil {
				return 0, uerr
			}
			if row.EventType == Deployment {
				log.Printf("[medlog] deployment event set aside reason_code=%s", ErrCodeValidationRejected)
			} else {
				log.Printf("[medlog] event %s set aside: %v", row.EventID, err)
			}
			continue
		}
		raw, err := Seal(document, h.seq+1, h.hash)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE medlog_outbox
			   SET chain_seq = $2, prev_hash = $3, hash = $4, document = $5, received_time = $6, source = NULL
			 WHERE seq = $1`, row.Seq, document.Chain.Seq, document.Chain.PrevHash, document.Chain.Hash, string(raw), received); err != nil {
			return 0, err
		}
		h.seq, h.hash = document.Chain.Seq, document.Chain.Hash
		chained++
	}
	for tenant, h := range heads {
		if h.seq == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO medlog_chain (tenant_id, last_seq, last_hash, updated_at) VALUES ($1, $2, $3, now())
			ON CONFLICT (tenant_id) DO UPDATE SET last_seq = EXCLUDED.last_seq, last_hash = EXCLUDED.last_hash, updated_at = now()`,
			tenant, h.seq, h.hash); err != nil {
			return 0, err
		}
	}
	return chained, tx.Commit()
}

// buildOutboxDocument turns an unchained outbox row into a document ready to seal.
// Deployment rows carry a validated BuildDeployment document in source.
func buildOutboxDocument(row OutboxRow, received time.Time) (*Document, error) {
	if row.EventType == Deployment {
		return buildDeploymentOutboxDocument(row, received)
	}
	return Build(row, received)
}

func buildDeploymentOutboxDocument(row OutboxRow, received time.Time) (*Document, error) {
	if len(row.Source) == 0 {
		return nil, invalid("deployment outbox source is required")
	}
	var document Document
	if err := json.Unmarshal(row.Source, &document); err != nil {
		return nil, invalid("unreadable deployment source")
	}
	if document.EventType != Deployment || document.Deployment == nil {
		return nil, invalid("deployment outbox source is invalid")
	}
	if document.EventID != "" && !strings.EqualFold(document.EventID, row.EventID) {
		return nil, invalid("deployment event_id does not match outbox row")
	}
	if document.TenantID != "" && document.TenantID != row.TenantID {
		return nil, invalid("deployment tenant_id does not match outbox row")
	}
	if document.EventID == "" {
		document.EventID = strings.ToLower(row.EventID)
	}
	if document.TenantID == "" {
		document.TenantID = row.TenantID
	}
	if document.ReceivedTime == "" {
		document.ReceivedTime = FormatTime(received.UTC())
	}
	if err := document.Validate(received); err != nil {
		return nil, err
	}
	return &document, nil
}

// parentInChain makes sure a parent is in the same tenant and was not set aside.
func parentInChain(ctx context.Context, tx *sqlx.Tx, row OutboxRow) error {
	var tenant string
	var rejected bool
	err := tx.QueryRowxContext(ctx, `SELECT tenant_id, rejected_at IS NOT NULL FROM medlog_outbox WHERE event_id = $1::uuid`, *row.ParentEventID).Scan(&tenant, &rejected)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: parent event not found", ErrInvalid)
	case err != nil:
		return err
	case tenant != row.TenantID:
		return fmt.Errorf("%w: parent event belongs to another tenant", ErrInvalid)
	case rejected:
		return fmt.Errorf("%w: parent event was set aside", ErrInvalid)
	}
	return nil
}

type shipRow struct {
	Seq      int64  `db:"seq"`
	EventID  string `db:"event_id"`
	TenantID string `db:"tenant_id"`
	Document []byte `db:"document"`
}

// Ship sends chained events to Elasticsearch, oldest first. A document that
// already exists counts as shipped. A failure is recorded and retried on the
// next step.
func (w *Worker) Ship(ctx context.Context) (int, error) {
	if w.Indexer == nil {
		return 0, errors.New("no indexer")
	}
	var rows []shipRow
	if err := w.DB.SelectContext(ctx, &rows, `
		SELECT seq, event_id::text AS event_id, tenant_id, document::text AS document
		  FROM medlog_outbox
		 WHERE hash IS NOT NULL AND shipped_at IS NULL
		 ORDER BY seq
		 LIMIT $1`, w.batch()); err != nil {
		return 0, err
	}
	shipped := 0
	var firstErr error
	for _, row := range rows {
		_, err := w.Indexer.CreateDocument(ctx, IndexName(row.TenantID), row.EventID, row.Document)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("event %s: %w", row.EventID, err)
			}
			if _, uerr := w.DB.ExecContext(ctx, `UPDATE medlog_outbox SET attempts = attempts + 1, last_error = $2 WHERE seq = $1`, row.Seq, truncate(err.Error())); uerr != nil {
				return shipped, uerr
			}
			continue
		}
		if _, err := w.DB.ExecContext(ctx, `UPDATE medlog_outbox SET shipped_at = now(), attempts = attempts + 1, last_error = NULL WHERE seq = $1`, row.Seq); err != nil {
			return shipped, err
		}
		shipped++
	}
	return shipped, firstErr
}

func truncate(value string) string {
	if len(value) > 500 {
		return value[:500]
	}
	return value
}

// Recorder writes events that do not come from a job (direct /predict calls)
// to the outbox.
type Recorder struct {
	DB *sqlx.DB
}

// RecordExecution logs one finished model execution: an inference-start at
// started and a human-output (status completed or failed) at finished, under
// a new run_id. It returns the run_id.
func (r *Recorder) RecordExecution(ctx context.Context, tenantID string, source Source, started, finished time.Time) (string, error) {
	if r == nil || r.DB == nil {
		return "", errors.New("medlog: no database")
	}
	if strings.TrimSpace(tenantID) == "" {
		return "", invalid("tenant_id is required")
	}
	status := source.Status
	source.Status = ""
	startSource, err := json.Marshal(source)
	if err != nil {
		return "", err
	}
	source.Status = status
	endSource, err := json.Marshal(source)
	if err != nil {
		return "", err
	}
	tx, err := r.DB.BeginTxx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var runID, startID string
	if err := tx.QueryRowxContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, event_time, source)
		VALUES ($1, 'inference-start', 'predict-' || gen_random_uuid()::text, $2, $3::jsonb)
		RETURNING run_id, event_id::text`, tenantID, started, string(startSource)).Scan(&runID, &startID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source)
		VALUES ($1, 'human-output', $2, $3::uuid, $4, $5::jsonb)`, tenantID, runID, startID, finished, string(endSource)); err != nil {
		return "", err
	}
	return runID, tx.Commit()
}

// Run-id prefixes of the executions api-pacs logs itself.
const (
	// RunPrefixDirectPredict starts the run_id of a direct /predict call.
	RunPrefixDirectPredict = "predict-"
	// RunPrefixGateway starts the run_id of a call through the internal
	// inference gateway (/internal/v1/inference/predict).
	RunPrefixGateway = "gw-"
)

// Execution is a model execution logged in two steps: its inference-start
// before the model is called, its human-output once the model has answered.
type Execution struct {
	TenantID     string
	RunID        string
	StartEventID string
}

// StartExecution logs an inference-start at started under a new run_id
// <runPrefix><uuid>, before the model is called, so an execution whose
// process dies is still in the log. A non-empty parentEventID makes it a
// child of that event (a gateway call made for a study-service job).
func (r *Recorder) StartExecution(ctx context.Context, tenantID, runPrefix, parentEventID string, source Source, started time.Time) (Execution, error) {
	if r == nil || r.DB == nil {
		return Execution{}, errors.New("medlog: no database")
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return Execution{}, invalid("tenant_id is required")
	}
	if runPrefix != RunPrefixDirectPredict && runPrefix != RunPrefixGateway {
		return Execution{}, invalid("run prefix %q", runPrefix)
	}
	source.Status = ""
	var parent *string
	if id := strings.TrimSpace(parentEventID); id != "" {
		parent = &id
	}
	execution := Execution{TenantID: tenantID}
	if err := r.DB.QueryRowxContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source)
		VALUES ($1, 'inference-start', $2 || gen_random_uuid()::text, $3::uuid, $4, $5::jsonb)
		RETURNING run_id, event_id::text`, tenantID, runPrefix, parent, started, string(encodeJSON(source))).
		Scan(&execution.RunID, &execution.StartEventID); err != nil {
		return Execution{}, err
	}
	return execution, nil
}

// FinishExecution logs the human-output of a started execution at finished,
// with source.Status (completed or failed).
func (r *Recorder) FinishExecution(ctx context.Context, execution Execution, source Source, finished time.Time) error {
	if r == nil || r.DB == nil {
		return errors.New("medlog: no database")
	}
	if execution.TenantID == "" || execution.RunID == "" || execution.StartEventID == "" {
		return invalid("execution was not started")
	}
	_, err := r.DB.ExecContext(ctx, `
		INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source)
		VALUES ($1, 'human-output', $2, $3::uuid, $4, $5::jsonb)`,
		execution.TenantID, execution.RunID, execution.StartEventID, finished, string(encodeJSON(source)))
	return err
}

// StudyServiceRun finds how a study-service job is logged: under the api-pacs
// execution that dispatched it, else as the study-service run ss:<job>. It
// returns that run and its latest inference-start, or empty strings when the
// job is not in the log (yet: study-service ships its events later).
func (r *Recorder) StudyServiceRun(ctx context.Context, tenantID, jobID string) (runID, startEventID string, err error) {
	if r == nil || r.DB == nil {
		return "", "", errors.New("medlog: no database")
	}
	tenantID, jobID = strings.TrimSpace(tenantID), strings.TrimSpace(jobID)
	if tenantID == "" || jobID == "" {
		return "", "", nil
	}
	err = r.DB.QueryRowxContext(ctx, `
		SELECT o.run_id, o.event_id::text
		  FROM medlog_outbox o
		 WHERE o.tenant_id = $1 AND o.event_type = 'inference-start' AND o.rejected_at IS NULL
		   AND o.run_id IN (
		       SELECT j.id::text FROM ingestion_processing_jobs j
		        WHERE j.tenant_id = $1 AND j.study_service_job_id = $2::text
		       UNION ALL SELECT 'ss:' || $2::text)
		 ORDER BY o.seq DESC
		 LIMIT 1`, tenantID, jobID).Scan(&runID, &startEventID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return runID, startEventID, err
}
