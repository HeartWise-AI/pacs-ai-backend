package medlog

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jmoiron/sqlx"
)

// AnnotateReport counts what AnnotateTriggers did.
type AnnotateReport struct {
	Missing   int            `json:"events_without_trigger"`
	Annotated int            `json:"annotated"`
	ByCode    map[string]int `json:"by_code"`
	Unknown   int            `json:"unknown"`
}

// annotationTrigger is the trigger code of a stored event that has no
// trigger field: version 1 events keep it in x-run_trigger; chat events
// without one belong to a chat turn; study-service runs recorded before
// origins existed came through the by-study route (chat or remote token).
func annotationTrigger(producer string, document []byte) string {
	var d struct {
		X map[string]any `json:"x"`
	}
	_ = json.Unmarshal(document, &d)
	runTrigger, _ := d.X["x-run_trigger"].(string)
	source, _ := d.X["x-source"].(string)
	if code := TriggerCode(runTrigger, "", source); code != "" {
		return code
	}
	switch producer {
	case "study-service":
		return "by-study"
	case "cardio-agent":
		return "chat-turn"
	}
	return ""
}

// AnnotateTriggers appends, for each chained model-run event of a tenant
// that has no trigger field, an annotation event whose parent is that event
// and whose trigger states its code. Stored events are not changed; running
// it again adds nothing (dedupe key annotate-trigger:<event_id>).
func AnnotateTriggers(ctx context.Context, db *sqlx.DB, tenantID string) (AnnotateReport, error) {
	report := AnnotateReport{ByCode: map[string]int{}}
	var rows []struct {
		EventID  string `db:"event_id"`
		RunID    string `db:"run_id"`
		Producer string `db:"producer"`
		Document []byte `db:"document"`
	}
	if err := db.SelectContext(ctx, &rows, `
		SELECT o.event_id::text AS event_id, o.run_id, o.producer, o.document::text AS document
		  FROM medlog_outbox o
		 WHERE o.tenant_id = $1 AND o.hash IS NOT NULL
		   AND o.event_type IN ('inference-start', 'internal-artifact', 'human-output')
		   AND o.document->'trigger' IS NULL
		   AND NOT EXISTS (SELECT 1 FROM medlog_outbox a
		                    WHERE a.tenant_id = o.tenant_id AND a.dedupe_key = 'annotate-trigger:' || o.event_id::text)
		 ORDER BY o.seq`, tenantID); err != nil {
		return report, err
	}
	report.Missing = len(rows)
	now := time.Now()
	for start := 0; start < len(rows); start += 1000 {
		end := min(start+1000, len(rows))
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			return report, err
		}
		for _, row := range rows[start:end] {
			code := annotationTrigger(row.Producer, row.Document)
			if code == "" {
				report.Unknown++
				continue
			}
			source := Source{Source: SourceAnnotation, RunOrigin: code, Local: map[string]any{"x-annotates": "trigger"}}
			if _, err := Build(OutboxRow{
				EventID: "00000000-0000-4000-8000-000000000000", TenantID: tenantID, EventType: Annotation,
				RunID: row.RunID, ParentEventID: &row.EventID, EventTime: now, Source: encodeJSON(source),
			}, now); err != nil {
				_ = tx.Rollback()
				return report, err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, event_time, source, dedupe_key)
				VALUES ($1, 'annotation', $2, $3::uuid, $4, $5::jsonb, 'annotate-trigger:' || $3)
				ON CONFLICT (tenant_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
				tenantID, row.RunID, row.EventID, now, string(encodeJSON(source))); err != nil {
				_ = tx.Rollback()
				return report, err
			}
			report.Annotated++
			report.ByCode[code]++
		}
		if err := tx.Commit(); err != nil {
			return report, err
		}
	}
	return report, nil
}
