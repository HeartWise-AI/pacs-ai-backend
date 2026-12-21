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
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/orthanc/domain/entity"
)

func resultViewer(userID, role string) context.Context {
	ctx := context.WithValue(context.Background(), iamTypes.UserIDCtx, userID)
	return accessctx.WithAccess(ctx, accessEntity.ForRole(role, nil))
}

type fakeUploads struct{ uploads []entity.StudyUpload }

func (fake *fakeUploads) SelectTenantUploadsAnyState(_ context.Context, tenantID string, uids []string) ([]entity.StudyUpload, error) {
	out := []entity.StudyUpload{}
	for _, upload := range fake.uploads {
		for _, uid := range uids {
			if upload.TenantID == tenantID && upload.StudyInstanceUID == uid {
				out = append(out, upload)
			}
		}
	}
	return out, nil
}

type fakeOwners struct{ owner map[string]string } // study -> owning tenant

func (fake *fakeOwners) SelectTenantStudies(_ context.Context, tenantID string, uids []string) ([]string, error) {
	out := []string{}
	for _, uid := range uids {
		if owner, ok := fake.owner[uid]; !ok || owner == tenantID { // default-tenant style: unowned readable
			out = append(out, uid)
		}
	}
	return out, nil
}

func (fake *fakeOwners) SelectOwnedStudies(_ context.Context, uids []string) ([]string, error) {
	out := []string{}
	for _, uid := range uids {
		if _, ok := fake.owner[uid]; ok {
			out = append(out, uid)
		}
	}
	return out, nil
}

func TestUploadResultVisibility(t *testing.T) {
	deleted := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	visibility := &UploadResultVisibility{
		Uploads: &fakeUploads{uploads: []entity.StudyUpload{
			{TenantID: "tenant-a", StudyInstanceUID: "live", UploadedByUserID: "user-a"},
			{TenantID: "tenant-a", StudyInstanceUID: "expired", UploadedByUserID: "user-a", DeletedAt: &deleted},
			{TenantID: "tenant-a", StudyInstanceUID: "retrieved", UploadedByUserID: "user-a"},
		}},
		Owners: &fakeOwners{owner: map[string]string{"retrieved": "tenant-a", "other": "tenant-b"}},
	}
	cases := []struct {
		name, study, user, role string
		want                    bool
	}{
		{"a study without upload (PACS exam, purged from Orthanc)", "pacs-only", "user-b", iamEntity.UserRole, true},
		{"a study another tenant owns, no upload here", "other", "user-b", iamEntity.UserRole, true},
		{"the uploader reads their live upload", "live", "user-a", iamEntity.UserRole, true},
		{"another user does not", "live", "user-b", iamEntity.UserRole, false},
		{"uploads.view_all does", "live", "user-b", iamEntity.AdminRole, true},
		{"an expired upload stays private", "expired", "user-b", iamEntity.UserRole, false},
		{"its uploader still reads it", "expired", "user-a", iamEntity.UserRole, true},
		{"once the tenant owns the study, the tenant reads it", "retrieved", "user-b", iamEntity.UserRole, true},
		{"no signed-in user reads an upload", "live", "", iamEntity.UserRole, false},
		{"spaces around the study id change nothing", " live ", "user-b", iamEntity.UserRole, false},
		{"an empty study id is not visible", " ", "user-b", iamEntity.UserRole, false},
	}
	for _, c := range cases {
		got, err := visibility.ResultsVisible(resultViewer(c.user, c.role), "tenant-a", c.study)
		require.NoError(t, err, c.name)
		require.Equal(t, c.want, got, c.name)
	}
}

// TestUploadResultVisibilitySQL checks the query against a scratch PostgreSQL
// (ORTHANC_TENANT_STUDY_TEST_PG, see TestStudyUploadSQL).
func TestUploadResultVisibilitySQL(t *testing.T) {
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
	upload, created, err := uploads.ClaimUpload(ctx, entity.StudyUpload{TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
		UploadedByUserID: "user-a", UploadedByName: "A", UploadedAt: start, ExpiresAt: start.Add(time.Hour)})
	require.NoError(t, err)
	require.True(t, created)
	visibility := &UploadResultVisibility{Owners: owners, Uploads: uploads}

	check := func(user string, want bool) {
		t.Helper()
		got, err := visibility.ResultsVisible(resultViewer(user, iamEntity.UserRole), "tenant-a", "1.2.3")
		require.NoError(t, err)
		require.Equal(t, want, got, user)
	}
	check("user-a", true)
	check("user-b", false)
	require.NoError(t, uploads.MarkUploadDeleted(ctx, upload.ID, start.Add(2*time.Hour)))
	check("user-b", false) // expired: the default tenant's "unowned" rule does not open it
	check("user-a", true)
	require.NoError(t, owners.InsertTenantStudy(ctx, "tenant-a", "1.2.3"))
	check("user-b", true) // retrieved into the tenant
	got, err := visibility.ResultsVisible(resultViewer("user-b", iamEntity.UserRole), "tenant-a", "9.9.9")
	require.NoError(t, err)
	require.True(t, got)
}
