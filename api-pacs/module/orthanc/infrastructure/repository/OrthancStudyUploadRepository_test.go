package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/module/orthanc/domain/entity"
)

// TestStudyUploadSQL runs the upload repository's SQL against a scratch
// PostgreSQL: ORTHANC_TENANT_STUDY_TEST_PG=user:password@host:port/database.
// Migrations 000017 and 000018 are applied to that database; use a throwaway one.
func TestStudyUploadSQL(t *testing.T) {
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
	statements := []string{"DROP TABLE IF EXISTS tenant_study_uploads", "DROP TABLE IF EXISTS orthanc_tenant_studies"}
	for _, migration := range []string{"000017_add_orthanc_tenant_studies.up.sql", "000018_add_tenant_study_uploads.up.sql"} {
		content, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/" + migration)
		require.NoError(t, err)
		statements = append(statements, string(content))
	}
	for _, statement := range statements {
		_, err := db.Conn.Exec(statement)
		require.NoError(t, err, statement)
	}

	ctx := context.Background()
	uploads := &OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: db}
	owners := &OrthancTenantStudyRepository{PostgresSQLDBHandlerInterface: db, DefaultTenantID: "tenant-a"}
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	claim := func(tenantID, userID, study string, at time.Time) (entity.StudyUpload, bool) {
		t.Helper()
		upload, created, err := uploads.ClaimUpload(ctx, entity.StudyUpload{
			TenantID: tenantID, StudyInstanceUID: study, UploadedByUserID: userID, UploadedByName: "Name " + userID,
			UploadedAt: at, ExpiresAt: at.Add(30 * 24 * time.Hour),
		})
		require.NoError(t, err)
		return upload, created
	}

	// first upload creates the record
	first, created := claim("tenant-a", "u1", "1.2.9.1", start)
	require.True(t, created)
	require.NotEmpty(t, first.ID)
	require.Equal(t, "Name u1", first.UploadedByName)
	require.True(t, first.ExpiresAt.Equal(start.Add(30*24*time.Hour)))
	require.Zero(t, first.InstanceCount)

	// a second claim of the same study returns the live record, same tenant or another
	again, created := claim("tenant-a", "u2", "1.2.9.1", start.Add(time.Hour))
	require.False(t, created)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, "u1", again.UploadedByUserID)
	foreign, created := claim("tenant-b", "u9", "1.2.9.1", start.Add(time.Hour))
	require.False(t, created, "one live upload per study across tenants")
	require.Equal(t, first.ID, foreign.ID)

	require.NoError(t, uploads.UpdateInstanceCount(ctx, first.ID, 3))
	second, _ := claim("tenant-a", "u2", "1.2.9.2", start.Add(2*time.Hour))
	require.NoError(t, uploads.UpdateInstanceCount(ctx, second.ID, 1))
	empty, _ := claim("tenant-a", "u2", "1.2.9.3", start.Add(3*time.Hour))
	other, _ := claim("tenant-b", "u9", "1.2.9.4", start.Add(4*time.Hour))
	require.NoError(t, uploads.UpdateInstanceCount(ctx, other.ID, 2))

	abandoned, err := uploads.SelectAbandonedUploads(ctx, start.Add(3*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, abandoned, 1, "only the upload that stored nothing")
	require.Equal(t, empty.ID, abandoned[0].ID)
	abandoned, err = uploads.SelectAbandonedUploads(ctx, start.Add(3*time.Hour-time.Second), 10)
	require.NoError(t, err)
	require.Empty(t, abandoned)

	live, err := uploads.SelectLiveUploads(ctx, []string{"1.2.9.1", "1.2.9.4", "1.2.9.404"})
	require.NoError(t, err)
	require.Len(t, live, 2)

	// lists: the user's or the tenant's, newest first, only uploads that stored something
	mine, err := uploads.ListUploads(ctx, "tenant-a", "u1")
	require.NoError(t, err)
	require.Len(t, mine, 1)
	require.Equal(t, 3, mine[0].InstanceCount)
	all, err := uploads.ListUploads(ctx, "tenant-a", "")
	require.NoError(t, err)
	require.Equal(t, []string{"1.2.9.2", "1.2.9.1"}, []string{all[0].StudyInstanceUID, all[1].StudyInstanceUID})
	require.NotEqual(t, empty.ID, all[0].ID)

	// hidden uploads: another tenant's are always hidden
	hidden, err := uploads.HasLiveUploadsHiddenFrom(ctx, "tenant-a", "u1", true)
	require.NoError(t, err)
	require.True(t, hidden)
	require.NoError(t, uploads.MarkUploadDeleted(ctx, other.ID, start))
	hidden, err = uploads.HasLiveUploadsHiddenFrom(ctx, "tenant-a", "u1", true)
	require.NoError(t, err)
	require.False(t, hidden, "view_all sees every upload of the tenant")
	hidden, err = uploads.HasLiveUploadsHiddenFrom(ctx, "tenant-a", "u1", false)
	require.NoError(t, err)
	require.True(t, hidden, "u2's uploads are hidden from u1")

	// expiry
	expired, err := uploads.SelectExpiredUploads(ctx, start.Add(30*24*time.Hour+90*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	require.Equal(t, first.ID, expired[0].ID)
	require.NoError(t, uploads.MarkUploadDeleted(ctx, first.ID, start.Add(31*24*time.Hour)))
	live, err = uploads.SelectLiveUploads(ctx, []string{"1.2.9.1"})
	require.NoError(t, err)
	require.Empty(t, live)

	// a closed upload is not taken over by another user of the tenant: its results stay its uploader's
	refused, created := claim("tenant-a", "u2", "1.2.9.1", start.Add(40*24*time.Hour))
	require.False(t, created)
	require.Equal(t, first.ID, refused.ID)
	require.Equal(t, first.UploadedByUserID, refused.UploadedByUserID)
	require.NotNil(t, refused.DeletedAt)
	// the same uploader reuses it
	revived, created := claim("tenant-a", first.UploadedByUserID, "1.2.9.1", start.Add(40*24*time.Hour))
	require.True(t, created)
	require.Equal(t, first.ID, revived.ID)
	require.Equal(t, first.UploadedByUserID, revived.UploadedByUserID)
	require.Zero(t, revived.InstanceCount)
	require.Nil(t, revived.DeletedAt)

	// a retrieve by the tenant drops its upload record, not another tenant's
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-b", "1.2.9.2"))
	live, err = uploads.SelectLiveUploads(ctx, []string{"1.2.9.2"})
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-a", "1.2.9.2"))
	live, err = uploads.SelectLiveUploads(ctx, []string{"1.2.9.2"})
	require.NoError(t, err)
	require.Empty(t, live)
}
