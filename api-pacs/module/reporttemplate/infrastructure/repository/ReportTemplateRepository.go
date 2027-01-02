// Package repository stores report templates (migration 000032).
package repository

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/reporttemplate/domain/entity"
)

// ReportTemplateRepository reads and changes report templates. Every statement
// binds its values and is scoped to the tenant.
type ReportTemplateRepository struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
}

// Row is one stored template.
type Row struct {
	ID        string `db:"id"`
	OwnerID   string `db:"owner_id"`
	NameFR    string `db:"name_fr"`
	NameEN    string `db:"name_en"`
	DotPhrase string `db:"dot_phrase"`
	ExamType  string `db:"exam_type"`
	Shared    bool   `db:"shared"`
	Version   int    `db:"version"`
	// Languages holds the codes of the languages the template is written in: "fr,en".
	Languages string `db:"languages"`
	// Content is empty in a list.
	Content   []byte    `db:"content"`
	CreatedAt time.Time `db:"created_at"`
	UpdatedAt time.Time `db:"updated_at"`
}

// VersionRow is one saved version of a template.
type VersionRow struct {
	Version   int       `db:"version"`
	NameFR    string    `db:"name_fr"`
	NameEN    string    `db:"name_en"`
	Content   []byte    `db:"content"`
	CreatedAt time.Time `db:"created_at"`
}

// Audit writes the MedLog event of a change with exec, inside its transaction:
// when it fails, the change is rolled back.
type Audit func(ctx context.Context, exec sqlx.ExecerContext, templateID string, version int) error

// DotPhraseTakenError refuses a second template with the same dot phrase. Name is
// that of the template which has it, empty when the user may not read that one.
type DotPhraseTakenError struct{ Name entity.Text }

func (*DotPhraseTakenError) Error() string { return apiError.ReportDotPhraseTaken }

// MaxListed bounds the templates of a list. The user's own come first and are at
// most entity.MaxTemplatesPerUser, so those of others never push them out.
const MaxListed = 5000

const (
	listed  = `CAST(id AS text) AS id, owner_id, name_fr, name_en, dot_phrase, exam_type, shared, version, languages, created_at, updated_at`
	columns = listed + `, content`
)

const (
	listSQL = `SELECT ` + listed + ` FROM report_templates
		WHERE tenant_id = $1 AND (owner_id = $2 OR shared) ORDER BY (owner_id = $2) DESC, dot_phrase, id LIMIT $3`
	countSQL = `SELECT count(*) FROM report_templates WHERE tenant_id = $1 AND owner_id = $2`
	getSQL   = `SELECT ` + columns + ` FROM report_templates
		WHERE tenant_id = $1 AND (owner_id = $2 OR shared) AND id = CAST($3 AS uuid)`
	insertSQL = `INSERT INTO report_templates (tenant_id, owner_id, name_fr, name_en, dot_phrase, exam_type, content, languages)
		VALUES ($1, $2, $3, $4, $5, $6, CAST($7 AS jsonb), $8) RETURNING ` + columns
	updateSQL = `UPDATE report_templates
		SET name_fr = $4, name_en = $5, dot_phrase = $6, exam_type = $7, content = CAST($8 AS jsonb), languages = $9, version = version + 1, updated_at = now()
		WHERE tenant_id = $1 AND owner_id = $2 AND id = CAST($3 AS uuid) RETURNING ` + columns
	shareSQL = `UPDATE report_templates SET shared = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = CAST($2 AS uuid) RETURNING ` + columns
	deleteSQL        = `DELETE FROM report_templates WHERE tenant_id = $1 AND owner_id = $2 AND id = CAST($3 AS uuid) RETURNING version`
	insertVersionSQL = `INSERT INTO report_template_versions (template_id, version, name_fr, name_en, content, created_by)
		VALUES (CAST($1 AS uuid), $2, $3, $4, CAST($5 AS jsonb), $6)`
	pruneVersionsSQL = `DELETE FROM report_template_versions WHERE template_id = CAST($1 AS uuid) AND version <= $2`
	listVersionsSQL  = `SELECT v.version, v.name_fr, v.name_en, v.content, v.created_at
		FROM report_template_versions v JOIN report_templates t ON t.id = v.template_id
		WHERE t.tenant_id = $1 AND t.owner_id = $2 AND t.id = CAST($3 AS uuid) ORDER BY v.version DESC`
	// $4: the template is, or is about to be, shared: nobody in the tenant may have the phrase.
	takenSQL = `SELECT name_fr, name_en, (owner_id = $2 OR shared) AS readable FROM report_templates
		WHERE tenant_id = $1 AND dot_phrase = $3 AND CAST(id AS text) <> $5 AND (owner_id = $2 OR shared OR $4)
		ORDER BY readable DESC LIMIT 1`
	// Changes of one tenant's phrases wait for each other: a phrase may be shared
	// by one member while another member creates it.
	lockSQL = `SELECT pg_advisory_xact_lock(hashtextextended('report_templates:' || $1, 0))`
)

func databaseError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New(apiError.MissingRecord)
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && postgresError.Code == "23505" {
		return &DotPhraseTakenError{}
	}
	log.Printf("[report templates] database error: %v", err)
	return errors.New(apiError.DatabaseError)
}

// change runs a change and its audit event in one transaction.
func (repository *ReportTemplateRepository) change(ctx context.Context, audit Audit, tenantID string, do func(tx *sqlx.Tx) (id string, version int, err error)) error {
	if audit == nil {
		return errors.New(apiError.ReportTemplateAuditUnavailable)
	}
	tx, err := repository.Begin()
	if err != nil {
		return databaseError(err)
	}
	defer func() { _ = tx.Rollback() }() // does nothing after a commit
	if _, err := tx.ExecContext(ctx, lockSQL, tenantID); err != nil {
		return databaseError(err)
	}
	id, version, err := do(tx)
	if err != nil {
		return err
	}
	if err := audit(ctx, tx, id, version); err != nil {
		return err
	}
	return databaseError(tx.Commit())
}

// LogUse writes the MedLog event of a use that changes nothing (an AI field written
// for a report), in a transaction of its own.
func (repository *ReportTemplateRepository) LogUse(ctx context.Context, templateID string, version int, audit Audit) error {
	if audit == nil {
		return errors.New(apiError.ReportTemplateAuditUnavailable)
	}
	tx, err := repository.Begin()
	if err != nil {
		return databaseError(err)
	}
	defer func() { _ = tx.Rollback() }() // does nothing after a commit
	if err := audit(ctx, tx, templateID, version); err != nil {
		return err
	}
	return databaseError(tx.Commit())
}

func requirePhraseFree(ctx context.Context, tx *sqlx.Tx, tenantID, ownerID, phrase string, shared bool, exceptID string) error {
	var taken struct {
		NameFR   string `db:"name_fr"`
		NameEN   string `db:"name_en"`
		Readable bool   `db:"readable"`
	}
	err := tx.GetContext(ctx, &taken, takenSQL, tenantID, ownerID, phrase, shared, exceptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return databaseError(err)
	}
	refused := &DotPhraseTakenError{}
	if taken.Readable {
		refused.Name = entity.Text{FR: taken.NameFR, EN: taken.NameEN}
	}
	return refused
}

// read runs read-only statements on the pool. The handler interface has named
// statements only, so a read opens a short transaction.
func (repository *ReportTemplateRepository) read(do func(tx *sqlx.Tx) error) error {
	tx, err := repository.Begin()
	if err != nil {
		return databaseError(err)
	}
	defer func() { _ = tx.Rollback() }()
	return databaseError(do(tx))
}

// List returns the user's templates and those shared in the tenant.
func (repository *ReportTemplateRepository) List(ctx context.Context, tenantID, userID string) ([]Row, error) {
	rows := []Row{}
	err := repository.read(func(tx *sqlx.Tx) error {
		return tx.SelectContext(ctx, &rows, listSQL, tenantID, userID, MaxListed)
	})
	if len(rows) == MaxListed {
		log.Printf("[report templates] the list of tenant %s is cut at %d templates", tenantID, MaxListed)
	}
	return rows, err
}

// Get returns a template the user owns or that is shared in the tenant.
func (repository *ReportTemplateRepository) Get(ctx context.Context, tenantID, userID, id string) (Row, error) {
	var row Row
	err := repository.read(func(tx *sqlx.Tx) error { return tx.GetContext(ctx, &row, getSQL, tenantID, userID, id) })
	return row, err
}

// Create stores a private template, version 1.
func (repository *ReportTemplateRepository) Create(ctx context.Context, tenantID string, data Row, audit Audit) (Row, error) {
	var row Row
	err := repository.change(ctx, audit, tenantID, func(tx *sqlx.Tx) (string, int, error) {
		var owned int
		if err := tx.GetContext(ctx, &owned, countSQL, tenantID, data.OwnerID); err != nil {
			return "", 0, databaseError(err)
		}
		if owned >= entity.MaxTemplatesPerUser {
			return "", 0, errors.New(apiError.ReportTemplateLimit)
		}
		if err := requirePhraseFree(ctx, tx, tenantID, data.OwnerID, data.DotPhrase, false, ""); err != nil {
			return "", 0, err
		}
		if err := tx.GetContext(ctx, &row, insertSQL, tenantID, data.OwnerID, data.NameFR, data.NameEN,
			data.DotPhrase, data.ExamType, string(data.Content), data.Languages); err != nil {
			return "", 0, databaseError(err)
		}
		return row.ID, row.Version, keepVersion(ctx, tx, row)
	})
	return row, err
}

// Update saves a new version of the owner's template. expected is the version the
// user edited; another one stored since is not overwritten. data.Shared is whether it was
// shared when the change was checked.
func (repository *ReportTemplateRepository) Update(ctx context.Context, tenantID string, data Row, expected int, audit Audit) (Row, error) {
	var row Row
	err := repository.change(ctx, audit, tenantID, func(tx *sqlx.Tx) (string, int, error) {
		var stored Row
		if err := tx.GetContext(ctx, &stored, getSQL+` AND owner_id = $2 FOR UPDATE`, tenantID, data.OwnerID, data.ID); err != nil {
			return "", 0, databaseError(err)
		}
		if stored.Version != expected {
			return "", 0, errors.New(apiError.ReportTemplateChanged)
		}
		// What the owner may change depends on it: shared or not meanwhile, the change was checked for another template.
		if stored.Shared != data.Shared {
			return "", 0, errors.New(apiError.ReportTemplateChanged)
		}
		if stored.DotPhrase != data.DotPhrase {
			if err := requirePhraseFree(ctx, tx, tenantID, data.OwnerID, data.DotPhrase, stored.Shared, data.ID); err != nil {
				return "", 0, err
			}
		}
		if err := tx.GetContext(ctx, &row, updateSQL, tenantID, data.OwnerID, data.ID, data.NameFR, data.NameEN,
			data.DotPhrase, data.ExamType, string(data.Content), data.Languages); err != nil {
			return "", 0, databaseError(err)
		}
		return row.ID, row.Version, keepVersion(ctx, tx, row)
	})
	return row, err
}

func keepVersion(ctx context.Context, tx *sqlx.Tx, row Row) error {
	if _, err := tx.ExecContext(ctx, insertVersionSQL, row.ID, row.Version, row.NameFR, row.NameEN, string(row.Content), row.OwnerID); err != nil {
		return databaseError(err)
	}
	_, err := tx.ExecContext(ctx, pruneVersionsSQL, row.ID, row.Version-entity.MaxStoredVersions)
	return databaseError(err)
}

// SetShared shares or unshares a template. Who may do it is decided by the service.
func (repository *ReportTemplateRepository) SetShared(ctx context.Context, tenantID string, row Row, shared bool, audit Audit) (Row, error) {
	var changed Row
	err := repository.change(ctx, audit, tenantID, func(tx *sqlx.Tx) (string, int, error) {
		// Read again under the lock: the phrase may have changed since.
		checked := row.Version
		if err := tx.GetContext(ctx, &row, getSQL+` FOR UPDATE`, tenantID, row.OwnerID, row.ID); err != nil {
			return "", 0, databaseError(err)
		}
		if shared {
			// Another version may hold what this user may not share.
			if row.Version != checked {
				return "", 0, errors.New(apiError.ReportTemplateChanged)
			}
			if err := requirePhraseFree(ctx, tx, tenantID, row.OwnerID, row.DotPhrase, true, row.ID); err != nil {
				return "", 0, err
			}
		}
		err := tx.GetContext(ctx, &changed, shareSQL, tenantID, row.ID, shared)
		return changed.ID, changed.Version, databaseError(err)
	})
	return changed, err
}

// Delete removes the owner's template and its versions.
func (repository *ReportTemplateRepository) Delete(ctx context.Context, tenantID, ownerID, id string, audit Audit) error {
	return repository.change(ctx, audit, tenantID, func(tx *sqlx.Tx) (string, int, error) {
		var version int
		err := tx.GetContext(ctx, &version, deleteSQL, tenantID, ownerID, id)
		return id, version, databaseError(err)
	})
}

// Versions returns the saved versions of the owner's template, newest first.
func (repository *ReportTemplateRepository) Versions(ctx context.Context, tenantID, ownerID, id string) ([]VersionRow, error) {
	rows := []VersionRow{}
	err := repository.read(func(tx *sqlx.Tx) error {
		return tx.SelectContext(ctx, &rows, listVersionsSQL, tenantID, ownerID, id)
	})
	return rows, err
}
