package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

type flakyIndexer struct {
	failsBeforeSuccess int
	created            map[string]int
}

func (f *flakyIndexer) CreateDocument(_ context.Context, _, id string, _ []byte) (bool, error) {
	if f.created == nil {
		f.created = map[string]int{}
	}
	if f.failsBeforeSuccess > 0 {
		f.failsBeforeSuccess--
		return false, errors.New("remote elasticsearch unavailable")
	}
	f.created[id]++
	if f.created[id] > 1 {
		return false, nil
	}
	return true, nil
}

func TestShipRemoteESOutageThenRetryExactlyOnce(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	indexer := &flakyIndexer{failsBeforeSuccess: 1}
	worker := &Worker{DB: sqlxDB, Indexer: indexer, Batch: 10}

	eventID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	body := []byte(`{"event_id":"` + eventID + `"}`)

	selectQ := regexp.QuoteMeta(`
		SELECT seq, event_id::text AS event_id, tenant_id, document::text AS document
		  FROM medlog_outbox
		 WHERE hash IS NOT NULL AND shipped_at IS NULL
		 ORDER BY seq
		 LIMIT $1`)

	mock.ExpectQuery(selectQ).WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "event_id", "tenant_id", "document"}).
			AddRow(1, eventID, "tenant-a", string(body)))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE medlog_outbox SET attempts = attempts + 1, last_error = $2 WHERE seq = $1`)).
		WithArgs(1, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	shipped, err := worker.Ship(context.Background())
	if shipped != 0 || err == nil {
		t.Fatalf("first ship shipped=%d err=%v", shipped, err)
	}

	mock.ExpectQuery(selectQ).WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "event_id", "tenant_id", "document"}).
			AddRow(1, eventID, "tenant-a", string(body)))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE medlog_outbox SET shipped_at = now(), attempts = attempts + 1, last_error = NULL WHERE seq = $1`)).
		WithArgs(1).
		WillReturnResult(sqlmock.NewResult(0, 1))

	shipped, err = worker.Ship(context.Background())
	if err != nil || shipped != 1 {
		t.Fatalf("retry shipped=%d err=%v", shipped, err)
	}
	if indexer.created[eventID] != 1 {
		t.Fatalf("logical creates=%d", indexer.created[eventID])
	}

	// Restart / resend of an already-created document must not duplicate.
	indexer.failsBeforeSuccess = 0
	mock.ExpectQuery(selectQ).WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "event_id", "tenant_id", "document"}).
			AddRow(1, eventID, "tenant-a", string(body)))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE medlog_outbox SET shipped_at = now(), attempts = attempts + 1, last_error = NULL WHERE seq = $1`)).
		WithArgs(1).
		WillReturnResult(sqlmock.NewResult(0, 1))
	shipped, err = worker.Ship(context.Background())
	if err != nil || shipped != 1 {
		t.Fatalf("idempotent reship shipped=%d err=%v", shipped, err)
	}
	if indexer.created[eventID] != 2 {
		t.Fatalf("indexer calls=%d (created=false on second is still a call)", indexer.created[eventID])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestChainMalformedDeploymentMarksRejectedWithoutHaltingOthers(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	worker := &Worker{DB: sqlxDB, Batch: 10, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}

	badSource, _ := json.Marshal(map[string]interface{}{
		"schema_version": SchemaVersion3,
		"event_id":       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"tenant_id":      "tenant-a",
		"event_type":     Deployment,
		"run_id":         "deploy:op:operation-1",
		"event_time":     FormatTime(time.Unix(1700000000, 0).UTC()),
		"received_time":  FormatTime(time.Unix(1700000000, 0).UTC()),
		"@timestamp":     FormatTime(time.Unix(1700000000, 0).UTC()),
		"producer":       ProducerAPIPacs,
		"deployment": map[string]interface{}{
			"site_id": "site-a", "operation_id": "operation-1", "operation_seq": 1,
			"action": ActionTransition, "fact_kind": FactRejected, "outcome": "FAILED",
			"attribution": map[string]interface{}{"origin": DeploymentOriginUnknown},
		},
		"status": map[string]interface{}{"system": SystemDeploymentOutcome, "code": "FAILED"},
	})
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT pg_try_advisory_xact_lock($1)`)).
		WithArgs(workerLock).
		WillReturnRows(sqlmock.NewRows([]string{"pg_try_advisory_xact_lock"}).AddRow(true))
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT seq, event_id::text AS event_id, tenant_id, event_type, run_id,
		       parent_event_id::text AS parent_event_id, event_time, COALESCE(source, '{}'::jsonb) AS source
		  FROM medlog_outbox
		 WHERE hash IS NULL AND rejected_at IS NULL
		 ORDER BY seq
		 LIMIT $1`)).
		WithArgs(10).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "tenant_id", "event_type", "run_id", "parent_event_id", "event_time", "source",
		}).AddRow(
			1, "ffffffff-ffff-4fff-8fff-ffffffffffff", "tenant-a", Deployment, "deploy:op:operation-1",
			nil, time.Unix(1700000000, 0).UTC(), string(badSource),
		).AddRow(
			2, "bbbbbbbb-bbbb-4ccc-8ddd-ffffffffffff", "tenant-b", Deployment, "deploy:op:operation-other",
			nil, time.Unix(1700000000, 0).UTC(), string(badSource),
		))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM medlog_chain WHERE tenant_id = $1 FOR UPDATE`)).
		WithArgs("tenant-a").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE medlog_outbox SET rejected_at = now(), last_error = $2 WHERE seq = $1`)).
		WithArgs(1, ErrCodeValidationRejected).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// Unrelated tenant is still processed (also rejected here) — Chain must not abort the batch.
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM medlog_chain WHERE tenant_id = $1 FOR UPDATE`)).
		WithArgs("tenant-b").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE medlog_outbox SET rejected_at = now(), last_error = $2 WHERE seq = $1`)).
		WithArgs(2, ErrCodeValidationRejected).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	chained, err := worker.Chain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if chained != 0 {
		t.Fatalf("chained=%d", chained)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBuildDeploymentOutboxDocumentIdentityChecks(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	doc := Document{
		SchemaVersion: SchemaVersion3,
		EventID:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		EventType:     Deployment,
		TenantID:      "tenant-a",
		RunID:         "deploy:op:operation-1",
		EventTime:     FormatTime(now),
		ReceivedTime:  FormatTime(now),
		Timestamp:     FormatTime(now),
		Producer:      ProducerAPIPacs,
		Deployment: &DeploymentPayload{
			SiteID: "site-a", OperationID: "operation-1", OperationSeq: 1,
			Action: ActionTransition, FactKind: FactRejected, Outcome: "FAILED",
			Attribution: DeploymentAttribution{Origin: DeploymentOriginUnknown},
		},
		Status: &Code{System: SystemDeploymentOutcome, Code: "FAILED"},
	}
	raw, _ := json.Marshal(doc)
	if _, err := buildDeploymentOutboxDocument(OutboxRow{
		EventID: "bbbbbbbb-bbbb-4ccc-8ddd-ffffffffffff", TenantID: "tenant-a",
		EventType: Deployment, Source: raw,
	}, now); err == nil {
		t.Fatal("mismatched event_id accepted")
	}
	if _, err := buildDeploymentOutboxDocument(OutboxRow{
		EventID: doc.EventID, TenantID: "tenant-b",
		EventType: Deployment, Source: raw,
	}, now); err == nil {
		t.Fatal("mismatched tenant_id accepted")
	}
	if !strings.Contains(ErrCodeValidationRejected, "VALIDATION") {
		t.Fatal("sanitized rejection code missing")
	}
}
