package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/reporttemplate/domain/entity"
)

const migrations = "../../../../infrastructures/database/postgresql/migrations/"

func script(t *testing.T, db *sqlx.DB, name string) {
	t.Helper()
	raw, err := os.ReadFile(migrations + name)
	require.NoError(t, err)
	_, err = db.Exec(string(raw))
	require.NoError(t, err, name)
}

// Runs against a throwaway database with the migrations up to 000031 applied.
// It drops and creates the report template tables:
// REPORT_TEMPLATES_TEST_DATABASE_URL=postgres://...
func newRepository(t *testing.T) (*ReportTemplateRepository, *sqlx.DB) {
	t.Helper()
	url := os.Getenv("REPORT_TEMPLATES_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("REPORT_TEMPLATES_TEST_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("pgx", url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	script(t, db, "000032_report_templates.down.sql")
	script(t, db, "000032_report_templates.up.sql")
	return &ReportTemplateRepository{PostgresSQLDBHandlerInterface: &postgresql.PostgreSQLDBHandler{Conn: db}}, db
}

func logged(tenant, user, action string) Audit {
	return func(ctx context.Context, exec sqlx.ExecerContext, id string, version int) error {
		return (&medlog.Recorder{}).LogReportTemplateIn(ctx, exec, tenant,
			medlog.ReportTemplateEvent{UserID: user, TemplateID: id, Action: action, Version: version}, time.Now().UTC())
	}
}

func row(owner, phrase string) Row {
	return Row{OwnerID: owner, NameFR: "Modèle de " + owner, DotPhrase: phrase, Content: []byte(`{"sections":[],"questions":[]}`)}
}

func requireTaken(t *testing.T, err error, name string) {
	t.Helper()
	var taken *DotPhraseTakenError
	require.True(t, errors.As(err, &taken), "%v", err)
	require.Equal(t, name, taken.Name.FR)
}

func TestMigrationGoesUpAndDown(t *testing.T) {
	_, db := newRepository(t)
	exists := func() (found bool) {
		require.NoError(t, db.Get(&found, `SELECT to_regclass('report_templates') IS NOT NULL AND to_regclass('report_template_versions') IS NOT NULL`))
		return found
	}
	require.True(t, exists())
	script(t, db, "000032_report_templates.up.sql")
	script(t, db, "000032_report_templates.down.sql")
	require.False(t, exists())
	script(t, db, "000032_report_templates.up.sql")
	require.True(t, exists())
}

func TestADotPhraseNamesOneTemplateForAUser(t *testing.T) {
	ctx := context.Background()
	repository, _ := newRepository(t)
	create := func(tenant, owner, phrase string) (Row, error) {
		return repository.Create(ctx, tenant, row(owner, phrase), logged(tenant, owner, medlog.TemplateCreated))
	}
	share := func(tenant string, template Row) (Row, error) {
		return repository.SetShared(ctx, tenant, template, true, logged(tenant, template.OwnerID, medlog.TemplateShared))
	}
	a1, err := create("t1", "a", ".un")
	require.NoError(t, err)
	_, err = create("t1", "a", ".un")
	requireTaken(t, err, "Modèle de a")
	b1, err := create("t1", "b", ".un")
	require.NoError(t, err, "a private phrase of another member is not taken")
	_, err = share("t1", a1)
	requireTaken(t, err, "")
	require.NoError(t, repository.Delete(ctx, "t1", "b", b1.ID, logged("t1", "b", medlog.TemplateDeleted)))
	a1, err = share("t1", a1)
	require.NoError(t, err)
	_, err = create("t1", "b", ".un")
	requireTaken(t, err, "Modèle de a")
	_, err = create("t2", "b", ".un")
	require.NoError(t, err, "another workspace has its own phrases")

	b2, err := create("t1", "b", ".deux")
	require.NoError(t, err)
	renamed := b2
	renamed.DotPhrase = ".un"
	_, err = repository.Update(ctx, "t1", renamed, 1, logged("t1", "b", medlog.TemplateUpdated))
	requireTaken(t, err, "Modèle de a")
	shared := a1
	shared.DotPhrase = ".deux"
	_, err = repository.Update(ctx, "t1", shared, 1, logged("t1", "a", medlog.TemplateUpdated))
	requireTaken(t, err, "")
}

// One member shares a phrase while others create it: exactly one side wins.
func TestADotPhraseIsUniqueUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	repository, db := newRepository(t)
	mine, err := repository.Create(ctx, "t1", row("a", ".un"), logged("t1", "a", medlog.TemplateCreated))
	require.NoError(t, err)
	var group sync.WaitGroup
	var shareErr error
	created := make([]error, 8)
	group.Add(1 + len(created))
	go func() {
		defer group.Done()
		_, shareErr = repository.SetShared(ctx, "t1", mine, true, logged("t1", "a", medlog.TemplateShared))
	}()
	for index := range created {
		go func() {
			defer group.Done()
			owner := fmt.Sprintf("m%d", index)
			_, created[index] = repository.Create(ctx, "t1", row(owner, ".un"), logged("t1", owner, medlog.TemplateCreated))
		}()
	}
	group.Wait()
	var others int
	require.NoError(t, db.Get(&others, `SELECT count(*) FROM report_templates WHERE dot_phrase = '.un' AND owner_id <> 'a'`))
	if shareErr == nil {
		require.Zero(t, others)
	} else {
		requireTaken(t, shareErr, "")
		require.NotZero(t, others)
	}
}

func TestTemplatesStayInTheirWorkspaceAndWithTheirOwner(t *testing.T) {
	ctx := context.Background()
	repository, _ := newRepository(t)
	mine, err := repository.Create(ctx, "t1", row("a", ".un"), logged("t1", "a", medlog.TemplateCreated))
	require.NoError(t, err)
	missing := apiError.MissingRecord
	for _, who := range [][2]string{{"t1", "b"}, {"t2", "a"}, {"t2", "b"}} {
		_, err := repository.Get(ctx, who[0], who[1], mine.ID)
		require.EqualError(t, err, missing, who)
		rows, err := repository.List(ctx, who[0], who[1])
		require.NoError(t, err)
		require.Empty(t, rows, who)
	}
	mine, err = repository.SetShared(ctx, "t1", mine, true, logged("t1", "a", medlog.TemplateShared))
	require.NoError(t, err)
	rows, err := repository.List(ctx, "t1", "b")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	_, err = repository.Get(ctx, "t2", "a", mine.ID)
	require.EqualError(t, err, missing, "shared is shared with one workspace")

	stolen := mine
	stolen.OwnerID = "b"
	_, err = repository.Update(ctx, "t1", stolen, 1, logged("t1", "b", medlog.TemplateUpdated))
	require.EqualError(t, err, missing)
	require.EqualError(t, repository.Delete(ctx, "t1", "b", mine.ID, logged("t1", "b", medlog.TemplateDeleted)), missing)
	require.EqualError(t, repository.Delete(ctx, "t2", "a", mine.ID, logged("t2", "a", medlog.TemplateDeleted)), missing)
	_, err = repository.SetShared(ctx, "t2", mine, false, logged("t2", "a", medlog.TemplateUnshared))
	require.EqualError(t, err, missing)
	versions, err := repository.Versions(ctx, "t2", "a", mine.ID)
	require.NoError(t, err)
	require.Empty(t, versions)
}

func TestVersionsAreKeptAndAStaleSaveIsRefused(t *testing.T) {
	ctx := context.Background()
	repository, db := newRepository(t)
	template, err := repository.Create(ctx, "t1", row("a", ".un"), logged("t1", "a", medlog.TemplateCreated))
	require.NoError(t, err)
	save := func(expected int) error {
		saved, err := repository.Update(ctx, "t1", template, expected, logged("t1", "a", medlog.TemplateUpdated))
		if err == nil {
			template = saved
		}
		return err
	}
	for version := 1; version < 25; version++ {
		require.NoError(t, save(version))
	}
	require.EqualError(t, save(24), apiError.ReportTemplateChanged)
	versions, err := repository.Versions(ctx, "t1", "a", template.ID)
	require.NoError(t, err)
	require.Len(t, versions, entity.MaxStoredVersions)
	require.Equal(t, 25, versions[0].Version)
	require.Equal(t, 6, versions[19].Version)
	require.NoError(t, repository.Delete(ctx, "t1", "a", template.ID, logged("t1", "a", medlog.TemplateDeleted)))
	var left int
	require.NoError(t, db.Get(&left, `SELECT count(*) FROM report_template_versions`))
	require.Zero(t, left)
}

// Whether a template with an AI field may be changed or shared is decided on what was read: a change
// of it between that decision and the write is refused under the lock.
func TestAChangeDecidedOnAnotherStateIsRefused(t *testing.T) {
	ctx := context.Background()
	repository, _ := newRepository(t)
	private, err := repository.Create(ctx, "t1", row("a", ".etat"), logged("t1", "a", medlog.TemplateCreated))
	require.NoError(t, err)
	shared, err := repository.SetShared(ctx, "t1", private, true, logged("t1", "a", medlog.TemplateShared))
	require.NoError(t, err)
	_, err = repository.Update(ctx, "t1", private, 1, logged("t1", "a", medlog.TemplateUpdated))
	require.EqualError(t, err, apiError.ReportTemplateChanged, "it was shared meanwhile")
	next, err := repository.Update(ctx, "t1", shared, 1, logged("t1", "a", medlog.TemplateUpdated))
	require.NoError(t, err)
	require.True(t, next.Shared)
	_, err = repository.SetShared(ctx, "t1", shared, false, logged("t1", "a", medlog.TemplateUnshared))
	require.NoError(t, err, "to stop sharing never waits for the last version")
	_, err = repository.SetShared(ctx, "t1", shared, true, logged("t1", "a", medlog.TemplateShared))
	require.EqualError(t, err, apiError.ReportTemplateChanged, "another version was saved meanwhile")
}

func TestAChangeAndItsEventAreKeptTogether(t *testing.T) {
	ctx := context.Background()
	repository, db := newRepository(t)
	_, err := db.Exec(`DELETE FROM medlog_outbox`)
	require.NoError(t, err)
	refuse := func(context.Context, sqlx.ExecerContext, string, int) error {
		return errors.New(apiError.ReportTemplateAuditUnavailable)
	}
	for _, audit := range []Audit{refuse, nil} {
		_, err = repository.Create(ctx, "t1", row("a", ".un"), audit)
		require.EqualError(t, err, apiError.ReportTemplateAuditUnavailable)
	}
	count := func(table string) (rows int) {
		require.NoError(t, db.Get(&rows, `SELECT count(*) FROM `+table))
		return rows
	}
	require.Zero(t, count("report_templates"))
	_, err = repository.Create(ctx, "t1", row("a", ".un"), logged("t1", "a", medlog.TemplateCreated))
	require.NoError(t, err)
	require.Equal(t, 1, count("medlog_outbox"))
}

// A user has a limit, and their own templates come first: those of others never push them out.
func TestAUserHasALimitAndSeesTheirOwnTemplates(t *testing.T) {
	ctx := context.Background()
	repository, db := newRepository(t)
	fill := func(owner string, shared bool, count int) {
		_, err := db.Exec(`INSERT INTO report_templates (tenant_id, owner_id, name_fr, dot_phrase, shared, content)
			SELECT 't1', $1::text, 'x', '.' || $1::text || '-' || n, $2, '{}' FROM generate_series(1, $3) n`, owner, shared, count)
		require.NoError(t, err)
	}
	for member := 1; member <= 15; member++ {
		fill(fmt.Sprintf("a%d", member), true, 199)
	}
	_, err := repository.Create(ctx, "t1", Row{OwnerID: "z", NameFR: "x", DotPhrase: ".zz", Languages: "fr,en", Content: []byte(`{}`)}, logged("t1", "z", medlog.TemplateCreated))
	require.NoError(t, err)
	rows, err := repository.List(ctx, "t1", "z")
	require.NoError(t, err)
	require.Equal(t, ".zz", rows[0].DotPhrase)
	require.Equal(t, "fr,en", rows[0].Languages)
	require.Empty(t, rows[0].Content, "a list does not read the content")
	require.Greater(t, len(rows), 500)

	fill("full", false, 199)
	_, err = repository.Create(ctx, "t1", row("full", ".last"), logged("t1", "full", medlog.TemplateCreated))
	require.NoError(t, err, "the 200th")
	_, err = repository.Create(ctx, "t1", row("full", ".more"), logged("t1", "full", medlog.TemplateCreated))
	require.EqualError(t, err, "REPORT_TEMPLATE_LIMIT")
	_, err = repository.Create(ctx, "t2", row("full", ".more"), logged("t2", "full", medlog.TemplateCreated))
	require.NoError(t, err, "each workspace is counted apart")
}
