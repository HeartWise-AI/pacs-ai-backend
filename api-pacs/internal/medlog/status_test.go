package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/logredact"
)

var outboxStatuses = []OutboxStatus{StatusPending, StatusChained, StatusShipped, StatusSetAside, StatusAcknowledged}

var allowedOutboxMoves = map[[2]OutboxStatus]bool{
	{StatusPending, StatusChained}:       true,
	{StatusPending, StatusSetAside}:      true,
	{StatusChained, StatusShipped}:       true,
	{StatusShipped, StatusChained}:       true,
	{StatusSetAside, StatusPending}:      true,
	{StatusSetAside, StatusAcknowledged}: true,
}

func TestOutboxMovesEveryPair(t *testing.T) {
	for _, from := range outboxStatuses {
		for _, to := range outboxStatuses {
			want := allowedOutboxMoves[[2]OutboxStatus{from, to}]
			if got := from.CanMoveTo(to); got != want {
				t.Errorf("%s -> %s = %v, want %v", from, to, got, want)
			}
			if !want {
				// No statement reaches the database.
				if err := moveEvent(context.Background(), nil, 1, from, to, "source = NULL"); !errors.Is(err, ErrIllegalMove) {
					t.Errorf("%s -> %s: %v", from, to, err)
				}
			}
		}
	}
}

const (
	setAsideStudy  = "1.2.826.0.1.3680043.8.498.990001"
	setAsideSeries = "1.2.826.0.1.3680043.8.498.990001.7"
	setAsideUser   = "firebase-set-aside-user"
)

// badSource is refused by the schema: a trigger code may not hold spaces.
func badSource() Source {
	return Source{
		Source: SourceIngestionJob, ModelName: "PanEcho", ModelVersion: "1.3.0", Status: "completed",
		RunOrigin: "not a code", StudyInstanceUID: setAsideStudy, SeriesInstanceUIDs: []string{setAsideSeries},
		RequestedByUserID: setAsideUser,
	}
}

func holdsIdentifier(text string) bool {
	return strings.Contains(text, setAsideStudy) || strings.Contains(text, setAsideUser)
}

func TestChainClearsTheSourceOfASetAsideEvent(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectQuery("pg_try_advisory_xact_lock").WillReturnRows(sqlmock.NewRows([]string{"l"}).AddRow(true))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE hash IS NULL AND rejected_at IS NULL")).WillReturnRows(
		sqlmock.NewRows([]string{"seq", "event_id", "tenant_id", "event_type", "run_id", "parent_event_id", "event_time", "source"}).
			AddRow(7, "00000000-0000-4000-8000-000000000007", "tenant-a", InferenceStart, "job-7", nil, time.Now(), encodeJSON(badSource())))
	mock.ExpectQuery("SELECT last_seq, last_hash FROM medlog_chain").WillReturnRows(sqlmock.NewRows([]string{"s", "h"}))
	mock.ExpectExec("UPDATE medlog_outbox SET status = (.+) source = NULL WHERE seq = (.+) AND status = ").
		WithArgs(int64(7), "set_aside", "pending", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	worker := &Worker{DB: sqlx.NewDb(db, "sqlmock")}
	if chained, err := worker.Chain(context.Background()); err != nil || chained != 0 {
		t.Fatalf("chained %d, %v", chained, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetAsideFactsBuildTheSameEventWithoutIdentifiers(t *testing.T) {
	good := badSource()
	good.RunOrigin = "upload-autorun"
	good.SkipReasonCode = "REQUIRED_SERIES_MISSING"
	now := time.Now()
	row := OutboxRow{EventID: "00000000-0000-4000-8000-000000000001", TenantID: "tenant-a", EventType: InferenceStart,
		RunID: "job-1", EventTime: now, Source: encodeJSON(good)}
	want, err := Build(row, now)
	if err != nil {
		t.Fatal(err)
	}
	facts, _ := setAsideFacts("tenant-a", row.Source).(string)
	if holdsIdentifier(facts) || !strings.Contains(facts, logredact.Pseudonym("tenant-a", logredact.KindStudy, setAsideStudy)) {
		t.Fatalf("facts = %s", facts)
	}
	row.Source = []byte(facts)
	got, err := Build(row, now)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Fatalf("requeued event differs:\n%s\n%s", a, b)
	}
	// Set aside a second time: pseudonyms are not hashed again.
	if again, _ := setAsideFacts("tenant-a", row.Source).(string); again != facts {
		t.Fatalf("second pass = %s", again)
	}
	if setAsideFacts("tenant-a", []byte(`{"study_instance_uid": 12345}`)) != nil {
		t.Fatal("an unreadable source must leave nothing")
	}
}

func TestVerifyAcceptsAcknowledgedEvents(t *testing.T) {
	if report := mockVerify(t, 0, 3, 0, 0); !report.OK || report.Acknowledged != 3 {
		t.Fatalf("report = %+v", report)
	}
}

func TestAcknowledgeNeedsAReason(t *testing.T) {
	for _, reason := range []string{" ", strings.Repeat("x", 201)} {
		if err := Acknowledge(context.Background(), nil, "t", "00000000-0000-4000-8000-000000000001", reason); !errors.Is(err, ErrInvalid) {
			t.Fatalf("reason %q: %v", reason, err)
		}
	}
}

// documents is a DocumentSource over the outbox itself.
type documents struct{ rows [][]byte }

func (d *documents) Next(context.Context) ([]byte, error) {
	if len(d.rows) == 0 {
		return nil, nil
	}
	next := d.rows[0]
	d.rows = d.rows[1:]
	return next, nil
}

type acceptAll struct{}

func (acceptAll) CreateDocument(context.Context, string, string, []byte) (bool, error) {
	return true, nil
}

func statusDB(t *testing.T) *sqlx.DB {
	t.Helper()
	url := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addEvent(t *testing.T, db *sqlx.DB, tenant, run string, source Source, parent *string) string {
	t.Helper()
	eventType := InferenceStart
	if parent != nil {
		eventType = HumanOutput
	}
	var id string
	if err := db.Get(&id, `INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, source)
		VALUES ($1, $2, $3, $4::uuid, $5::jsonb) RETURNING event_id::text`, tenant, eventType, run, parent, string(encodeJSON(source))); err != nil {
		t.Fatal(err)
	}
	return id
}

// A set-aside event keeps no identifier, can be requeued or acknowledged, and
// the chain verifies at every step.
func TestSetAsideLifecycleAgainstPostgreSQL(t *testing.T) {
	db := statusDB(t)
	ctx := context.Background()
	const tenant = "medlog-status-it"
	clean := func() {
		_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM medlog_chain WHERE tenant_id = $1`, tenant)
	}
	clean()
	t.Cleanup(clean)
	worker := &Worker{DB: db, Indexer: acceptAll{}}
	step := func(wantChained int) {
		t.Helper()
		if chained, _, err := worker.Step(ctx); err != nil || chained != wantChained {
			t.Fatalf("chained %d, want %d: %v", chained, wantChained, err)
		}
	}
	verify := func() VerifyReport {
		t.Helper()
		source := &documents{}
		if err := db.Select(&source.rows, `SELECT document::text FROM medlog_outbox WHERE tenant_id = $1 AND hash IS NOT NULL ORDER BY chain_seq`, tenant); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(ctx, db, tenant, source)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	good := badSource()
	good.RunOrigin = ""
	addEvent(t, db, tenant, "run-1", good, nil)
	bad := addEvent(t, db, tenant, "run-2", badSource(), nil)
	child := addEvent(t, db, tenant, "run-2", good, &bad)
	addEvent(t, db, tenant, "run-3", good, nil)
	step(2)

	var kept string
	if err := db.Get(&kept, `SELECT string_agg(o::text, ' ') FROM medlog_outbox o WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	if holdsIdentifier(kept) {
		t.Fatal("a set-aside event keeps its raw identifiers")
	}
	if report := verify(); report.OK || report.SetAside != 2 || report.Events != 2 {
		t.Fatalf("report = %+v", report)
	}
	listed, err := ListSetAside(ctx, db, tenant)
	if err != nil || len(listed) != 2 || listed[0].EventID != bad || !listed[0].CanRequeue || listed[0].Reason == "" {
		t.Fatalf("listed %+v, %v", listed, err)
	}

	// The child waits for its parent, and another tenant sees nothing.
	if err := Requeue(ctx, db, tenant, child); !errors.Is(err, ErrParentSetAside) {
		t.Fatal(err)
	}
	if err := Requeue(ctx, db, "another-tenant", bad); !errors.Is(err, ErrNoEvent) {
		t.Fatal(err)
	}
	// Requeued without a fix: set aside again.
	if err := Requeue(ctx, db, tenant, bad); err != nil {
		t.Fatal(err)
	}
	step(0)
	// Requeued after a fix (here the facts; in practice Build): both chained,
	// after the events that were already there.
	if _, err := db.Exec(`UPDATE medlog_outbox SET facts = facts - 'run_origin' WHERE event_id = $1::uuid`, bad); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{bad, child} {
		if err := Requeue(ctx, db, tenant, id); err != nil {
			t.Fatal(err)
		}
	}
	step(2)
	if report := verify(); !report.OK || report.Events != 4 || report.LastSeq != 4 {
		t.Fatalf("report = %+v", report)
	}
	if err := Requeue(ctx, db, tenant, bad); !errors.Is(err, ErrMoved) {
		t.Fatalf("a shipped event was requeued: %v", err)
	}

	// Acknowledged: verification passes again and the event stays counted.
	closed := addEvent(t, db, tenant, "run-4", badSource(), nil)
	step(0)
	if err := Acknowledge(ctx, db, tenant, closed, "test event"); err != nil {
		t.Fatal(err)
	}
	if report := verify(); !report.OK || report.Acknowledged != 1 || report.SetAside != 0 {
		t.Fatalf("report = %+v", report)
	}
	if err := Requeue(ctx, db, tenant, closed); !errors.Is(err, ErrMoved) {
		t.Fatalf("an acknowledged event was requeued: %v", err)
	}
	addEvent(t, db, tenant, "run-5", good, nil)
	step(1)
	if report := verify(); !report.OK || report.LastSeq != 5 {
		t.Fatalf("report = %+v", report)
	}
}

// The database accepts the table's moves and refuses every other one.
func TestOutboxDatabaseRefusesIllegalMoves(t *testing.T) {
	db := statusDB(t)
	markers := map[OutboxStatus]string{
		StatusPending:      `hash = NULL, shipped_at = NULL, rejected_at = NULL, acknowledged_at = NULL`,
		StatusChained:      `hash = repeat('a', 64), shipped_at = NULL, rejected_at = NULL, acknowledged_at = NULL, source = NULL`,
		StatusShipped:      `hash = repeat('a', 64), shipped_at = now(), rejected_at = NULL, acknowledged_at = NULL, source = NULL`,
		StatusSetAside:     `hash = NULL, shipped_at = NULL, rejected_at = now(), acknowledged_at = NULL, source = NULL`,
		StatusAcknowledged: `hash = NULL, shipped_at = NULL, rejected_at = now(), acknowledged_at = now(), source = NULL`,
	}
	path := map[OutboxStatus][]OutboxStatus{
		StatusPending: nil, StatusChained: {StatusChained}, StatusShipped: {StatusChained, StatusShipped},
		StatusSetAside: {StatusSetAside}, StatusAcknowledged: {StatusSetAside, StatusAcknowledged},
	}
	for _, from := range outboxStatuses {
		for _, to := range outboxStatuses {
			if from == to {
				continue
			}
			// Once naming the status, once as an older api-pacs that writes
			// only the marker columns.
			for _, named := range []bool{true, false} {
				tx := db.MustBegin()
				var seq int64
				if err := tx.Get(&seq, `INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source) VALUES ('medlog-moves-it', 'inference-start', 'r', '{}') RETURNING seq`); err != nil {
					t.Fatal(err)
				}
				move := func(status OutboxStatus, named bool) error {
					set := markers[status]
					if named {
						set += `, status = '` + string(status) + `'`
					}
					_, err := tx.Exec(`UPDATE medlog_outbox SET `+set+` WHERE seq = $1`, seq)
					return err
				}
				for _, status := range path[from] {
					if err := move(status, true); err != nil {
						t.Fatal(err)
					}
				}
				err := move(to, named)
				if want := allowedOutboxMoves[[2]OutboxStatus{from, to}]; (err == nil) != want {
					t.Errorf("%s -> %s (named %v): %v, want allowed %v", from, to, named, err, want)
				}
				_ = tx.Rollback()
			}
		}
	}
	// A status that does not match its columns is refused.
	if _, err := db.Exec(`INSERT INTO medlog_outbox (tenant_id, event_type, run_id, status) VALUES ('medlog-moves-it', 'inference-start', 'r', 'shipped')`); err == nil {
		t.Error("a shipped event without a hash was accepted")
	}
}
