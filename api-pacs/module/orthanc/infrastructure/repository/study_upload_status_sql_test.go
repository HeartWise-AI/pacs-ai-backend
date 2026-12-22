package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository/uploadtest"
)

func migrationSQL(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/" + name)
	require.NoError(t, err)
	return string(content)
}

// uploadScratchDatabase connects to the throwaway PostgreSQL named by
// ORTHANC_TENANT_STUDY_TEST_PG=user:password@host:port/database, drops the
// upload and ownership tables and applies the migrations.
func uploadScratchDatabase(t *testing.T, migrations ...string) *postgresql.PostgreSQLDBHandler {
	t.Helper()
	dsn := os.Getenv("ORTHANC_TENANT_STUDY_TEST_PG")
	if dsn == "" {
		t.Skip("ORTHANC_TENANT_STUDY_TEST_PG not set")
	}
	credentials, location, _ := strings.Cut(dsn, "@")
	user, password, _ := strings.Cut(credentials, ":")
	hostPort, database, _ := strings.Cut(location, "/")
	host, port, _ := strings.Cut(hostPort, ":")
	db := &postgresql.PostgreSQLDBHandler{}
	require.NoError(t, db.Connect(postgresqlTypes.ConnectionParams{DBHost: host, DBPort: port, DBDatabase: database, DBUsername: user, DBPassword: password}))
	t.Cleanup(func() { _ = db.Conn.Close() })
	statements := []string{"DROP TABLE IF EXISTS tenant_study_upload_instances", "DROP TABLE IF EXISTS tenant_study_uploads", "DROP TABLE IF EXISTS orthanc_tenant_studies"}
	for _, name := range migrations {
		statements = append(statements, migrationSQL(t, name))
	}
	for _, statement := range statements {
		_, err := db.Conn.Exec(statement)
		require.NoError(t, err, statement)
	}
	return db
}

var uploadMigrations = []string{"000017_add_orthanc_tenant_studies.up.sql", "000018_add_tenant_study_uploads.up.sql", "000026_study_upload_status.up.sql"}

const insertUploadRowSQL = `INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_at, expires_at,
    instance_count, deleted_at, status, closed_reason, status_changed_at, open_requests, accepted_requests, lease_until, uncertain_until)
VALUES ($1, $2, 'u1', $3, $4, $5, $6, $7, NULLIF($8, ''), $3, $9, $10, $11, $12) RETURNING id`

func insertUploadRow(db *postgresql.PostgreSQLDBHandler, upload entity.StudyUpload) (string, error) {
	var id string
	err := db.Conn.QueryRow(insertUploadRowSQL, "tenant-a", upload.StudyInstanceUID, upload.UploadedAt, upload.ExpiresAt, upload.InstanceCount,
		upload.DeletedAt, string(upload.Status), string(upload.ClosedReason), upload.OpenRequests, upload.AcceptedRequests, upload.LeaseUntil, upload.UncertainUntil).Scan(&id)
	return id, err
}

// uploadIn returns a legal row in the state.
func uploadIn(status entity.UploadStatus, study string, now time.Time) entity.StudyUpload {
	upload := entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: study, UploadedByUserID: "u1", Status: status,
		UploadedAt: now.Add(-3 * time.Hour), StatusChangedAt: now.Add(-3 * time.Hour), ExpiresAt: now.Add(time.Hour)}
	lapsed := now.Add(-time.Minute)
	switch status {
	case entity.UploadReceiving:
		upload.OpenRequests, upload.AcceptedRequests, upload.LeaseUntil = 1, 1, &lapsed
	case entity.UploadLive:
		upload.InstanceCount, upload.AcceptedRequests = 2, 1
	case entity.UploadPurging:
		upload.InstanceCount, upload.AcceptedRequests, upload.LeaseUntil = 2, 1, &lapsed
	case entity.UploadClosed:
		upload.DeletedAt, upload.ClosedReason = &lapsed, entity.UploadClosedDeleted
	}
	return upload
}

// reasonFrom returns a reason an upload in the state may be closed for.
func reasonFrom(status entity.UploadStatus) entity.UploadClosedReason {
	switch status {
	case entity.UploadClaimed, entity.UploadReceiving:
		return entity.UploadClosedAbandoned
	case entity.UploadLive:
		return entity.UploadClosedPromoted
	default:
		return entity.UploadClosedKept
	}
}

// Every (from, to) pair against PostgreSQL: only the table's transitions
// change the row, and the in-memory store of the other tests agrees.
func TestUploadTransitionsSQL(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	study := 0

	try := func(name string, before entity.StudyUpload, change entity.UploadTransition) error {
		study++
		before.StudyInstanceUID = fmt.Sprintf("1.2.26.%d", study)
		_, err := db.Conn.Exec("DELETE FROM tenant_study_upload_instances")
		require.NoError(t, err)
		id, err := insertUploadRow(db, before)
		require.NoError(t, err, name)
		before.ID, change.ID = id, id
		memory := &uploadtest.Memory{}
		memory.Add(before)

		got, err := uploads.TransitionUpload(ctx, change)
		want, wantErr := memory.TransitionUpload(ctx, change)
		if wantErr != nil {
			require.Equal(t, errors.Is(wantErr, entity.ErrUploadTransitionLost), errors.Is(err, entity.ErrUploadTransitionLost), "%s: %v", name, err)
			require.Error(t, err, name)
			rows, err := uploads.SelectTenantUploadsAnyState(ctx, "tenant-a", []string{before.StudyInstanceUID})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			got, want = rows[0], before
		} else {
			require.NoError(t, err, name)
		}
		require.Equal(t, want.Status, got.Status, name)
		require.Equal(t, want.ClosedReason, got.ClosedReason, name)
		require.Equal(t, want.InstanceCount, got.InstanceCount, name)
		require.Equal(t, want.OpenRequests, got.OpenRequests, name)
		require.Equal(t, want.AcceptedRequests, got.AcceptedRequests, name)
		require.True(t, want.StatusChangedAt.Equal(got.StatusChangedAt), name)
		require.Equal(t, want.DeletedAt == nil, got.DeletedAt == nil, name)
		for _, times := range [][2]*time.Time{{want.LeaseUntil, got.LeaseUntil}, {want.UncertainUntil, got.UncertainUntil}} {
			require.Equal(t, times[0] == nil, times[1] == nil, name)
			if times[0] != nil {
				require.True(t, times[0].Equal(*times[1]), name)
			}
		}
		wantIDs, err := memory.SelectUploadInstances(ctx, id, false)
		require.NoError(t, err)
		gotIDs, err := uploads.SelectUploadInstances(ctx, id, false)
		require.NoError(t, err)
		require.ElementsMatch(t, wantIDs, gotIDs, name)
		return wantErr
	}

	for _, from := range entity.UploadStatuses {
		for _, to := range entity.UploadStatuses {
			before := uploadIn(from, "", now)
			change := entity.UploadTransition{To: to, At: now}
			switch to {
			case entity.UploadLive:
				change.Stored = []string{"1", "2", "3"}
			case entity.UploadReceiving:
				change.Requests = 1
			case entity.UploadPurging:
				before.ExpiresAt = now
			case entity.UploadClosed:
				change.Reason, change.Idle = reasonFrom(from), true
			}
			name := fmt.Sprintf("%s to %s", from, to)
			// asked for directly: refused before the database when not in the table
			change.From = []entity.UploadStatus{from}
			err := try(name, before, change)
			if from.CanBecome(to) {
				require.NoError(t, err, name)
			} else {
				require.ErrorIs(t, err, entity.ErrUploadTransitionInvalid, name)
			}
			// asked for as every writer does, from the states the table allows:
			// the conditional UPDATE matches no row in any other state
			change.From = slices.DeleteFunc(entity.UploadSources(to), func(source entity.UploadStatus) bool {
				return to == entity.UploadClosed && reasonFrom(source) != change.Reason
			})
			err = try(name, before, change)
			if from.CanBecome(to) {
				require.NoError(t, err, name)
			} else {
				require.ErrorIs(t, err, entity.ErrUploadTransitionLost, name)
			}
		}
	}

	// every change the application makes, from every state, before and after expiry
	for _, from := range entity.UploadStatuses {
		for _, expires := range []time.Duration{-time.Minute, time.Hour} {
			for _, leaseLeft := range []time.Duration{-time.Minute, time.Minute} {
				for open := range 6 {
					before := uploadIn(from, "", now)
					before.ExpiresAt = now.Add(expires)
					until := now.Add(leaseLeft)
					if from == entity.UploadReceiving {
						before.LeaseUntil, before.OpenRequests = &until, open%3
						if open >= 3 { // had stored something, and one request was not answered
							before.InstanceCount, before.UncertainUntil = 4, &until
						}
					}
					if from == entity.UploadPurging {
						before.LeaseUntil = &until
					}
					outdated := before
					outdated.AcceptedRequests--
					earlier := before
					earlier.StatusChangedAt = now.Add(-24 * time.Hour)
					for name, change := range map[string]entity.UploadTransition{
						"accept":            entity.AcceptUploadRequest("x", now),
						"change":            entity.ChangeUpload("x", []string{"1"}, now),
						"end":               entity.EndUploadRequest(before, []string{"1"}, nil, true, now),
						"end, unanswered":   entity.EndUploadRequest(before, nil, nil, false, now),
						"end, other epoch":  entity.EndUploadRequest(earlier, []string{"1"}, nil, true, now),
						"record, receiving": entity.RecordInstances(entity.StudyUpload{ID: "x", Status: entity.UploadReceiving}, []string{"1", "2"}, []string{"3"}, now),
						"record, live":      entity.RecordInstances(entity.StudyUpload{ID: "x", Status: entity.UploadLive}, []string{"1", "2"}, []string{"3"}, now),
						"find":              entity.FindInstances(entity.StudyUpload{ID: "x", Status: entity.UploadReceiving}, []string{"1", "2"}, []string{"3"}, now),
						"settle":            entity.SettleUpload(before, now),
						"settle, outdated":  entity.SettleUpload(outdated, now),
						"settle idle":       entity.SettleIdleUpload(before, []string{"1"}, nil, now),
						"settle idle empty": entity.SettleIdleUpload(before, nil, []string{"1"}, now),
						"purge":             entity.PurgeUpload("x", now),
						"resume purge":      entity.ResumePurge("x", now),
						"finish purge":      entity.FinishPurge("x", entity.UploadClosedDeleted, now),
						"abandon":           entity.AbandonUpload("x", now),
						"promote":           entity.PromoteUpload("x", now),
					} {
						// "x" may be read as settled empty or not: the row decides
						_ = try(fmt.Sprintf("%s from %s, expires %s, lease %s, open %d", name, from, expires, leaseLeft, open), before, change)
						if open >= 3 && change.To == entity.UploadLive {
							change.To, change.Stored, change.Found, change.From = entity.UploadClaimed, nil, nil, []entity.UploadStatus{entity.UploadReceiving}
							require.ErrorIs(t, try(name+", as if empty", before, change), entity.ErrUploadTransitionLost)
						}
					}
				}
			}
		}
	}
}

func TestIllegalUploadRowsAreRefusedByTheDatabase(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for index, status := range entity.UploadStatuses {
		_, err := insertUploadRow(db, uploadIn(status, fmt.Sprintf("1.2.27.%d", index), now))
		require.NoError(t, err, status)
	}
	cases := map[string]func(*entity.StudyUpload){
		"unknown status":           func(row *entity.StudyUpload) { row.Status = "expired" },
		"live without instances":   func(row *entity.StudyUpload) { row.InstanceCount = 0 },
		"live but deleted":         func(row *entity.StudyUpload) { row.DeletedAt = &now },
		"live with a close reason": func(row *entity.StudyUpload) { row.ClosedReason = entity.UploadClosedKept },
		"live with open requests":  func(row *entity.StudyUpload) { row.OpenRequests = 1 },
		"claimed with instances":   func(row *entity.StudyUpload) { row.Status = entity.UploadClaimed },
		"receiving without an end": func(row *entity.StudyUpload) { row.Status = entity.UploadReceiving },
		"purging without an end":   func(row *entity.StudyUpload) { row.Status = entity.UploadPurging },
		"live with a lease":        func(row *entity.StudyUpload) { row.LeaseUntil = &now },
		"live but uncertain":       func(row *entity.StudyUpload) { row.UncertainUntil = &now },
		"closed without a reason":  func(row *entity.StudyUpload) { row.Status, row.DeletedAt = entity.UploadClosed, &now },
		"closed without a date": func(row *entity.StudyUpload) {
			row.Status, row.ClosedReason = entity.UploadClosed, entity.UploadClosedKept
		},
		"closed for an unknown reason": func(row *entity.StudyUpload) {
			row.Status, row.DeletedAt, row.ClosedReason = entity.UploadClosed, &now, "other"
		},
		"negative count": func(row *entity.StudyUpload) {
			row.Status, row.InstanceCount, row.LeaseUntil = entity.UploadPurging, -1, &now
		},
	}
	for name, spoil := range cases {
		row := uploadIn(entity.UploadLive, "1.2.27.99", now)
		spoil(&row)
		_, err := insertUploadRow(db, row)
		require.ErrorContains(t, err, "violates check constraint", name)
	}
	// a second open upload of a study, a purging one included
	_, err := insertUploadRow(db, uploadIn(entity.UploadClaimed, "1.2.27.3", now))
	require.ErrorContains(t, err, "tenant_study_uploads_live_study_idx")
}

func TestStudyUploadStatusMigration(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations[:2]...)
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		study   string
		count   int
		deleted interface{}
		expires time.Time
	}{
		{"claimed", 0, nil, start.Add(720 * time.Hour)},
		{"live", 3, nil, start.Add(720 * time.Hour)},
		{"expired", 3, nil, start},
		{"negative", -1, nil, start.Add(720 * time.Hour)},
		{"abandoned", 0, start.Add(2 * time.Hour), start.Add(720 * time.Hour)},
		{"purged", 3, start.Add(721 * time.Hour), start.Add(720 * time.Hour)},
		{"purged-empty", 0, start.Add(721 * time.Hour), start.Add(720 * time.Hour)},
	} {
		_, err := db.Conn.Exec(`INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_at, expires_at, instance_count, deleted_at)
			VALUES ('tenant-a', $1, 'u1', $2, $3, $4, $5)`, row.study, start, row.expires, row.count, row.deleted)
		require.NoError(t, err)
	}
	states := func() map[string]string {
		var rows []struct {
			Study  string `db:"study_instance_uid"`
			Status string `db:"status"`
		}
		require.NoError(t, db.Conn.Select(&rows, `SELECT study_instance_uid, status || COALESCE(':' || closed_reason, '') AS status FROM tenant_study_uploads`))
		out := map[string]string{}
		for _, row := range rows {
			out[row.Study] = row.Status
		}
		return out
	}
	want := map[string]string{"claimed": "claimed", "live": "live", "expired": "live", "negative": "claimed",
		"abandoned": "closed:abandoned", "purged": "closed:legacy", "purged-empty": "closed:legacy"}
	up, down := migrationSQL(t, "000026_study_upload_status.up.sql"), migrationSQL(t, "000026_study_upload_status.down.sql")
	_, err := db.Conn.Exec(up)
	require.NoError(t, err)
	require.Equal(t, want, states())

	// rows only the new schema has: a second upload of a study, a promoted one, a purge under way
	ctx := context.Background()
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	again, created, err := uploads.ClaimUpload(ctx, entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: "purged", UploadedByUserID: "u1",
		UploadedAt: start.Add(800 * time.Hour), ExpiresAt: start.Add(1600 * time.Hour)})
	require.NoError(t, err)
	require.True(t, created)
	expired, err := uploads.SelectExpiredUploads(ctx, start.Add(time.Hour), 10, nil)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	_, err = uploads.TransitionUpload(ctx, entity.PurgeUpload(expired[0].ID, start.Add(time.Hour)))
	require.NoError(t, err)
	live, err := uploads.SelectOpenUploads(ctx, []string{"live"})
	require.NoError(t, err)
	_, err = uploads.TransitionUpload(ctx, entity.PromoteUpload(live[0].ID, start.Add(time.Hour)))
	require.NoError(t, err)

	_, err = db.Conn.Exec(down)
	require.NoError(t, err)
	var kept []string
	require.NoError(t, db.Conn.Select(&kept, `SELECT study_instance_uid FROM tenant_study_uploads ORDER BY 1`))
	require.ElementsMatch(t, []string{"claimed", "expired", "negative", "abandoned", "purged", "purged-empty"}, kept, "one row per study, no promoted row")
	var open []string
	require.NoError(t, db.Conn.Select(&open, `SELECT study_instance_uid FROM tenant_study_uploads WHERE deleted_at IS NULL AND expires_at <= $1`, start.Add(time.Hour)))
	require.Equal(t, []string{"expired"}, open, "the previous build purges it")
	var keptID string
	require.NoError(t, db.Conn.Get(&keptID, `SELECT id FROM tenant_study_uploads WHERE study_instance_uid = 'purged'`))
	require.Equal(t, again.ID, keptID, "the open upload stays")
	_, err = db.Conn.Exec(up)
	require.NoError(t, err, "up again after down")
}

// Who reads a study no tenant owns, whatever ended its upload.
func TestEndedUploadsAreNeverTheDefaultTenantsSQL(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	owners := &OrthancTenantStudyRepository{PostgresSQLDBHandlerInterface: db, DefaultTenantID: "tenant-a"}
	visible := &UploadAwareTenantStudies{Owners: owners, Uploads: uploads}
	admin, colleague := resultViewer("admin", iamEntity.AdminRole), resultViewer("u2", iamEntity.UserRole)

	every, err := visible.SeesEveryStudy(admin, "tenant-a")
	require.NoError(t, err)
	require.True(t, every, "no upload yet")

	reasons := []entity.UploadClosedReason{entity.UploadClosedAbandoned, entity.UploadClosedDeleted, entity.UploadClosedKept,
		entity.UploadClosedMissing, entity.UploadClosedLegacy, entity.UploadClosedPromoted, ""}
	for index, reason := range reasons {
		_, err := db.Conn.Exec("DELETE FROM tenant_study_uploads")
		require.NoError(t, err)
		study := fmt.Sprintf("1.2.28.%d", index)
		row := uploadIn(entity.UploadClosed, study, now)
		row.ClosedReason = reason
		if reason == "" {
			row = uploadIn(entity.UploadPurging, study, now)
		}
		_, err = insertUploadRow(db, row)
		require.NoError(t, err)
		public := reason == entity.UploadClosedPromoted

		for _, ctx := range []context.Context{admin, colleague, resultViewer("u1", iamEntity.UserRole)} {
			got, err := visible.SelectTenantStudies(ctx, "tenant-a", []string{study, "1.2.28.pushed"})
			require.NoError(t, err)
			require.Contains(t, got, "1.2.28.pushed", "a study never uploaded stays the default tenant's")
			require.Equal(t, public, len(got) == 2, "closed as %q", reason)
			every, err := visible.SeesEveryStudy(ctx, "tenant-a")
			require.NoError(t, err)
			require.Equal(t, public, every, "a search of the whole store is not filtered, closed as %q", reason)
		}
		// a retrieve gives it to the tenant
		require.NoError(t, owners.InsertTenantStudy(context.Background(), "tenant-a", study))
		got, err := visible.SelectTenantStudies(colleague, "tenant-a", []string{study})
		require.NoError(t, err)
		require.Equal(t, []string{study}, got)
		every, err := visible.SeesEveryStudy(admin, "tenant-a")
		require.NoError(t, err)
		require.True(t, every)
	}
}

func TestUploadSweepsAndLookupsUseAnIndex(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	_, err := db.Conn.Exec(`INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, expires_at, instance_count, status, closed_reason, deleted_at)
		SELECT 'tenant-a', '1.2.29.' || n, 'u1', now(), 1, 'closed', 'deleted', now() FROM generate_series(1, 20000) n`)
	require.NoError(t, err)
	_, err = db.Conn.Exec(`INSERT INTO tenant_study_upload_instances (upload_id, instance_id, refused) SELECT id, CAST(id AS text) || n, n > 4 AND study_instance_uid = '1.2.29.7' FROM tenant_study_uploads, generate_series(1, 5) n`)
	require.NoError(t, err)
	_, err = db.Conn.Exec("ANALYZE tenant_study_uploads, tenant_study_upload_instances")
	require.NoError(t, err)
	for name, query := range map[string]string{
		"expired": selectExpiredUploadsSQL, "abandoned": selectAbandonedUploadsSQL, "idle": selectIdleUploadsSQL, "refusing": selectRefusingUploadsSQL, "instances": selectUploadInstancesSQL, "purging": selectPurgingUploadsSQL,
		"open": selectOpenUploadsSQL, "private": selectPrivateUploadsSQL,
	} {
		var plan []string
		require.NoError(t, db.Query("EXPLAIN "+query, map[string]interface{}{
			"now": now, "started_before": now, "limit": 100, "skip": "{}", "study_instance_uids": "{1.2.29.7}", "upload_id": "00000000-0000-0000-0000-000000000000", "refused": false,
		}, &plan), name)
		require.NotContains(t, strings.Join(plan, "\n"), "Seq Scan", name)
	}
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	stuck := uploadIn(entity.UploadPurging, "1.2.29.stuck", now)
	_, err = insertUploadRow(db, stuck)
	require.NoError(t, err)
	counts, err := uploads.CountUploadsByStatus(context.Background(), now)
	require.NoError(t, err)
	require.ElementsMatch(t, []entity.UploadStateCount{
		{Status: entity.UploadClosed, Uploads: 20000}, {Status: entity.UploadPurging, Uploads: 1, Overdue: 1},
	}, counts)
}

// The build before 000026 is stopped before the migration runs. Were it not,
// none of its writes would open a private upload to the default tenant, or
// count images of an empty one. The statements are that build's.
func TestTheBuildBeforeTheStatusColumnOnTheNewSchema(t *testing.T) {
	const (
		oldCount = `UPDATE tenant_study_uploads SET instance_count = $2 WHERE study_instance_uid = $1 AND deleted_at IS NULL`
		oldClose = `UPDATE tenant_study_uploads SET deleted_at = now() WHERE study_instance_uid = $1 AND deleted_at IS NULL`
		oldClaim = `INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_by_name, uploaded_at, expires_at, instance_count)
			VALUES ('tenant-a', $1, 'u1', '', now(), now(), 0) ON CONFLICT (tenant_id, study_instance_uid) DO UPDATE SET deleted_at = NULL`
	)
	db := uploadScratchDatabase(t, uploadMigrations[:2]...)
	for study, count := range map[string]int{"first": 0, "continued": 2, "expired": 2} {
		_, err := db.Conn.Exec(`INSERT INTO tenant_study_uploads (tenant_id, study_instance_uid, uploaded_by_user_id, uploaded_at, expires_at, instance_count)
			VALUES ('tenant-a', $1, 'u1', now() - interval '2 hours', now() + interval '1 day', $2)`, study, count)
		require.NoError(t, err)
	}
	_, err := db.Conn.Exec(migrationSQL(t, "000026_study_upload_status.up.sql"))
	require.NoError(t, err)

	_, err = db.Conn.Exec(oldCount, "first", 4)
	require.ErrorContains(t, err, "tenant_study_uploads_count_check", "whatever Orthanc holds of an empty upload's study is not counted")
	_, err = db.Conn.Exec(oldCount, "continued", 5)
	require.NoError(t, err)
	_, err = db.Conn.Exec(oldClaim, "another")
	require.ErrorContains(t, err, "ON CONFLICT", "a new upload fails before anything is stored")
	_, err = db.Conn.Exec(oldClose, "expired")
	require.ErrorContains(t, err, "tenant_study_uploads_closed_check", "the row stays for the new build to purge")

	ctx := context.Background()
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	open, err := uploads.SelectOpenUploads(ctx, []string{"first", "continued", "expired"})
	require.NoError(t, err)
	require.Len(t, open, 3)
	for _, upload := range open {
		require.Equal(t, map[string]entity.UploadStatus{"first": entity.UploadClaimed, "continued": entity.UploadLive, "expired": entity.UploadLive}[upload.StudyInstanceUID], upload.Status)
	}

	// back down while an upload is receiving: its count is not to be trusted
	for _, upload := range open {
		if upload.StudyInstanceUID == "continued" {
			_, err = uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(upload.ID, time.Now()))
			require.NoError(t, err)
		}
	}
	_, err = db.Conn.Exec(migrationSQL(t, "000026_study_upload_status.down.sql"))
	require.NoError(t, err)
	var counts []int
	require.NoError(t, db.Conn.Select(&counts, `SELECT instance_count FROM tenant_study_uploads WHERE deleted_at IS NULL ORDER BY study_instance_uid`))
	require.Equal(t, []int{0, 2, 0}, counts, "the previous build recounts the one still receiving")
}

// The SQL condition of the lists and exports answers like ResultsVisible.
func TestResultsVisibleSQLAnswersLikeResultsVisible(t *testing.T) {
	db := uploadScratchDatabase(t, uploadMigrations...)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	owners := &OrthancTenantStudyRepository{PostgresSQLDBHandlerInterface: db, DefaultTenantID: "tenant-a"}
	visibility := &UploadResultVisibility{Owners: owners, Uploads: uploads}
	studies := []string{"no-upload"}
	for _, owner := range []string{"", "tenant-a", "tenant-b"} {
		for _, status := range entity.UploadStatuses {
			for _, reason := range []entity.UploadClosedReason{entity.UploadClosedAbandoned, entity.UploadClosedDeleted, entity.UploadClosedPromoted} {
				study := fmt.Sprintf("%s/%s/%s", owner, status, reason)
				row := uploadIn(status, study, now)
				if status == entity.UploadClosed {
					row.ClosedReason = reason
				}
				_, err := insertUploadRow(db, row)
				require.NoError(t, err)
				if owner != "" {
					_, err := db.Conn.Exec("INSERT INTO orthanc_tenant_studies (tenant_id, study_instance_uid) VALUES ($1, $2)", owner, study)
					require.NoError(t, err)
				}
				studies = append(studies, study)
			}
		}
	}
	hidden := 0
	for _, user := range []string{"u1", "u2", ""} {
		ctx := resultViewer(user, iamEntity.UserRole)
		for _, study := range studies {
			want, err := visibility.ResultsVisible(ctx, "tenant-a", study)
			require.NoError(t, err)
			var got []bool
			require.NoError(t, db.Query("SELECT "+ResultsVisibleSQL("listed.uid")+" FROM (SELECT CAST(:study AS text) AS uid) listed",
				map[string]interface{}{"tenant_id": "tenant-a", "results_viewer": user, "study": study}, &got))
			require.Equal(t, []bool{want}, got, "%s for %q", study, user)
			if !want {
				hidden++
			}
		}
	}
	require.NotZero(t, hidden)
}
