package deploymentaudit

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresStoreAppendClassifiesTriggerFence(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	expectAppendSeedAndLock(mock, "site-a", 0, genesisHash)
	mock.ExpectQuery(`INSERT INTO deployment_audit_outbox`).
		WillReturnError(&pgconn.PgError{Code: "23514", Message: "A5_WRITER_FENCED"})
	mock.ExpectRollback()

	_, err = store.Append(context.Background(), doc)
	if err == nil || err.Error() != ErrWriterFenced.Error() {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyAppendErrorFenceMessage(t *testing.T) {
	err := classifyAppendError(&pgconn.PgError{Code: "23514", Message: "A5_WRITER_FENCED"})
	if err != ErrWriterFenced {
		t.Fatalf("err=%v", err)
	}
}
