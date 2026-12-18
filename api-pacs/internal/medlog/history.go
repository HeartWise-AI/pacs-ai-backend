package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
)

const (
	// Tenant scope matches the A5 HistoryLister contract (tenant-authorized API).
	// When SiteID is set (PACS_SITE_ID), also filter by normalized site.
	// Only sealed, non-rejected rows are history-visible. Visibility is capped
	// below the earliest pending (non-rejected, unsealed) seq so a cursor never
	// advances past a row that will later seal. Rejected rows are skipped and
	// never block the horizon. Ordered ascending by insertion seq.
	sqlDeploymentHistoryByTenant = `
		SELECT seq, document
		  FROM medlog_outbox
		 WHERE tenant_id = :tenant_id
		   AND event_type = 'deployment'
		   AND hash IS NOT NULL
		   AND document IS NOT NULL
		   AND rejected_at IS NULL
		   AND seq > :after_seq
		   AND seq < COALESCE((
		         SELECT MIN(pending.seq) FROM medlog_outbox pending
		          WHERE pending.tenant_id = :tenant_id
		            AND pending.event_type = 'deployment'
		            AND pending.rejected_at IS NULL
		            AND (pending.hash IS NULL OR pending.document IS NULL)
		            AND (CAST(:site_id AS text) IS NULL OR pending.site_id = :site_id)
		       ), 9223372036854775807)
		   AND (CAST(:site_id AS text) IS NULL OR site_id = :site_id)
		 ORDER BY seq
		 LIMIT :limit`
)

// DeploymentHistoryStore lists MedLog deployment facts as A5 history documents.
type DeploymentHistoryStore struct {
	DB     *sqlx.DB
	SiteID string // optional; when set, restricts to that site
}

// ListByTenant returns tenant-scoped deployment history using the A5 response
// contract (cursor + sealed document fields). Clinical rows are excluded.
// Site filtering is applied when SiteID is configured; otherwise tenant scope
// matches the A5 reader (A5 ListByTenant is also tenant-only).
func (store *DeploymentHistoryStore) ListByTenant(
	ctx context.Context,
	tenantID, cursor string,
	limit int,
) (deploymentaudit.HistoryPage, error) {
	if store == nil || store.DB == nil {
		return deploymentaudit.HistoryPage{}, errors.New(ReasonStoreInaccessible)
	}
	tenantID = strings.TrimSpace(tenantID)
	limit = deploymentaudit.BoundHistoryLimit(limit)
	var after int64
	if cursor != "" {
		if _, err := fmt.Sscan(cursor, &after); err != nil {
			return deploymentaudit.HistoryPage{}, deploymentaudit.ErrInvalidCursor
		}
	}
	var siteID interface{}
	if trimmed := strings.TrimSpace(store.SiteID); trimmed != "" {
		normalized, normErr := NormalizeCutoverSiteID(trimmed)
		if normErr != nil {
			return deploymentaudit.HistoryPage{}, normErr
		}
		siteID = normalized
	}
	compiled, args, err := sqlx.Named(sqlDeploymentHistoryByTenant, map[string]interface{}{
		"tenant_id": tenantID,
		"after_seq": after,
		"limit":     limit,
		"site_id":   siteID,
	})
	if err != nil {
		return deploymentaudit.HistoryPage{}, err
	}
	compiled = store.DB.Rebind(compiled)
	type row struct {
		Seq      int64  `db:"seq"`
		Document []byte `db:"document"`
	}
	var rows []row
	if err := store.DB.SelectContext(ctx, &rows, compiled, args...); err != nil {
		return deploymentaudit.HistoryPage{}, err
	}
	page := deploymentaudit.HistoryPage{Events: make([]deploymentaudit.Document, 0, len(rows))}
	for _, item := range rows {
		if len(item.Document) == 0 {
			continue
		}
		doc, err := DocumentToAuditHistory(item.Document)
		if err != nil {
			return deploymentaudit.HistoryPage{}, err
		}
		page.Events = append(page.Events, doc)
		page.NextCursor = fmt.Sprintf("%d", item.Seq)
	}
	if len(rows) < limit {
		page.NextCursor = ""
	}
	return page, nil
}

// DocumentToAuditHistory projects a sealed MedLog deployment document onto the
// A5 history API contract without exposing clinical fields.
func DocumentToAuditHistory(raw []byte) (deploymentaudit.Document, error) {
	var med Document
	if err := json.Unmarshal(raw, &med); err != nil {
		return deploymentaudit.Document{}, err
	}
	if med.EventType != Deployment || med.Deployment == nil {
		return deploymentaudit.Document{}, errors.New(ReasonCheckFailed)
	}
	kind, ok := MapActionToA5Kind(med.Deployment.Action)
	if !ok {
		return deploymentaudit.Document{}, errors.New(ReasonCheckFailed)
	}
	occurredAt, err := time.Parse(time.RFC3339Nano, med.EventTime)
	if err != nil {
		occurredAt, err = time.Parse(time.RFC3339, med.EventTime)
		if err != nil {
			return deploymentaudit.Document{}, errors.New(ReasonCheckFailed)
		}
	}
	out := deploymentaudit.Document{
		SchemaVersion:  deploymentaudit.SchemaVersion,
		EventID:        med.EventID,
		SiteID:         med.Deployment.SiteID,
		TenantID:       med.TenantID,
		OperationID:    med.Deployment.OperationID,
		RegistrationID: med.Deployment.RegistrationID,
		OperationSeq:   med.Deployment.OperationSeq,
		Kind:           kind,
		ReasonCode:     med.Deployment.ReasonCode,
		Stage:          med.Deployment.Stage,
		Outcome:        med.Deployment.Outcome,
		OccurredAt:     occurredAt.UTC(),
		Attribution: deploymentaudit.Attribution{
			RequestingHuman:    med.Deployment.Attribution.RequestingHuman,
			AgentID:            med.Deployment.Attribution.AgentID,
			EffectivePrincipal: med.Deployment.Attribution.EffectiveActor,
			ApproverID:         med.Deployment.Attribution.ApproverID,
			DelegatedHuman:     med.Deployment.Attribution.DelegatedHuman,
			Origin:             med.Deployment.Attribution.Origin,
		},
		CleanupWarning: med.Deployment.CleanupWarning,
		Chain: deploymentaudit.Chain{
			Seq:      med.Chain.Seq,
			PrevHash: med.Chain.PrevHash,
			Hash:     med.Chain.Hash,
		},
	}
	if med.Deployment.Source != nil {
		out.Source = artifactToA5(*med.Deployment.Source)
	}
	if med.Deployment.Target != nil {
		out.Target = artifactToA5(*med.Deployment.Target)
	}
	return out, nil
}

func artifactToA5(in DeploymentArtifact) deploymentaudit.ArtifactIdentity {
	return deploymentaudit.ArtifactIdentity{
		CatalogVersionID: in.CatalogVersionID,
		ImageReference:   in.ImageReference,
		ImageDigest:      in.ImageDigest,
		LocalImageID:     in.LocalImageID,
		ContainerID:      in.ContainerID,
		ModelVersion:     in.ModelVersion,
		Generation:       in.Generation,
	}
}

// MapActionToA5Kind is the inverse of MapA5Kind for history projection.
func MapActionToA5Kind(action string) (string, bool) {
	switch strings.TrimSpace(action) {
	case ActionTransition:
		return A5KindTransition, true
	case ActionDenied:
		return A5KindDenied, true
	case ActionCancelled:
		return A5KindCancelled, true
	case ActionCleanupWarning:
		return A5KindCleanupWarning, true
	case ActionHostObserve:
		return A5KindUnknownHostChange, true
	default:
		return "", false
	}
}

// MemoryDeploymentHistory is an in-process MedLog deployment history for tests.
type MemoryDeploymentHistory struct {
	Rows []struct {
		Seq      int64
		TenantID string
		Raw      []byte
	}
}

func (m *MemoryDeploymentHistory) ListByTenant(
	_ context.Context,
	tenantID, cursor string,
	limit int,
) (deploymentaudit.HistoryPage, error) {
	tenantID = strings.TrimSpace(tenantID)
	limit = deploymentaudit.BoundHistoryLimit(limit)
	var after int64
	if cursor != "" {
		if _, err := fmt.Sscan(cursor, &after); err != nil {
			return deploymentaudit.HistoryPage{}, deploymentaudit.ErrInvalidCursor
		}
	}
	page := deploymentaudit.HistoryPage{Events: make([]deploymentaudit.Document, 0, limit)}
	for _, row := range m.Rows {
		if row.TenantID != tenantID || row.Seq <= after {
			continue
		}
		if len(row.Raw) == 0 {
			continue
		}
		doc, err := DocumentToAuditHistory(row.Raw)
		if err != nil {
			continue
		}
		page.Events = append(page.Events, doc)
		page.NextCursor = fmt.Sprintf("%d", row.Seq)
		if len(page.Events) >= limit {
			break
		}
	}
	if len(page.Events) < limit {
		page.NextCursor = ""
	}
	return page, nil
}
