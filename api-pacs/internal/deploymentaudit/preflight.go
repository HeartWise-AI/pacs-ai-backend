package deploymentaudit

import (
	"context"
	"database/sql"
	"strings"

	"github.com/jmoiron/sqlx"
)

// Preflight reason codes are allowlisted operator messages. Never embed raw
// site/tenant identifiers, payloads, PHI, or secrets.
const (
	ReasonReady                = "READY"
	ReasonSchemaMissing        = "A5_SCHEMA_MISSING"
	ReasonSiteRequired         = "SITE_REQUIRED"
	ReasonSiteAmbiguous        = "SITE_AMBIGUOUS"
	ReasonOtherSiteEvidence    = "A5_OTHER_SITE_EVIDENCE"
	ReasonStoreInaccessible    = "STORE_INACCESSIBLE"
	ReasonOutboxNonempty       = "A5_OUTBOX_NONEMPTY"
	ReasonChainEvidence        = "A5_CHAIN_EVIDENCE"
	ReasonChainInconsistent    = "A5_CHAIN_INCONSISTENT"
	ReasonCheckFailed          = "A5_CHECK_FAILED"
	ReasonCutoverSchemaMissing = "CUTOVER_SCHEMA_MISSING"
)

// PreflightReport is a sanitized readiness view of A5 deployment audit state.
type PreflightReport struct {
	Ready              bool     `json:"ready"`
	ReasonCodes        []string `json:"reasonCodes"`
	OutboxRows         int64    `json:"outboxRows"`
	PendingShipRows    int64    `json:"pendingShipRows"`
	UnsealedRows       int64    `json:"unsealedRows"`
	ChainRows          int64    `json:"chainRows"`
	AdvancedChainRows  int64    `json:"advancedChainRows"`
	InconsistentChains int64    `json:"inconsistentChains"`
	OtherSiteEvidence  int64    `json:"otherSiteEvidence"`
	SchemaPresent      bool     `json:"schemaPresent"`
	SiteScoped         bool     `json:"siteScoped"`
}

// PreflightInspector is a read-only A5 emptiness / consistency check.
type PreflightInspector struct {
	DB *sqlx.DB
}

const (
	sqlPreflightSchemaPresent = `
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name IN ('deployment_audit_outbox', 'deployment_audit_chain')`

	sqlPreflightOutboxCounts = `
		SELECT COUNT(*) AS outbox_rows,
		       COUNT(*) FILTER (WHERE hash IS NOT NULL AND shipped_at IS NULL) AS pending_ship_rows,
		       COUNT(*) FILTER (WHERE hash IS NULL) AS unsealed_rows
		  FROM deployment_audit_outbox
		 WHERE CAST(:site_id AS text) IS NULL OR site_id = :site_id`

	sqlPreflightChainCounts = `
		SELECT COUNT(*) AS chain_rows,
		       COUNT(*) FILTER (
		           WHERE last_seq > 0
		              OR (last_hash IS DISTINCT FROM :genesis_hash AND last_hash <> '')
		       ) AS advanced_chain_rows
		  FROM deployment_audit_chain
		 WHERE CAST(:site_id AS text) IS NULL OR site_id = :site_id`

	sqlPreflightChainConsistency = `
		SELECT COUNT(*) FROM deployment_audit_chain c
		 WHERE (CAST(:site_id AS text) IS NULL OR c.site_id = :site_id)
		   AND (
		         (c.last_seq = 0 AND EXISTS (
		             SELECT 1 FROM deployment_audit_outbox o WHERE o.site_id = c.site_id
		         ))
		      OR (c.last_seq > 0 AND NOT EXISTS (
		             SELECT 1 FROM deployment_audit_outbox o
		              WHERE o.site_id = c.site_id AND o.chain_seq = c.last_seq AND o.hash = c.last_hash
		         ))
		      OR (c.last_seq > 0 AND (
		             SELECT COUNT(*) FROM deployment_audit_outbox o WHERE o.site_id = c.site_id
		         ) <> c.last_seq)
		       )`

	sqlPreflightOtherSiteEvidence = `
		SELECT COUNT(*) FROM (
		    SELECT site_id FROM deployment_audit_outbox WHERE site_id <> :site_id
		    UNION ALL
		    SELECT site_id FROM deployment_audit_chain WHERE site_id <> :site_id
		) other_sites`

	sqlPreflightDistinctSites = `
		SELECT COUNT(DISTINCT site_id) FROM (
		    SELECT site_id FROM deployment_audit_outbox
		    UNION
		    SELECT site_id FROM deployment_audit_chain
		) sites`
)

// InspectSite returns a read-only readiness report for one configured site.
// It opens a REPEATABLE READ, READ ONLY transaction so all counts share one
// snapshot, and never writes. A missing schema, empty site id, inaccessible
// store, any outbox row, advanced/inconsistent chain heads, or any A5 evidence
// for a different site is a blocker (A5 history cannot be ruled out).
func (inspector *PreflightInspector) InspectSite(ctx context.Context, siteID string) (PreflightReport, error) {
	report := PreflightReport{ReasonCodes: nil}
	siteID = strings.TrimSpace(siteID)
	if siteID == "" {
		report.ReasonCodes = []string{ReasonSiteRequired}
		return report, nil
	}
	report.SiteScoped = true

	if inspector == nil || inspector.DB == nil {
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}

	tx, err := inspector.DB.BeginTxx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}
	defer func() { _ = tx.Rollback() }()

	var tableCount int
	if err := tx.QueryRowxContext(ctx, sqlPreflightSchemaPresent).Scan(&tableCount); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	if tableCount < 2 {
		report.SchemaPresent = false
		report.ReasonCodes = []string{ReasonSchemaMissing}
		return report, nil
	}
	report.SchemaPresent = true

	compiledOther, otherArgs, err := sqlx.Named(sqlPreflightOtherSiteEvidence, map[string]interface{}{
		"site_id": siteID,
	})
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	compiledOther = inspector.DB.Rebind(compiledOther)
	if err := tx.QueryRowxContext(ctx, compiledOther, otherArgs...).Scan(&report.OtherSiteEvidence); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	if report.OtherSiteEvidence > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonOtherSiteEvidence)
	}

	var distinctSites int64
	if err := tx.QueryRowxContext(ctx, sqlPreflightDistinctSites).Scan(&distinctSites); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	if distinctSites > 1 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonSiteAmbiguous)
	}

	outboxArgs := map[string]interface{}{"site_id": siteID}
	compiledOutbox, args, err := sqlx.Named(sqlPreflightOutboxCounts, outboxArgs)
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	compiledOutbox = inspector.DB.Rebind(compiledOutbox)
	if err := tx.QueryRowxContext(ctx, compiledOutbox, args...).Scan(
		&report.OutboxRows, &report.PendingShipRows, &report.UnsealedRows,
	); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}

	chainArgs := map[string]interface{}{
		"site_id":      siteID,
		"genesis_hash": genesisHash,
	}
	compiledChain, args, err := sqlx.Named(sqlPreflightChainCounts, chainArgs)
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	compiledChain = inspector.DB.Rebind(compiledChain)
	if err := tx.QueryRowxContext(ctx, compiledChain, args...).Scan(
		&report.ChainRows, &report.AdvancedChainRows,
	); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}

	compiledInconsistent, args, err := sqlx.Named(sqlPreflightChainConsistency, map[string]interface{}{
		"site_id": siteID,
	})
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	compiledInconsistent = inspector.DB.Rebind(compiledInconsistent)
	if err := tx.QueryRowxContext(ctx, compiledInconsistent, args...).Scan(&report.InconsistentChains); err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}

	if report.OutboxRows > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonOutboxNonempty)
	}
	if report.AdvancedChainRows > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonChainEvidence)
	}
	if report.InconsistentChains > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonChainInconsistent)
	}

	if len(report.ReasonCodes) == 0 {
		report.Ready = true
		report.ReasonCodes = []string{ReasonReady}
	}
	return report, nil
}

// MemoryPreflight is an in-process inspector for synthetic tests.
type MemoryPreflight struct {
	SchemaPresent  bool
	SiteID         string
	OutboxBySite   map[string]int64
	PendingBySite  map[string]int64
	UnsealedBySite map[string]int64
	ChainBySite    map[string]struct {
		LastSeq  int64
		LastHash string
	}
	FailStore bool
	Writes    int // must stay 0
}

// InspectSite implements the same readiness rules without a database.
func (m *MemoryPreflight) InspectSite(_ context.Context, siteID string) (PreflightReport, error) {
	report := PreflightReport{SiteScoped: true}
	siteID = strings.TrimSpace(siteID)
	if siteID == "" {
		report.ReasonCodes = []string{ReasonSiteRequired}
		return report, nil
	}
	if m == nil || m.FailStore {
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}
	if !m.SchemaPresent {
		report.ReasonCodes = []string{ReasonSchemaMissing}
		return report, nil
	}
	report.SchemaPresent = true
	report.OutboxRows = m.OutboxBySite[siteID]
	report.PendingShipRows = m.PendingBySite[siteID]
	report.UnsealedRows = m.UnsealedBySite[siteID]
	if chain, ok := m.ChainBySite[siteID]; ok {
		report.ChainRows = 1
		if chain.LastSeq > 0 || (chain.LastHash != "" && chain.LastHash != genesisHash) {
			report.AdvancedChainRows = 1
		}
		if chain.LastSeq > 0 && report.OutboxRows != chain.LastSeq {
			report.InconsistentChains = 1
		}
		if chain.LastSeq == 0 && report.OutboxRows > 0 {
			report.InconsistentChains = 1
		}
	}
	for other, n := range m.OutboxBySite {
		if other != siteID && n > 0 {
			report.OtherSiteEvidence++
		}
	}
	for other := range m.ChainBySite {
		if other != siteID {
			report.OtherSiteEvidence++
		}
	}
	if report.OtherSiteEvidence > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonOtherSiteEvidence)
	}
	distinct := map[string]struct{}{}
	for site := range m.OutboxBySite {
		distinct[site] = struct{}{}
	}
	for site := range m.ChainBySite {
		distinct[site] = struct{}{}
	}
	if len(distinct) > 1 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonSiteAmbiguous)
	}
	if report.OutboxRows > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonOutboxNonempty)
	}
	if report.AdvancedChainRows > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonChainEvidence)
	}
	if report.InconsistentChains > 0 {
		report.ReasonCodes = append(report.ReasonCodes, ReasonChainInconsistent)
	}
	if m.SiteID != "" && m.SiteID != siteID {
		report.ReasonCodes = append(report.ReasonCodes, ReasonSiteAmbiguous)
	}
	if len(report.ReasonCodes) == 0 {
		report.Ready = true
		report.ReasonCodes = []string{ReasonReady}
	}
	return report, nil
}
