package medlog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"

	"github.com/jmoiron/sqlx"
)

const (
	sqlCutoverSchemaInspect = `
		SELECT
		  EXISTS (
		      SELECT 1 FROM information_schema.tables
		       WHERE table_schema = 'public'
		         AND table_name = 'deployment_audit_cutover'
		  ) AS cutover_present,
		  EXISTS (
		      SELECT 1 FROM information_schema.tables
		       WHERE table_schema = 'public'
		         AND table_name = 'deployment_audit_admission'
		  ) AS admission_present`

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

	// Activate rechecks quiesce_expires_at against the DB clock after advisory
	// locks so a waiter cannot activate a token that expired while blocked.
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
		   AND quiesce_expires_at > clock_timestamp()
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
	// activation never happened. Never auto-activates. Expiry uses the DB clock.
	sqlCutoverExpireQuiesce = `
		UPDATE deployment_audit_cutover
		   SET state = 'inactive',
		       quiesce_token = NULL,
		       quiesce_expires_at = NULL,
		       last_reason_code = NULL,
		       updated_at = clock_timestamp()
		 WHERE site_id = :site_id
		   AND state = 'quiescing'
		   AND quiesce_expires_at IS NOT NULL
		   AND quiesce_expires_at <= clock_timestamp()
		RETURNING site_id, generation, state,
		          COALESCE(CAST(quiesce_token AS text), '') AS quiesce_token,
		          quiesce_expires_at, activated_at,
		          COALESCE(last_reason_code, '') AS last_reason_code,
		          updated_at`

	// PeekGate soft-expires quiescing rows in the SELECT using clock_timestamp
	// (read-only; no UPDATE).
	sqlCutoverPeekGate = `
		SELECT site_id, generation,
		       CASE
		         WHEN state = 'quiescing'
		          AND quiesce_expires_at IS NOT NULL
		          AND quiesce_expires_at <= clock_timestamp()
		         THEN 'inactive'
		         ELSE state
		       END AS state,
		       CASE
		         WHEN state = 'quiescing'
		          AND quiesce_expires_at IS NOT NULL
		          AND quiesce_expires_at <= clock_timestamp()
		         THEN ''
		         ELSE COALESCE(CAST(quiesce_token AS text), '')
		       END AS quiesce_token,
		       CASE
		         WHEN state = 'quiescing'
		          AND quiesce_expires_at IS NOT NULL
		          AND quiesce_expires_at <= clock_timestamp()
		         THEN NULL
		         ELSE quiesce_expires_at
		       END AS quiesce_expires_at,
		       activated_at,
		       CASE
		         WHEN state = 'quiescing'
		          AND quiesce_expires_at IS NOT NULL
		          AND quiesce_expires_at <= clock_timestamp()
		         THEN ''
		         ELSE COALESCE(last_reason_code, '')
		       END AS last_reason_code,
		       updated_at
		  FROM deployment_audit_cutover
		 WHERE site_id = :site_id`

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

	// Expired quiesce is treated as inactive for fencing/preflight. Active and
	// rollback_review never expire.
	sqlCutoverAnyNonInactive = `
		SELECT EXISTS (
		    SELECT 1 FROM deployment_audit_cutover
		     WHERE state IN ('active', 'rollback_review')
		        OR (
		             state = 'quiescing'
		         AND (quiesce_expires_at IS NULL OR quiesce_expires_at > clock_timestamp())
		           )
		)`

	// Only pre-create admitted rows TTL-expire. Uncertain outcomes never expire.
	sqlAdmissionPurgeExpired = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'abandoned'
		 WHERE completed_at IS NULL
		   AND outcome = 'admitted'
		   AND expires_at <= clock_timestamp()`

	sqlAdmissionHasOpen = `
		SELECT EXISTS (
		    SELECT 1 FROM deployment_audit_admission
		     WHERE completed_at IS NULL
		       AND (
		             outcome = 'firestore_uncertain'
		          OR (
		               outcome = 'admitted'
		           AND expires_at > clock_timestamp()
		             )
		           )
		)`

	sqlAdmissionInsert = `
		INSERT INTO deployment_audit_admission (
		    operation_id, writer_mode, outcome, admitted_at, expires_at
		) VALUES (
		    :operation_id, :writer_mode, 'admitted', :now, :expires_at
		)`

	sqlAdmissionConfirm = `
		UPDATE deployment_audit_admission
		   SET expires_at = :expires_at,
		       outcome = 'firestore_uncertain'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome = 'admitted'
		   AND expires_at > clock_timestamp()
		RETURNING expires_at`

	sqlAdmissionComplete = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'committed_audited'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome IN ('admitted', 'firestore_uncertain')
		   AND expires_at > clock_timestamp()`

	sqlAdmissionYield = `
		UPDATE deployment_audit_admission
		   SET expires_at = LEAST(expires_at, clock_timestamp())
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome = 'firestore_uncertain'`

	sqlAdmissionCompleteRecovered = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'committed_audited'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome = 'firestore_uncertain'
		   AND expires_at <= clock_timestamp()`

	// Abort only pre-create admitted rows. Uncertain stays open (0 rows).
	sqlAdmissionAbort = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'abandoned'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome = 'admitted'`

	sqlAdmissionReject = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'definitively_rejected'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome IN ('admitted', 'firestore_uncertain')`

	sqlAdmissionResolve = `
		UPDATE deployment_audit_admission
		   SET completed_at = clock_timestamp(),
		       outcome = 'operator_resolved'
		 WHERE operation_id = :operation_id
		   AND completed_at IS NULL
		   AND outcome = 'firestore_uncertain'`

	// Wait for concurrent completion to commit before reporting a row as
	// recoverable. No database locks are held across the Firestore calls.
	sqlAdmissionListUncertain = `
		SELECT CAST(admission_id AS text) AS admission_id,
		       operation_id, writer_mode, outcome,
		       admitted_at, expires_at, completed_at,
		       expires_at <= clock_timestamp() AS recovery_ready
		  FROM deployment_audit_admission
		 WHERE completed_at IS NULL
		   AND outcome = 'firestore_uncertain'
		 ORDER BY admitted_at FOR SHARE`

	sqlAdmissionGet = `
		SELECT CAST(admission_id AS text) AS admission_id,
		       operation_id, writer_mode, outcome,
		       admitted_at, expires_at, completed_at
		  FROM deployment_audit_admission
		 WHERE operation_id = :operation_id
		 ORDER BY admitted_at DESC
		 LIMIT 1`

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

func (store *PostgresCutoverStore) InspectCutoverSchema(ctx context.Context) (CutoverSchemaInspection, error) {
	var insp CutoverSchemaInspection
	if err := store.DB.QueryRowxContext(ctx, sqlCutoverSchemaInspect).Scan(
		&insp.CutoverPresent, &insp.AdmissionPresent,
	); err != nil {
		return CutoverSchemaInspection{}, err
	}
	return insp, nil
}

func (store *PostgresCutoverStore) SchemaReady(ctx context.Context) (bool, error) {
	insp, err := store.InspectCutoverSchema(ctx)
	if err != nil {
		return false, err
	}
	if insp.Partial() {
		return false, errors.New(ReasonCutoverSchemaInconsistent)
	}
	return insp.Ready(), nil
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
	if expired, err := store.expireQuiesce(ctx, siteID); err != nil {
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
// inactive via clock_timestamp() in SQL (no UPDATE) so Preflight/GateSnapshot
// stay read-only. The now argument is retained for CutoverStore callers.
func (store *PostgresCutoverStore) PeekGate(ctx context.Context, siteID string, now time.Time) (CutoverGate, error) {
	_ = now
	siteID = strings.TrimSpace(siteID)
	gate, err := store.scanGate(ctx, store.DB, sqlCutoverPeekGate, map[string]interface{}{"site_id": siteID})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{SiteID: siteID, State: CutoverInactive}, nil
	}
	return gate, err
}

func (store *PostgresCutoverStore) expireQuiesce(ctx context.Context, siteID string) (CutoverGate, error) {
	gate, err := store.scanGate(ctx, store.DB, sqlCutoverExpireQuiesce, map[string]interface{}{
		"site_id": siteID,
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

func (store *PostgresCutoverStore) refuseOpenAdmissionsTx(ctx context.Context, tx *sqlx.Tx) error {
	if _, err := tx.ExecContext(ctx, sqlAdmissionPurgeExpired); err != nil {
		return err
	}
	var open bool
	if err := tx.QueryRowxContext(ctx, sqlAdmissionHasOpen).Scan(&open); err != nil {
		return err
	}
	if open {
		return errors.New(ReasonAdmissionInFlight)
	}
	return nil
}

func (store *PostgresCutoverStore) BeginQuiesce(ctx context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error) {
	expires := now.Add(ttl)
	return store.withCutoverTx(ctx, siteID, func(tx *sqlx.Tx) (CutoverGate, error) {
		if err := store.refuseOpenAdmissionsTx(ctx, tx); err != nil {
			return CutoverGate{}, err
		}
		// Expired quiesce → inactive so a fresh quiesce can proceed.
		_, _ = store.scanGate(ctx, tx, sqlCutoverExpireQuiesce, map[string]interface{}{
			"site_id": siteID,
		})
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
		if err := store.refuseOpenAdmissionsTx(ctx, tx); err != nil {
			return CutoverGate{}, err
		}
		if err := store.assertA5EmptyTx(ctx, tx); err != nil {
			return CutoverGate{}, err
		}
		gate, err := store.scanGate(ctx, tx, sqlCutoverActivate, map[string]interface{}{
			"site_id": siteID, "token": token, "now": now,
		})
		if errors.Is(err, sql.ErrNoRows) {
			current, getErr := store.scanGate(ctx, tx, sqlCutoverGetGate, map[string]interface{}{"site_id": siteID})
			if getErr == nil && current.State == CutoverQuiescing && current.QuiesceToken == token {
				return CutoverGate{}, errors.New(ReasonQuiesceExpired)
			}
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
			"site_id": siteID,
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

func (store *PostgresCutoverStore) withSitesLock(
	ctx context.Context,
	fn func(tx *sqlx.Tx) error,
) error {
	tx, err := store.DB.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, sqlCutoverAdvisoryLock, cutoverSitesLockKey); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (store *PostgresCutoverStore) assertWriterAllowedTx(
	ctx context.Context,
	tx *sqlx.Tx,
	writerMode string,
) error {
	var any bool
	if err := tx.QueryRowxContext(ctx, sqlCutoverAnyNonInactive).Scan(&any); err != nil {
		return err
	}
	switch writerMode {
	case WriterA5:
		if any {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return nil
	case WriterMedLog:
		if !any {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		var state string
		err := tx.QueryRowxContext(ctx, `
			SELECT state FROM deployment_audit_cutover
			 WHERE state = 'active'
			 LIMIT 1`).Scan(&state)
		if err != nil || state != CutoverActive {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return nil
	default:
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
}

func (store *PostgresCutoverStore) AdmitDeploymentStart(
	ctx context.Context,
	operationID, writerMode string,
	now time.Time,
	ttl time.Duration,
) error {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if ttl <= 0 {
		ttl = AdmissionLeaseTTL
	}
	expires := now.Add(ttl)
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, sqlAdmissionPurgeExpired); err != nil {
			return err
		}
		if err := store.assertWriterAllowedTx(ctx, tx, writerMode); err != nil {
			return err
		}
		_, err := tx.NamedExecContext(ctx, sqlAdmissionInsert, map[string]interface{}{
			"operation_id": operationID,
			"writer_mode":  writerMode,
			"now":          now,
			"expires_at":   expires,
		})
		return err
	})
}

func (store *PostgresCutoverStore) ConfirmDeploymentStart(
	ctx context.Context,
	operationID, writerMode string,
	now time.Time,
	ttl time.Duration,
) (time.Time, error) {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return time.Time{}, errors.New(ReasonAdmissionExpired)
	}
	if ttl <= 0 {
		ttl = AdmissionLeaseTTL
	}
	expires := now.Add(ttl)
	var renewed time.Time
	err := store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, sqlAdmissionPurgeExpired); err != nil {
			return err
		}
		if err := store.assertWriterAllowedTx(ctx, tx, writerMode); err != nil {
			return err
		}
		compiled, args, err := sqlx.Named(sqlAdmissionConfirm, map[string]interface{}{
			"operation_id": operationID,
			"expires_at":   expires,
		})
		if err != nil {
			return err
		}
		compiled = store.DB.Rebind(compiled)
		if err := tx.QueryRowxContext(ctx, compiled, args...).Scan(&renewed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New(ReasonAdmissionExpired)
			}
			return err
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return renewed, nil
}

func (store *PostgresCutoverStore) YieldDeploymentStart(ctx context.Context, operationID string, _ time.Time) error {
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		_, err := tx.NamedExecContext(ctx, sqlAdmissionYield, map[string]interface{}{
			"operation_id": strings.TrimSpace(operationID),
		})
		return err
	})
}

func (store *PostgresCutoverStore) CompleteDeploymentStart(ctx context.Context, operationID string, _ time.Time) error {
	return store.completeAdmission(ctx, operationID, sqlAdmissionComplete)
}

func (store *PostgresCutoverStore) CompleteRecoveredDeploymentStart(ctx context.Context, operationID string, _ time.Time) error {
	return store.completeAdmission(ctx, operationID, sqlAdmissionCompleteRecovered)
}

func (store *PostgresCutoverStore) completeAdmission(ctx context.Context, operationID, statement string) error {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(ReasonAdmissionExpired)
	}
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, sqlAdmissionPurgeExpired); err != nil {
			return err
		}
		res, err := tx.NamedExecContext(ctx, statement, map[string]interface{}{
			"operation_id": operationID,
		})
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New(ReasonAdmissionExpired)
		}
		return nil
	})
}

func (store *PostgresCutoverStore) AbortDeploymentStart(ctx context.Context, operationID string, now time.Time) error {
	_ = now
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		// Only abandons outcome=admitted. Uncertain rows are intentionally left open.
		_, err := tx.NamedExecContext(ctx, sqlAdmissionAbort, map[string]interface{}{
			"operation_id": operationID,
		})
		return err
	})
}

func (store *PostgresCutoverStore) RejectDeploymentStart(ctx context.Context, operationID string, now time.Time) error {
	_ = now
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.NamedExecContext(ctx, sqlAdmissionReject, map[string]interface{}{
			"operation_id": operationID,
		})
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New(ReasonAdmissionExpired)
		}
		return nil
	})
}

func (store *PostgresCutoverStore) ResolveAdmission(ctx context.Context, operationID string, now time.Time) error {
	_ = now
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(ReasonAdmissionExpired)
	}
	return store.withSitesLock(ctx, func(tx *sqlx.Tx) error {
		res, err := tx.NamedExecContext(ctx, sqlAdmissionResolve, map[string]interface{}{
			"operation_id": operationID,
		})
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New(ReasonAdmissionExpired)
		}
		return nil
	})
}

func (store *PostgresCutoverStore) HasOpenAdmission(ctx context.Context, now time.Time) (bool, error) {
	_ = now
	var open bool
	if err := store.DB.QueryRowxContext(ctx, sqlAdmissionHasOpen).Scan(&open); err != nil {
		return false, err
	}
	return open, nil
}

func (store *PostgresCutoverStore) ListUncertainAdmissions(ctx context.Context, _ time.Time) ([]AdmissionRecord, error) {
	rows, err := store.DB.QueryxContext(ctx, sqlAdmissionListUncertain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdmissionRecord, 0)
	for rows.Next() {
		var row AdmissionRecord
		if err := rows.StructScan(&row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (store *PostgresCutoverStore) GetAdmission(ctx context.Context, operationID string) (AdmissionRecord, error) {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return AdmissionRecord{}, sql.ErrNoRows
	}
	compiled, args, err := sqlx.Named(sqlAdmissionGet, map[string]interface{}{
		"operation_id": operationID,
	})
	if err != nil {
		return AdmissionRecord{}, err
	}
	compiled = store.DB.Rebind(compiled)
	var row AdmissionRecord
	if err := store.DB.QueryRowxContext(ctx, compiled, args...).StructScan(&row); err != nil {
		return AdmissionRecord{}, err
	}
	return row, nil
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

type memoryAdmission struct {
	AdmissionID string
	OperationID string
	WriterMode  string
	Outcome     string
	AdmittedAt  time.Time
	ExpiresAt   time.Time
	CompletedAt *time.Time
}

// MemoryCutoverStore is an in-process gate for synthetic tests.
type MemoryCutoverStore struct {
	mu        sync.Mutex
	SchemaOK  bool
	SchemaErr error
	// CutoverPresent / AdmissionPresent override SchemaOK for partial-schema tests.
	// nil means derive from SchemaOK (both present when SchemaOK, both absent otherwise).
	CutoverPresent     *bool
	AdmissionPresent   *bool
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
	Admissions         map[string]memoryAdmission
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
		Admissions:         map[string]memoryAdmission{},
	}
}

func (m *MemoryCutoverStore) Healthy(context.Context) error {
	if m.HealthyErr != nil {
		return m.HealthyErr
	}
	return nil
}

func (m *MemoryCutoverStore) schemaInspectionLocked() CutoverSchemaInspection {
	cutover, admission := m.SchemaOK, m.SchemaOK
	if m.CutoverPresent != nil {
		cutover = *m.CutoverPresent
	}
	if m.AdmissionPresent != nil {
		admission = *m.AdmissionPresent
	}
	return CutoverSchemaInspection{CutoverPresent: cutover, AdmissionPresent: admission}
}

func (m *MemoryCutoverStore) InspectCutoverSchema(context.Context) (CutoverSchemaInspection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SchemaErr != nil {
		return CutoverSchemaInspection{}, m.SchemaErr
	}
	return m.schemaInspectionLocked(), nil
}

func (m *MemoryCutoverStore) SchemaReady(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SchemaErr != nil {
		return false, m.SchemaErr
	}
	insp := m.schemaInspectionLocked()
	if insp.Partial() {
		return false, errors.New(ReasonCutoverSchemaInconsistent)
	}
	return insp.Ready(), nil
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

func (m *MemoryCutoverStore) purgeExpiredAdmissionsLocked(now time.Time) {
	for id, adm := range m.Admissions {
		if adm.CompletedAt != nil {
			continue
		}
		if adm.Outcome == "" {
			adm.Outcome = AdmissionOutcomeAdmitted
		}
		// Uncertain outcomes never TTL-expire.
		if adm.Outcome == AdmissionOutcomeFirestoreUncertain {
			continue
		}
		if adm.Outcome == AdmissionOutcomeAdmitted && !adm.ExpiresAt.After(now) {
			done := now
			adm.CompletedAt = &done
			adm.Outcome = AdmissionOutcomeAbandoned
			m.Admissions[id] = adm
		}
	}
}

func (m *MemoryCutoverStore) hasOpenAdmissionLocked(now time.Time) bool {
	m.purgeExpiredAdmissionsLocked(now)
	for _, adm := range m.Admissions {
		if adm.CompletedAt != nil {
			continue
		}
		outcome := adm.Outcome
		if outcome == "" {
			outcome = AdmissionOutcomeAdmitted
		}
		if outcome == AdmissionOutcomeFirestoreUncertain {
			return true
		}
		if outcome == AdmissionOutcomeAdmitted && adm.ExpiresAt.After(now) {
			return true
		}
	}
	return false
}

func (m *MemoryCutoverStore) BeginQuiesce(_ context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	if m.hasOpenAdmissionLocked(now) {
		return CutoverGate{}, errors.New(ReasonAdmissionInFlight)
	}
	gate, ok := m.GateBySite[siteID]
	if !ok {
		gate = CutoverGate{SiteID: siteID, State: CutoverInactive}
	}
	if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now) {
		gate.State = CutoverInactive
		gate.QuiesceToken = ""
		gate.QuiesceExpiresAt = nil
		gate.LastReasonCode = ""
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
	if m.hasOpenAdmissionLocked(now) {
		return CutoverGate{}, errors.New(ReasonAdmissionInFlight)
	}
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
	now := time.Now().UTC()
	for _, gate := range m.GateBySite {
		switch gate.State {
		case CutoverActive, CutoverRollbackReview:
			return true, nil
		case CutoverQuiescing:
			if gate.QuiesceExpiresAt == nil || gate.QuiesceExpiresAt.After(now) {
				return true, nil
			}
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

func (m *MemoryCutoverStore) AdmitDeploymentStart(
	_ context.Context,
	operationID, writerMode string,
	now time.Time,
	ttl time.Duration,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	m.purgeExpiredAdmissionsLocked(now)
	for _, gate := range m.GateBySite {
		effective := gate.State
		if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now) {
			effective = CutoverInactive
		}
		switch writerMode {
		case WriterA5:
			if effective != CutoverInactive {
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		case WriterMedLog:
			if effective != CutoverActive {
				return errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		default:
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if writerMode == WriterMedLog {
		active := false
		for _, gate := range m.GateBySite {
			if gate.State == CutoverActive {
				active = true
				break
			}
		}
		if !active {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if existing, ok := m.Admissions[operationID]; ok && existing.CompletedAt == nil && existing.ExpiresAt.After(now) {
		return errors.New(ReasonAdmissionInFlight)
	}
	if ttl <= 0 {
		ttl = AdmissionLeaseTTL
	}
	m.Admissions[operationID] = memoryAdmission{
		AdmissionID: operationID,
		OperationID: operationID,
		WriterMode:  writerMode,
		Outcome:     AdmissionOutcomeAdmitted,
		AdmittedAt:  now,
		ExpiresAt:   now.Add(ttl),
	}
	return nil
}

func (m *MemoryCutoverStore) ConfirmDeploymentStart(
	_ context.Context,
	operationID, writerMode string,
	now time.Time,
	ttl time.Duration,
) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return time.Time{}, errors.New(ReasonAdmissionExpired)
	}
	m.purgeExpiredAdmissionsLocked(now)
	adm, ok := m.Admissions[operationID]
	if !ok || adm.CompletedAt != nil {
		return time.Time{}, errors.New(ReasonAdmissionExpired)
	}
	outcome := adm.Outcome
	if outcome == "" {
		outcome = AdmissionOutcomeAdmitted
	}
	if outcome != AdmissionOutcomeAdmitted || !adm.ExpiresAt.After(now) {
		return time.Time{}, errors.New(ReasonAdmissionExpired)
	}
	for _, gate := range m.GateBySite {
		effective := gate.State
		if gate.State == CutoverQuiescing && gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(now) {
			effective = CutoverInactive
		}
		switch writerMode {
		case WriterA5:
			if effective != CutoverInactive {
				return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		case WriterMedLog:
			if effective != CutoverActive {
				return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
			}
		default:
			return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if writerMode == WriterMedLog {
		active := false
		for _, gate := range m.GateBySite {
			if gate.State == CutoverActive {
				active = true
				break
			}
		}
		if !active {
			return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
	}
	if ttl <= 0 {
		ttl = AdmissionLeaseTTL
	}
	adm.ExpiresAt = now.Add(ttl)
	adm.Outcome = AdmissionOutcomeFirestoreUncertain
	m.Admissions[operationID] = adm
	return adm.ExpiresAt, nil
}

func (m *MemoryCutoverStore) YieldDeploymentStart(_ context.Context, operationID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	adm, ok := m.Admissions[operationID]
	if ok && adm.CompletedAt == nil && adm.Outcome == AdmissionOutcomeFirestoreUncertain && adm.ExpiresAt.After(now) {
		adm.ExpiresAt = now
		m.Admissions[operationID] = adm
	}
	return nil
}

func (m *MemoryCutoverStore) CompleteDeploymentStart(_ context.Context, operationID string, now time.Time) error {
	return m.completeAdmission(operationID, now, false)
}

func (m *MemoryCutoverStore) CompleteRecoveredDeploymentStart(_ context.Context, operationID string, now time.Time) error {
	return m.completeAdmission(operationID, now, true)
}

func (m *MemoryCutoverStore) completeAdmission(operationID string, now time.Time, recovery bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(ReasonAdmissionExpired)
	}
	m.purgeExpiredAdmissionsLocked(now)
	adm, ok := m.Admissions[operationID]
	if !ok || adm.CompletedAt != nil {
		return errors.New(ReasonAdmissionExpired)
	}
	outcome := adm.Outcome
	if outcome == "" {
		outcome = AdmissionOutcomeAdmitted
	}
	if outcome != AdmissionOutcomeAdmitted && outcome != AdmissionOutcomeFirestoreUncertain {
		return errors.New(ReasonAdmissionExpired)
	}
	if recovery == adm.ExpiresAt.After(now) || (recovery && outcome != AdmissionOutcomeFirestoreUncertain) {
		return errors.New(ReasonAdmissionExpired)
	}
	done := now
	adm.CompletedAt = &done
	adm.Outcome = AdmissionOutcomeCommittedAudited
	m.Admissions[operationID] = adm
	return nil
}

func (m *MemoryCutoverStore) AbortDeploymentStart(_ context.Context, operationID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	adm, ok := m.Admissions[operationID]
	if !ok || adm.CompletedAt != nil {
		return nil
	}
	outcome := adm.Outcome
	if outcome == "" {
		outcome = AdmissionOutcomeAdmitted
	}
	// Uncertain admissions must not be released by deferred abort.
	if outcome != AdmissionOutcomeAdmitted {
		return nil
	}
	done := now
	adm.CompletedAt = &done
	adm.Outcome = AdmissionOutcomeAbandoned
	m.Admissions[operationID] = adm
	return nil
}

func (m *MemoryCutoverStore) RejectDeploymentStart(_ context.Context, operationID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	adm, ok := m.Admissions[operationID]
	if !ok || adm.CompletedAt != nil {
		return errors.New(ReasonAdmissionExpired)
	}
	outcome := adm.Outcome
	if outcome == "" {
		outcome = AdmissionOutcomeAdmitted
	}
	if outcome != AdmissionOutcomeAdmitted && outcome != AdmissionOutcomeFirestoreUncertain {
		return errors.New(ReasonAdmissionExpired)
	}
	done := now
	adm.CompletedAt = &done
	adm.Outcome = AdmissionOutcomeDefinitivelyRejected
	m.Admissions[operationID] = adm
	return nil
}

func (m *MemoryCutoverStore) ResolveAdmission(_ context.Context, operationID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes++
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(ReasonAdmissionExpired)
	}
	adm, ok := m.Admissions[operationID]
	if !ok || adm.CompletedAt != nil || adm.Outcome != AdmissionOutcomeFirestoreUncertain {
		return errors.New(ReasonAdmissionExpired)
	}
	done := now
	adm.CompletedAt = &done
	adm.Outcome = AdmissionOutcomeOperatorResolved
	m.Admissions[operationID] = adm
	return nil
}

func (m *MemoryCutoverStore) HasOpenAdmission(_ context.Context, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasOpenAdmissionLocked(now), nil
}

func (m *MemoryCutoverStore) ListUncertainAdmissions(_ context.Context, now time.Time) ([]AdmissionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AdmissionRecord, 0)
	for _, adm := range m.Admissions {
		if adm.CompletedAt == nil && adm.Outcome == AdmissionOutcomeFirestoreUncertain {
			out = append(out, AdmissionRecord{
				AdmissionID:   adm.AdmissionID,
				OperationID:   adm.OperationID,
				WriterMode:    adm.WriterMode,
				Outcome:       adm.Outcome,
				AdmittedAt:    adm.AdmittedAt,
				ExpiresAt:     adm.ExpiresAt,
				CompletedAt:   adm.CompletedAt,
				RecoveryReady: !adm.ExpiresAt.After(now),
			})
		}
	}
	return out, nil
}

func (m *MemoryCutoverStore) GetAdmission(_ context.Context, operationID string) (AdmissionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	operationID = strings.TrimSpace(operationID)
	adm, ok := m.Admissions[operationID]
	if !ok {
		return AdmissionRecord{}, sql.ErrNoRows
	}
	return AdmissionRecord{
		AdmissionID: adm.AdmissionID,
		OperationID: adm.OperationID,
		WriterMode:  adm.WriterMode,
		Outcome:     adm.Outcome,
		AdmittedAt:  adm.AdmittedAt,
		ExpiresAt:   adm.ExpiresAt,
		CompletedAt: adm.CompletedAt,
	}, nil
}

var (
	_ CutoverStore = (*PostgresCutoverStore)(nil)
	_ CutoverStore = (*MemoryCutoverStore)(nil)
)
