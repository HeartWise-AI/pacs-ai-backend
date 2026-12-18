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

	sqlCutoverCountDeploymentOutbox = `
		SELECT COUNT(*) FROM medlog_outbox
		 WHERE event_type = 'deployment'
		   AND site_id = :site_id`

	sqlCutoverCountActionableIntents = `
		SELECT COUNT(*) FROM medlog_deployment_intents
		 WHERE site_id = :site_id
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(last_error_code, '') <> 'RETRIES_EXHAUSTED'`

	sqlCutoverListTenants = `
		SELECT DISTINCT tenant_id FROM medlog_outbox
		 WHERE hash IS NOT NULL
		 ORDER BY tenant_id
		 LIMIT :limit`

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

func (store *PostgresCutoverStore) GetGate(ctx context.Context, siteID string) (CutoverGate, error) {
	siteID = strings.TrimSpace(siteID)
	gate, err := store.scanGate(ctx, sqlCutoverGetGate, map[string]interface{}{"site_id": siteID})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{SiteID: siteID, State: CutoverInactive}, nil
	}
	return gate, err
}

func (store *PostgresCutoverStore) ensureGateRow(ctx context.Context, siteID string, now time.Time) error {
	_, err := store.DB.NamedExecContext(ctx, sqlCutoverEnsureInactive, map[string]interface{}{
		"site_id": siteID,
		"now":     now,
	})
	return err
}

func (store *PostgresCutoverStore) BeginQuiesce(ctx context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error) {
	if err := store.ensureGateRow(ctx, siteID, now); err != nil {
		return CutoverGate{}, err
	}
	expires := now.Add(ttl)
	gate, err := store.scanGate(ctx, sqlCutoverBeginQuiesce, map[string]interface{}{
		"site_id": siteID, "token": token, "expires_at": expires, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	return gate, err
}

func (store *PostgresCutoverStore) Activate(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	gate, err := store.scanGate(ctx, sqlCutoverActivate, map[string]interface{}{
		"site_id": siteID, "token": token, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	return gate, err
}

func (store *PostgresCutoverStore) AbortQuiesce(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error) {
	gate, err := store.scanGate(ctx, sqlCutoverAbortQuiesce, map[string]interface{}{
		"site_id": siteID, "token": token, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, errors.New(ReasonQuiesceConflict)
	}
	return gate, err
}

func (store *PostgresCutoverStore) ClearActiveWhenEmpty(ctx context.Context, siteID string, now time.Time) (CutoverGate, error) {
	count, err := store.CountDeploymentOutbox(ctx, siteID)
	if err != nil {
		return CutoverGate{}, err
	}
	if count > 0 {
		return CutoverGate{}, errors.New(ReasonHistorySplit)
	}
	gate, err := store.scanGate(ctx, sqlCutoverClearActiveEmpty, map[string]interface{}{
		"site_id": siteID, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, errors.New(ReasonNotActive)
	}
	return gate, err
}

func (store *PostgresCutoverStore) EnterRollbackReview(ctx context.Context, siteID, reasonCode string, now time.Time) (CutoverGate, error) {
	gate, err := store.scanGate(ctx, sqlCutoverEnterRollbackReview, map[string]interface{}{
		"site_id": siteID, "reason_code": reasonCode, "now": now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return CutoverGate{}, errors.New(ReasonNotActive)
	}
	return gate, err
}

func (store *PostgresCutoverStore) CountDeploymentOutbox(ctx context.Context, siteID string) (int64, error) {
	compiled, args, err := sqlx.Named(sqlCutoverCountDeploymentOutbox, map[string]interface{}{"site_id": siteID})
	if err != nil {
		return 0, err
	}
	compiled = store.DB.Rebind(compiled)
	var count int64
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&count)
	return count, err
}

func (store *PostgresCutoverStore) CountActionableIntents(ctx context.Context, siteID string, now time.Time) (int64, error) {
	_ = now
	compiled, args, err := sqlx.Named(sqlCutoverCountActionableIntents, map[string]interface{}{"site_id": siteID})
	if err != nil {
		return 0, err
	}
	compiled = store.DB.Rebind(compiled)
	var count int64
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&count)
	return count, err
}

func (store *PostgresCutoverStore) ListTenantIDsForLocalVerify(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 32
	}
	compiled, args, err := sqlx.Named(sqlCutoverListTenants, map[string]interface{}{"limit": limit})
	if err != nil {
		return nil, err
	}
	compiled = store.DB.Rebind(compiled)
	var tenants []string
	err = store.DB.SelectContext(ctx, &tenants, compiled, args...)
	return tenants, err
}

func (store *PostgresCutoverStore) VerifyLocalTenantChain(ctx context.Context, tenantID string) error {
	compiled, args, err := sqlx.Named(sqlCutoverLocalChainDocs, map[string]interface{}{"tenant_id": tenantID})
	if err != nil {
		return err
	}
	compiled = store.DB.Rebind(compiled)
	var docs [][]byte
	if err := store.DB.SelectContext(ctx, &docs, compiled, args...); err != nil {
		return err
	}
	if len(docs) == 0 {
		return nil
	}
	verifier := NewVerifier(0, GenesisHash)
	for _, raw := range docs {
		if err := verifier.Add(raw); err != nil {
			return errors.New(ReasonMedLogChainInvalid)
		}
	}
	headCompiled, headArgs, err := sqlx.Named(sqlCutoverLocalChainHead, map[string]interface{}{"tenant_id": tenantID})
	if err != nil {
		return err
	}
	headCompiled = store.DB.Rebind(headCompiled)
	var lastSeq int64
	var lastHash string
	if err := store.DB.QueryRowxContext(ctx, headCompiled, headArgs...).Scan(&lastSeq, &lastHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New(ReasonMedLogChainInvalid)
		}
		return err
	}
	report := verifier.Report()
	if report.LastSeq != lastSeq || report.LastHash != lastHash {
		return errors.New(ReasonMedLogChainInvalid)
	}
	return nil
}

func (store *PostgresCutoverStore) scanGate(ctx context.Context, statement string, args map[string]interface{}) (CutoverGate, error) {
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
	if err := store.DB.QueryRowxContext(ctx, compiled, namedArgs...).StructScan(&row); err != nil {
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
	mu                sync.Mutex
	SchemaOK          bool
	MedLogSchemaOK    bool
	HealthyErr        error
	GateBySite        map[string]CutoverGate
	DeploymentCount   map[string]int64
	ActionableIntents map[string]int64
	Tenants           []string
	ChainErrByTenant  map[string]error
	Writes            int
}

func NewMemoryCutoverStore() *MemoryCutoverStore {
	return &MemoryCutoverStore{
		SchemaOK:          true,
		MedLogSchemaOK:    true,
		GateBySite:        map[string]CutoverGate{},
		DeploymentCount:   map[string]int64{},
		ActionableIntents: map[string]int64{},
		ChainErrByTenant:  map[string]error{},
	}
}

func (m *MemoryCutoverStore) Healthy(context.Context) error {
	if m.HealthyErr != nil {
		return m.HealthyErr
	}
	return nil
}

func (m *MemoryCutoverStore) SchemaReady(context.Context) (bool, error) {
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
	if !ok || gate.State != CutoverQuiescing || gate.QuiesceToken != token {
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
	if m.DeploymentCount[siteID] > 0 {
		return CutoverGate{}, errors.New(ReasonHistorySplit)
	}
	gate, ok := m.GateBySite[siteID]
	if !ok || (gate.State != CutoverActive && gate.State != CutoverRollbackReview) {
		return CutoverGate{}, errors.New(ReasonNotActive)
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
	return m.DeploymentCount[siteID], nil
}

func (m *MemoryCutoverStore) CountActionableIntents(_ context.Context, siteID string, _ time.Time) (int64, error) {
	return m.ActionableIntents[siteID], nil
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

var (
	_ CutoverStore = (*PostgresCutoverStore)(nil)
	_ CutoverStore = (*MemoryCutoverStore)(nil)
)
