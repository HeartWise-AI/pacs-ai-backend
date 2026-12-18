package medlog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
)

const (
	sqlCutoverSchemaReady = `
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name = 'deployment_audit_cutover'`

	sqlMedLogSchemaReady = `
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name IN (
		         'medlog_outbox', 'medlog_chain', 'medlog_deployment_intents'
		       )`

	sqlCutoverGetGate = `
		SELECT site_id, generation, state,
		       COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		       quiesce_expires_at, activated_at,
		       COALESCE(last_reason_code, '') AS last_reason_code,
		       updated_at
		  FROM deployment_audit_cutover
		 WHERE site_id = :site_id`

	sqlCutoverEnsureInactive = `
		INSERT INTO deployment_audit_cutover (site_id, generation, state, updated_at)
		VALUES (:site_id, 0, 'inactive', :now)
		ON CONFLICT (site_id) DO NOTHING`

	sqlCutoverBeginQuiesce = `
		UPDATE deployment_audit_cutover
		   SET state = 'quiescing',
		       quiesce_token = CAST(:token AS uuid),
		       quiesce_expires_at = :expires_at,
		       last_reason_code = 'QUIESCE_REQUIRED',
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state = 'inactive'
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	sqlCutoverActivate = `
		UPDATE deployment_audit_cutover
		   SET state = 'active',
		       generation = generation + 1,
		       activated_at = :now,
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       last_reason_code = 'READY',
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state = 'quiescing'
		   AND CAST(quiesce_token AS text) = :token
		   AND quiesce_expires_at IS NOT NULL
		   AND quiesce_expires_at > :now
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	sqlCutoverAbortQuiesce = `
		UPDATE deployment_audit_cutover
		   SET state = 'inactive',
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       last_reason_code = NULL,
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state = 'quiescing'
		   AND CAST(quiesce_token AS text) = :token
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	// Expired quiesce returns to inactive without the original token when
	// activation never happened. Never auto-activates.
	sqlCutoverExpireQuiesce = `
		UPDATE deployment_audit_cutover
		   SET state = 'inactive',
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       last_reason_code = NULL,
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state = 'quiescing'
		   AND quiesce_expires_at IS NOT NULL
		   AND quiesce_expires_at <= :now
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	// Atomic clear: gate flip and emptiness checks share one statement so a
	// concurrent MedLog append cannot race between COUNT and UPDATE.
	// Single-site DB: ANY deployment outbox / unresolved intent blocks clear,
	// regardless of site_id spelling (noncanonical rows must not evade rollback).
	sqlCutoverClearActiveEmpty = `
		UPDATE deployment_audit_cutover
		   SET state = 'inactive',
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       activated_at = NULL,
		       last_reason_code = NULL,
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state IN ('active', 'rollback_review')
		   AND NOT EXISTS (
		         SELECT 1 FROM medlog_outbox
		          WHERE event_type = 'deployment'
		       )
		   AND NOT EXISTS (
		         SELECT 1 FROM medlog_deployment_intents
		          WHERE state <> 'acknowledged'
		             OR COALESCE(last_error_code, '') = 'RETRIES_EXHAUSTED'
		       )
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	sqlCutoverEnterRollbackReview = `
		UPDATE deployment_audit_cutover
		   SET state = 'rollback_review',
		       last_reason_code = :reason_code,
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       updated_at = :now
		 WHERE site_id = :site_id
		   AND state IN ('active', 'rollback_review')
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	// Single-site: count every deployment row regardless of site_id spelling.
	sqlCutoverCountDeploymentOutbox = `
		SELECT COUNT(*) FROM medlog_outbox
		 WHERE event_type = 'deployment'`

	// Automatically recoverable open intents (worker may still retry).
	sqlCutoverCountActionableIntents = `
		SELECT COUNT(*) FROM medlog_deployment_intents
		 WHERE state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(last_error_code, '') <> 'RETRIES_EXHAUSTED'`

	// Unresolved integrity conflicts: quarantined or RETRIES_EXHAUSTED rows
	// that must be explicitly resolved before cutover/rollback.
	sqlCutoverCountIntegrityConflictIntents = `
		SELECT COUNT(*) FROM medlog_deployment_intents
		 WHERE state = 'quarantined'
		    OR COALESCE(last_error_code, '') = 'RETRIES_EXHAUSTED'`

	// Discover every tenant with sealed clinical or deployment history plus
	// chain heads so missing clinical-only chain rows still fail readiness.
	sqlCutoverListTenants = `
		SELECT DISTINCT tenant_id FROM (
		    SELECT tenant_id FROM medlog_outbox
		     WHERE hash IS NOT NULL
		    UNION
		    SELECT tenant_id FROM medlog_chain
		) tenants
		 WHERE CAST(:after_tenant AS text) IS NULL OR tenant_id > :after_tenant
		 ORDER BY tenant_id
		 LIMIT :limit`

	sqlCutoverFenceTriggersReady = `
		SELECT COUNT(*) FROM pg_trigger t
		 JOIN pg_class c ON c.oid = t.tgrelid
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public'
		   AND NOT t.tgisinternal
		   AND t.tgenabled IN ('O', 'A')
		   AND (c.relname, t.tgname) IN (
		         ('deployment_audit_outbox', 'trigger_deployment_audit_outbox_cutover_gate'),
		         ('medlog_outbox', 'trigger_medlog_outbox_deployment_cutover_gate'),
		         ('medlog_deployment_intents', 'trigger_medlog_deployment_intents_cutover_gate')
		       )`

	sqlCutoverAnyNonInactive = `
		SELECT EXISTS (
		    SELECT 1 FROM deployment_audit_cutover WHERE state <> 'inactive'
		)`

	sqlCutoverAnyDurable = `
		SELECT EXISTS (
		    SELECT 1 FROM deployment_audit_cutover
		     WHERE state IN ('active', 'rollback_review')
		)`

	// Taken inside MedLog deployment append transactions so Activate/Quiesce
	// row UPDATEs serialize against writers (FOR SHARE vs FOR UPDATE).
	sqlCutoverLockGateForShare = `
		SELECT state FROM deployment_audit_cutover
		 WHERE site_id = :site_id
		   FOR SHARE`

	sqlCutoverAdvisoryLock = `SELECT pg_advisory_xact_lock(hashtext($1))`

	// Recheck inside cutover txs after advisory locks: any A5 outbox row
	// (including unknown/blank/other sites) or advanced chain evidence blocks.
	sqlCutoverCountA5Evidence = `
		SELECT
		  (SELECT COUNT(*) FROM deployment_audit_outbox) AS outbox_rows,
		  (SELECT COUNT(*) FROM deployment_audit_chain
		    WHERE last_seq > 0
		       OR (last_hash IS DISTINCT FROM :genesis_hash AND last_hash <> '')
		  ) AS advanced_chain_rows`

	sqlCutoverLocalChainDocs = `
		SELECT document FROM medlog_outbox
		 WHERE tenant_id = :tenant_id
		   AND hash IS NOT NULL
		   AND rejected_at IS NULL
		 ORDER BY chain_seq`

	sqlCutoverLocalChainHead = `
		SELECT last_seq, last_hash FROM medlog_chain WHERE tenant_id = :tenant_id`
)

// PostgresCutoverStore is the production cutover gate store.
type PostgresCutoverStore struct {
	DB *sqlx.DB
}

func (store *PostgresCutoverStore) Healthy(ctx context.Context) error {
	if store == nil || store.DB == nil {
		return errors.New(ReasonStoreInaccessible)
	}
	var one int
	return store.DB.QueryRowxContext(ctx, `SELECT 1`).Scan(&one)
}

func (store *PostgresCutoverStore) SchemaReady(ctx context.Context) (bool, error) {
	var count int
	if err := store.DB.QueryRowxContext(ctx, sqlCutoverSchemaReady).Scan(&count); err != nil {
		return false, err
	}
	return count >= 1, nil
}

func (store *PostgresCutoverStore) MedLogSchemaReady(ctx context.Context) (bool, error) {
	var count int
	if err := store.DB.QueryRowxContext(ctx, sqlMedLogSchemaReady).Scan(&count); err != nil {
		return false, err
	}
	return count >= 3, nil
}

const (
	cutoverSitesLockKey = "deployment_audit_cutover:__sites__"
)

func cutoverSiteLockKey(siteID string) string {
	return "deployment_audit_cutover:" + strings.ToLower(strings.TrimSpace(siteID))
}

func (store *PostgresCutoverStore) GetGate(ctx context.Context, siteID string) (CutoverGate, error) {
	siteID = strings.TrimSpace(siteID)
	now := time.Now().UTC()
	if expired, err := store.expireQuiesce(ctx, siteID, now); err != nil {
		return CutoverGate{}, err
	} else if expired.SiteID != "" {
		return expired, nil
	}
	gate, err := store.scanGate(ctx, store.DB, sqlCutoverGetGate, map[string]interface{}{"site_id": siteID})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{SiteID: siteID, State: CutoverInactive}, nil
	}
	return gate, err
}

// PeekGate reads the gate without writing. Expired quiesce is reported as
// inactive in-memory only (no UPDATE) so Preflight/GateSnapshot stay read-only.
func (store *PostgresCutoverStore) PeekGate(ctx context.Context, siteID string, now time.Time) (CutoverGate, error) {
	siteID = strings.TrimSpace(siteID)
	gate, err := store.scanGate(ctx, store.DB, sqlCutoverGetGate, map[string]interface{}{"site_id": siteID})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{SiteID: siteID, State: CutoverInactive}, nil
	}
	if err != nil {
		return CutoverGate{}, err
	}
	if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now.UTC()) {
		gate.State = CutoverInactive
		gate.QuiesceToken = ""
		gate.QuiesceExpiresAt = nil
		gate.LastReasonCode = ""
	}
	return gate, nil
}

func (store *PostgresCutoverStore) expireQuiesce(ctx context.Context, siteID string, now time.Time) (CutoverGate, error) {
	gate, err := store.scanGate(ctx, store.DB, sqlCutoverExpireQuiesce, map[string]interface{}{
		"site_id": siteID, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, nil
	}
	return gate, err
}

func (store *PostgresCutoverStore) withCutoverTx(
	ctx context.Context,
	siteID string,
	fn func(tx *sqlx.Tx) (CutoverGate, error),
) (CutoverGate, error) {
	tx, err := store.DB.BeginTxx(ctx, nil)
	if err != nil {
		return CutoverGate{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Lock order matches triggers: __sites__ then per-site.
	if _, err := tx.ExecContext(ctx, sqlCutoverAdvisoryLock, cutoverSitesLockKey); err != nil {
		return CutoverGate{}, err
	}
	if _, err := tx.ExecContext(ctx, sqlCutoverAdvisoryLock, cutoverSiteLockKey(siteID)); err != nil {
		return CutoverGate{}, err
	}
	gate, err := fn(tx)
	if err != nil {
		return CutoverGate{}, err
	}
	if err := tx.Commit(); err != nil {
		return CutoverGate{}, err
	}
	return gate, nil
}

func (store *PostgresCutoverStore) assertA5EmptyTx(ctx context.Context, tx *sqlx.Tx) error {
	compiled, args, err := sqlx.Named(sqlCutoverCountA5Evidence, map[string]interface{}{
		"genesis_hash": GenesisHash,
	})
	if err != nil {
		return err
	}
	compiled = store.DB.Rebind(compiled)
	var outboxRows, advancedChainRows int64
	if err := tx.QueryRowxContext(ctx, compiled, args...).Scan(&outboxRows, &advancedChainRows); err != nil {
		return err
	}
	if outboxRows > 0 || advancedChainRows > 0 {
		return errors.New(ReasonA5NotReady)
	}
	return nil
}

func (store *PostgresCutoverStore) BeginQuiesce(ctx context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error) {
	expires := now.Add(ttl)
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		if _, err := tx.NamedExecContext(ctx, sqlCutoverEnsureInactive, map[string]interface{}{
			"site_id": siteID, "now": now,
		}); err != nil {
			return CutoverGate{}, err
		}
		if err := store.assertA5EmptyTx(ctx, tx); err != nil {
			return CutoverGate{}, err
		}
		gate, err := store.scanGate(ctx, tx, sqlCutoverBeginQuiesce, map[string]interface{}{
			"site_id": siteID, "token": token, "expires_at": expires, "now": now,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return CutoverGate{}, errors.New(ReasonQuiesceConflict)
		}
		return gate, err
	})
}

func (store *PostgresCutoverStore) Activate(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		if err := store.assertA5EmptyTx(ctx, tx); err != nil {
			return CutoverGate{}, err
		}
		gate, err := store.scanGate(ctx, tx, sqlCutoverActivate, map[string]interface{}{
			"site_id": siteID, "token": token, "now": now,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return CutoverGate{}, errors.New(ReasonQuiesceConflict)
		}
		return gate, err
	})
}

func (store *PostgresCutoverStore) AbortQuiesce(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	token = strings.TrimSpace(token)
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		if token != "" {
			gate, err := store.scanGate(ctx, tx, sqlCutoverAbortQuiesce, map[string]interface{}{
				"site_id": siteID, "token": token, "now": now,
			})
			if err == nil {
				return gate, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return CutoverGate{}, err
			}
		}
		gate, err := store.scanGate(ctx, tx, sqlCutoverExpireQuiesce, map[string]interface{}{
			"site_id": siteID, "now": now,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return CutoverGate{}, errors.New(ReasonQuiesceConflict)
		}
		return gate, err
	})
}

func (store *PostgresCutoverStore) ClearActiveWhenEmpty(ctx context.Context, siteID string, now time.Time) (CutoverGate, error) {
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		gate, err := store.scanGate(ctx, tx, sqlCutoverClearActiveEmpty, map[string]interface{}{
			"site_id": siteID, "now": now,
		})
		if err == nil {
			return gate, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CutoverGate{}, err
		}
		current, getErr := store.scanGate(ctx, tx, sqlCutoverGetGate, map[string]interface{}{"site_id": siteID})
		if errors.Is(getErr, sql.ErrNoRows) {
			return CutoverGate{}, errors.New(ReasonNotActive)
		}
		if getErr != nil {
			return CutoverGate{}, getErr
		}
		if current.State != CutoverActive && current.State != CutoverRollbackReview {
			return CutoverGate{}, errors.New(ReasonNotActive)
		}
		return CutoverGate{}, errors.New(ReasonHistorySplit)
	})
}

func (store *PostgresCutoverStore) EnterRollbackReview(ctx context.Context, siteID, reasonCode string, now time.Time) (CutoverGate, error) {
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		gate, err := store.scanGate(ctx, tx, sqlCutoverEnterRollbackReview, map[string]interface{}{
			"site_id": siteID, "reason_code": reasonCode, "now": now,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return CutoverGate{}, errors.New(ReasonNotActive)
		}
		return gate, err
	})
}

func (store *PostgresCutoverStore) CountDeploymentOutbox(ctx context.Context, siteID string) (int64, error) {
	_ = siteID
	var count int64
	err := store.DB.QueryRowxContext(ctx, sqlCutoverCountDeploymentOutbox).Scan(&count)
	return count, err
}

func (store *PostgresCutoverStore) CountActionableIntents(ctx context.Context, siteID string, now time.Time) (int64, error) {
	_ = siteID
	_ = now
	var count int64
	err := store.DB.QueryRowxContext(ctx, sqlCutoverCountActionableIntents).Scan(&count)
	return count, err
}

func (store *PostgresCutoverStore) CountIntegrityConflictIntents(ctx context.Context, siteID string) (int64, error) {
	_ = siteID
	var count int64
	err := store.DB.QueryRowxContext(ctx, sqlCutoverCountIntegrityConflictIntents).Scan(&count)
	return count, err
}

func (store *PostgresCutoverStore) ListTenantIDsForLocalVerify(ctx context.Context, limit int) ([]string, error) {
	pageSize := limit
	if pageSize <= 0 {
		pageSize = 32
	}
	var (
		all         []string
		afterTenant interface{}
	)
	for {
		compiled, args, err := sqlx.Named(sqlCutoverListTenants, map[string]interface{}{
			"after_tenant": afterTenant,
			"limit":        pageSize,
		})
		if err != nil {
			return nil, err
		}
		compiled = store.DB.Rebind(compiled)
		var page []string
		if err := store.DB.SelectContext(ctx, &page, compiled, args...); err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			return all, nil
		}
		afterTenant = page[len(page)-1]
	}
}

func (store *PostgresCutoverStore) verifyLocalTenantChainQuerier(
	ctx context.Context,
	q gateQuerier,
	selecter interface {
		SelectContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
	},
	tenantID string,
) error {
	compiled, args, err := sqlx.Named(sqlCutoverLocalChainDocs, map[string]interface{}{"tenant_id": tenantID})
	if err != nil {
		return err
	}
	compiled = store.DB.Rebind(compiled)
	var docs [][]byte
	if err := selecter.SelectContext(ctx, &docs, compiled, args...); err != nil {
		return err
	}
	headCompiled, headArgs, err := sqlx.Named(sqlCutoverLocalChainHead, map[string]interface{}{"tenant_id": tenantID})
	if err != nil {
		return err
	}
	headCompiled = store.DB.Rebind(headCompiled)
	var lastSeq int64
	var lastHash string
	headErr := q.QueryRowxContext(ctx, headCompiled, headArgs...).Scan(&lastSeq, &lastHash)
	if errors.Is(headErr, sql.ErrNoRows) {
		if len(docs) == 0 {
			return nil
		}
		return errors.New(ReasonMedLogChainInvalid)
	}
	if headErr != nil {
		return headErr
	}
	advanced := lastSeq > 0 || (lastHash != "" && lastHash != GenesisHash)
	if len(docs) == 0 {
		if advanced {
			return errors.New(ReasonMedLogChainInvalid)
		}
		return nil
	}
	verifier := NewVerifier(0, GenesisHash)
	for _, raw := range docs {
		if err := verifier.Add(raw); err != nil {
			return errors.New(ReasonMedLogChainInvalid)
		}
	}
	report := verifier.Report()
	if report.LastSeq != lastSeq || report.LastHash != lastHash {
		return errors.New(ReasonMedLogChainInvalid)
	}
	return nil
}

func (store *PostgresCutoverStore) VerifyLocalTenantChain(ctx context.Context, tenantID string) error {
	return store.verifyLocalTenantChainQuerier(ctx, store.DB, store.DB, tenantID)
}

func (store *PostgresCutoverStore) VerifyAllLocalChains(ctx context.Context) (int, error) {
	tx, err := store.DB.BeginTxx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	const pageSize = 32
	var (
		all         []string
		afterTenant interface{}
	)
	for {
		compiled, args, err := sqlx.Named(sqlCutoverListTenants, map[string]interface{}{
			"after_tenant": afterTenant,
			"limit":        pageSize,
		})
		if err != nil {
			return 0, err
		}
		compiled = store.DB.Rebind(compiled)
		var page []string
		if err := tx.SelectContext(ctx, &page, compiled, args...); err != nil {
			return 0, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			break
		}
		afterTenant = page[len(page)-1]
	}
	for _, tenantID := range all {
		if err := store.verifyLocalTenantChainQuerier(ctx, tx, tx, tenantID); err != nil {
			return 0, err
		}
	}
	return len(all), nil
}

func (store *PostgresCutoverStore) FenceTriggersReady(ctx context.Context) (bool, error) {
	var count int
	if err := store.DB.QueryRowxContext(ctx, sqlCutoverFenceTriggersReady).Scan(&count); err != nil {
		return false, err
	}
	return count >= len(FenceTriggerNames()), nil
}

func (store *PostgresCutoverStore) AnyNonInactiveGate(ctx context.Context) (bool, error) {
	var any bool
	if err := store.DB.QueryRowxContext(ctx, sqlCutoverAnyNonInactive).Scan(&any); err != nil {
		return false, err
	}
	return any, nil
}

func (store *PostgresCutoverStore) AnyDurableCutoverGate(ctx context.Context) (bool, error) {
	var any bool
	if err := store.DB.QueryRowxContext(ctx, sqlCutoverAnyDurable).Scan(&any); err != nil {
		return false, err
	}
	return any, nil
}

type gateQuerier interface {
	QueryRowxContext(ctx context.Context, query string, args ...interface{}) *sqlx.Row
}

func (store *PostgresCutoverStore) scanGate(
	ctx context.Context,
	q gateQuerier,
	statement string,
	args map[string]interface{},
) (CutoverGate, error) {
	compiled, namedArgs, err := sqlx.Named(statement, args)
	if err != nil {
		return CutoverGate{}, err
	}
	compiled = store.DB.Rebind(compiled)
	var row struct {
		SiteID           string     `db:"site_id"`
		Generation       int64      `db:"generation"`
		State            string     `db:"state"`
		QuiesceToken     string     `db:"quiesce_token"`
		QuiesceExpiresAt *time.Time `db:"quiesce_expires_at"`
		ActivatedAt      *time.Time `db:"activated_at"`
		LastReasonCode   string     `db:"last_reason_code"`
		UpdatedAt        time.Time  `db:"updated_at"`
	}
	if err := q.QueryRowxContext(ctx, compiled, namedArgs...).StructScan(&row); err != nil {
		return CutoverGate{}, err
	}
	return CutoverGate{
		SiteID:           row.SiteID,
		Generation:       row.Generation,
		State:            row.State,
		QuiesceToken:     row.QuiesceToken,
		QuiesceExpiresAt: row.QuiesceExpiresAt,
		ActivatedAt:      row.ActivatedAt,
		LastReasonCode:   row.LastReasonCode,
		UpdatedAt:        row.UpdatedAt,
	}, nil
}

// MemoryCutoverStore is an in-process gate for synthetic tests.
type MemoryCutoverStore struct {
	mu                 sync.Mutex
	SchemaOK           bool
	SchemaErr          error
	MedLogSchemaOK     bool
	HealthyErr         error
	GateBySite         map[string]CutoverGate
	DeploymentCount    map[string]int64
	ActionableIntents  map[string]int64
	IntegrityConflicts map[string]int64
	Tenants            []string
	ChainErrByTenant   map[string]error
	FenceTriggersOK    bool
	Writes             int
}

func NewMemoryCutoverStore() *MemoryCutoverStore {
	return &MemoryCutoverStore{
		SchemaOK:           true,
		MedLogSchemaOK:     true,
		FenceTriggersOK:    true,
		GateBySite:         map[string]CutoverGate{},
		DeploymentCount:    map[string]int64{},
		ActionableIntents:  map[string]int64{},
		IntegrityConflicts: map[string]int64{},
		ChainErrByTenant:   map[string]error{},
	}
}

func (m *MemoryCutoverStore) Healthy(context.Context) error {
	if m.HealthyErr != nil {
		return m.HealthyErr
	}
	return nil
}

func (m *MemoryCutoverStore) SchemaReady(context.Context) (bool, error) {
	if m.SchemaErr != nil {
		return false, m.SchemaErr
	}
	return m.SchemaOK, nil
}

func (m *MemoryCutoverStore) MedLogSchemaReady(context.Context) (bool, error) {
	return m.MedLogSchemaOK, nil
}

func (m *MemoryCutoverStore) GetGate(_ context.Context, siteID string) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gate, ok := m.GateBySite[siteID]
	if !ok {
		gate = CutoverGate{SiteID: siteID, State: CutoverInactive, UpdatedAt: time.Now().UTC()}
		m.GateBySite[siteID] = gate
		return gate, nil
	}
	now := time.Now().UTC()
	if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now) {
		gate.State = CutoverInactive
		gate.QuiesceToken = ""
		gate.QuiesceExpiresAt = nil
		gate.LastReasonCode = ""
		gate.UpdatedAt = now
		m.GateBySite[siteID] = gate
		m.Writes++
	}
	return gate, nil
}

func (m *MemoryCutoverStore) PeekGate(_ context.Context, siteID string, now time.Time) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gate, ok := m.GateBySite[siteID]
	if !ok {
		return CutoverGate{SiteID: siteID, State: CutoverInactive}, nil
	}
	if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now.UTC()) {
		gate.State = CutoverInactive
		gate.QuiesceToken = ""
		gate.QuiesceExpiresAt = nil
		gate.LastReasonCode = ""
		// Read-only view: do not persist and do not increment Writes.
	}
	return gate, nil
}

func (m *MemoryCutoverStore) BeginQuiesce(_ context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	gate, ok := m.GateBySite[siteID]
	if !ok {
		gate = CutoverGate{SiteID: siteID, State: CutoverInactive}
	}
	if gate.State != CutoverInactive {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	expires := now.Add(ttl)
	gate.State = CutoverQuiescing
	gate.QuiesceToken = token
	gate.QuiesceExpiresAt = &expires
	gate.LastReasonCode = ReasonQuiesceRequired
	gate.UpdatedAt = now
	m.GateBySite[siteID] = gate
	return gate, nil
}

func (m *MemoryCutoverStore) Activate(_ context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	gate, ok := m.GateBySite[siteID]
	if !ok || gate.State != CutoverQuiescing || gate.QuiesceToken != token {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	if gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now) {
		return CutoverGate{}, errors.New(ReasonQuiesceExpired)
	}
	gate.State = CutoverActive
	gate.Generation++
	gate.ActivatedAt = &now
	gate.QuiesceToken = ""
	gate.QuiesceExpiresAt = nil
	gate.LastReasonCode = ReasonCutoverReady
	gate.UpdatedAt = now
	m.GateBySite[siteID] = gate
	return gate, nil
}

func (m *MemoryCutoverStore) AbortQuiesce(_ context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	gate, ok := m.GateBySite[siteID]
	if !ok || gate.State != CutoverQuiescing {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	token = strings.TrimSpace(token)
	expired := gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now)
	if token != "" && gate.QuiesceToken == token {
		// ok
	} else if expired {
		// expired quiesce may abort without the original token
	} else {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	gate.State = CutoverInactive
	gate.QuiesceToken = ""
	gate.QuiesceExpiresAt = nil
	gate.LastReasonCode = ""
	gate.UpdatedAt = now
	m.GateBySite[siteID] = gate
	return gate, nil
}

func (m *MemoryCutoverStore) ClearActiveWhenEmpty(_ context.Context, siteID string, now time.Time) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	gate, ok := m.GateBySite[siteID]
	if !ok || (gate.State != CutoverActive && gate.State != CutoverRollbackReview) {
		return CutoverGate{}, errors.New(ReasonNotActive)
	}
	for _, n := range m.DeploymentCount {
		if n > 0 {
			return CutoverGate{}, errors.New(ReasonHistorySplit)
		}
	}
	for _, n := range m.ActionableIntents {
		if n > 0 {
			return CutoverGate{}, errors.New(ReasonHistorySplit)
		}
	}
	for _, n := range m.IntegrityConflicts {
		if n > 0 {
			return CutoverGate{}, errors.New(ReasonHistorySplit)
		}
	}
	gate.State = CutoverInactive
	gate.QuiesceToken = ""
	gate.QuiesceExpiresAt = nil
	gate.ActivatedAt = nil
	gate.LastReasonCode = ""
	gate.UpdatedAt = now
	m.GateBySite[siteID] = gate
	return gate, nil
}

func (m *MemoryCutoverStore) EnterRollbackReview(_ context.Context, siteID, reasonCode string, now time.Time) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	gate, ok := m.GateBySite[siteID]
	if !ok || (gate.State != CutoverActive && gate.State != CutoverRollbackReview) {
		return CutoverGate{}, errors.New(ReasonNotActive)
	}
	gate.State = CutoverRollbackReview
	gate.LastReasonCode = reasonCode
	gate.QuiesceToken = ""
	gate.QuiesceExpiresAt = nil
	gate.UpdatedAt = now
	m.GateBySite[siteID] = gate
	return gate, nil
}

func (m *MemoryCutoverStore) CountDeploymentOutbox(_ context.Context, siteID string) (int64, error) {
	_ = siteID
	var total int64
	for _, n := range m.DeploymentCount {
		total += n
	}
	return total, nil
}

func (m *MemoryCutoverStore) CountActionableIntents(_ context.Context, siteID string, _ time.Time) (int64, error) {
	_ = siteID
	var total int64
	for _, n := range m.ActionableIntents {
		total += n
	}
	return total, nil
}

func (m *MemoryCutoverStore) CountIntegrityConflictIntents(_ context.Context, siteID string) (int64, error) {
	_ = siteID
	var total int64
	for _, n := range m.IntegrityConflicts {
		total += n
	}
	return total, nil
}

func (m *MemoryCutoverStore) ListTenantIDsForLocalVerify(context.Context, int) ([]string, error) {
	return append([]string{}, m.Tenants...), nil
}

func (m *MemoryCutoverStore) VerifyLocalTenantChain(_ context.Context, tenantID string) error {
	if err := m.ChainErrByTenant[tenantID]; err != nil {
		return err
	}
	return nil
}

func (m *MemoryCutoverStore) VerifyAllLocalChains(ctx context.Context) (int, error) {
	tenants, err := m.ListTenantIDsForLocalVerify(ctx, 32)
	if err != nil {
		return 0, err
	}
	for _, tenantID := range tenants {
		if err := m.VerifyLocalTenantChain(ctx, tenantID); err != nil {
			return 0, err
		}
	}
	return len(tenants), nil
}

func (m *MemoryCutoverStore) FenceTriggersReady(context.Context) (bool, error) {
	return m.FenceTriggersOK, nil
}

func (m *MemoryCutoverStore) AnyNonInactiveGate(_ context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, gate := range m.GateBySite {
		if gate.State != CutoverInactive {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryCutoverStore) AnyDurableCutoverGate(_ context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, gate := range m.GateBySite {
		if gate.State == CutoverActive || gate.State == CutoverRollbackReview {
			return true, nil
		}
	}
	return false, nil
}

var (
	_ CutoverStore = (*PostgresCutoverStore)(nil)
	_ CutoverStore = (*MemoryCutoverStore)(nil)
)
