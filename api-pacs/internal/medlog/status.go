package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"api-pacs/internal/logredact"
)

// OutboxStatus is the state of an outbox event (medlog_outbox.status).
type OutboxStatus string

const (
	// StatusPending: written, holds its raw source, not in the chain yet.
	StatusPending OutboxStatus = "pending"
	// StatusChained: pseudonymised and linked into the chain, not in
	// Elasticsearch yet.
	StatusChained OutboxStatus = "chained"
	// StatusShipped: in Elasticsearch.
	StatusShipped OutboxStatus = "shipped"
	// StatusSetAside: did not validate and never took a place in the chain.
	// It waits for a person: requeue it or acknowledge it.
	StatusSetAside OutboxStatus = "set_aside"
	// StatusAcknowledged: set aside for good; a person gave the reason.
	StatusAcknowledged OutboxStatus = "acknowledged"
)

// outboxMoves lists every allowed move. The database refuses any other one
// (trigger medlog_outbox_guard_status, migration 000029).
var outboxMoves = map[OutboxStatus][]OutboxStatus{
	StatusPending: {StatusChained, StatusSetAside},
	StatusChained: {StatusShipped},
	// An operator sends events again after Elasticsearch lost them.
	StatusShipped:      {StatusChained},
	StatusSetAside:     {StatusPending, StatusAcknowledged},
	StatusAcknowledged: {},
}

// CanMoveTo reports whether an event may go from status to next.
func (status OutboxStatus) CanMoveTo(next OutboxStatus) bool {
	for _, allowed := range outboxMoves[status] {
		if allowed == next {
			return true
		}
	}
	return false
}

var (
	// ErrIllegalMove: the move is not in the table.
	ErrIllegalMove = errors.New("medlog: illegal status move")
	// ErrMoved: the event was no longer in the expected status.
	ErrMoved = errors.New("medlog: event is no longer in that status")
	// ErrNoEvent: the tenant has no such event.
	ErrNoEvent = errors.New("medlog: no such event")
	// ErrNoFacts: nothing is left to log the event from.
	ErrNoFacts = errors.New("medlog: the event kept no facts to log; acknowledge it instead")
	// ErrParentSetAside: the event would be set aside again.
	ErrParentSetAside = errors.New("medlog: its parent is set aside; requeue the parent first")
)

// moveEvent is the only writer of medlog_outbox.status. set holds the other
// columns that change with it; its arguments start at $4.
func moveEvent(ctx context.Context, db sqlx.ExecerContext, seq int64, from, to OutboxStatus, set string, args ...any) error {
	if !from.CanMoveTo(to) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegalMove, from, to)
	}
	result, err := db.ExecContext(ctx, `UPDATE medlog_outbox SET status = $2, `+set+` WHERE seq = $1 AND status = $3`,
		append([]any{seq, string(to), string(from)}, args...)...)
	if err != nil {
		return err
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if moved != 1 {
		return fmt.Errorf("%w: seq %d was not %s", ErrMoved, seq, from)
	}
	return nil
}

// setAsideFacts returns the source of an event with every identifier replaced
// by the pseudonym the log would hold, so the event can still be logged later
// without keeping who or which study it was about. It is nil when the source
// cannot be read.
func setAsideFacts(tenantID string, raw []byte) any {
	var source Source
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil
	}
	if !source.Pseudonymised {
		source.UserID = pseudonymOf(tenantID, logredact.KindUser, source.UserID)
		source.RequestedByUserID = pseudonymOf(tenantID, logredact.KindUser, source.RequestedByUserID)
		source.StudyInstanceUID = pseudonymOf(tenantID, logredact.KindStudy, source.StudyInstanceUID)
		for i, uid := range source.SeriesInstanceUIDs {
			source.SeriesInstanceUIDs[i] = pseudonymOf(tenantID, logredact.KindSeries, uid)
		}
		for i, reason := range source.ReasonCodes {
			if strings.TrimSpace(reason) != "" {
				source.ReasonCodes[i] = reasonCode(reason)
			}
		}
		if strings.TrimSpace(source.SkipReasonCode) != "" {
			source.SkipReasonCode = reasonCode(source.SkipReasonCode)
		}
		for key, value := range source.Local {
			if !localPattern.MatchString(key) {
				// Neither the name nor the value was checked: keep that there
				// was a field, as hashes.
				delete(source.Local, key)
				source.Local["x-h_"+shortHash(key)] = "h-" + shortHash(fmt.Sprint(value))
			}
		}
		source.Pseudonymised = true
	}
	return string(encodeJSON(source))
}

func pseudonymOf(tenantID, kind, value string) string {
	if value == "" {
		return ""
	}
	return logredact.Pseudonym(tenantID, kind, value)
}

// SetAsideEvent is one event waiting for a person. It holds no identifier.
type SetAsideEvent struct {
	EventID    string    `db:"event_id" json:"event_id"`
	EventType  string    `db:"event_type" json:"event_type"`
	RunID      string    `db:"run_id" json:"run_id"`
	SetAsideAt time.Time `db:"rejected_at" json:"set_aside_at"`
	Reason     string    `db:"reason" json:"reason"`
	// CanRequeue is false when the event kept no facts to log.
	CanRequeue bool `db:"can_requeue" json:"can_requeue"`
}

// ListSetAside returns a tenant's set-aside events, parents before children.
func ListSetAside(ctx context.Context, db *sqlx.DB, tenantID string) ([]SetAsideEvent, error) {
	events := []SetAsideEvent{}
	err := db.SelectContext(ctx, &events, `
		SELECT event_id::text AS event_id, event_type, run_id, rejected_at,
		       COALESCE(last_error, '') AS reason, facts IS NOT NULL AS can_requeue
		  FROM medlog_outbox
		 WHERE tenant_id = $1 AND status = 'set_aside'
		 ORDER BY seq`, tenantID)
	return events, err
}

type setAsideRow struct {
	Seq            int64        `db:"seq"`
	Status         OutboxStatus `db:"status"`
	HasFacts       bool         `db:"has_facts"`
	ParentRejected bool         `db:"parent_rejected"`
}

func findSetAside(ctx context.Context, db *sqlx.DB, tenantID, eventID string) (setAsideRow, error) {
	var row setAsideRow
	eventID = strings.ToLower(strings.TrimSpace(eventID))
	if !uuidPattern.MatchString(eventID) {
		return row, ErrNoEvent
	}
	err := db.GetContext(ctx, &row, `
		SELECT e.seq, e.status, e.facts IS NOT NULL AS has_facts, COALESCE(p.rejected_at IS NOT NULL, false) AS parent_rejected
		  FROM medlog_outbox e
		  LEFT JOIN medlog_outbox p ON p.event_id = e.parent_event_id
		 WHERE e.tenant_id = $1 AND e.event_id = $2::uuid`, tenantID, eventID)
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrNoEvent
	}
	if err == nil && row.Status != StatusSetAside {
		return row, fmt.Errorf("%w: it is %s", ErrMoved, row.Status)
	}
	return row, err
}

// Requeue sends a set-aside event back to the chain, once what made it invalid
// is fixed. The event takes the next free place in the chain when the worker
// builds it; no chained event changes. It is set aside again if it still does
// not validate.
func Requeue(ctx context.Context, db *sqlx.DB, tenantID, eventID string) error {
	row, err := findSetAside(ctx, db, tenantID, eventID)
	if err != nil {
		return err
	}
	if !row.HasFacts {
		return ErrNoFacts
	}
	if row.ParentRejected {
		return ErrParentSetAside
	}
	return moveEvent(ctx, db, row.Seq, StatusSetAside, StatusPending,
		`source = facts, facts = NULL, rejected_at = NULL, last_error = NULL`)
}

// maxAcknowledgeReason is the width of medlog_outbox.acknowledged_reason.
const maxAcknowledgeReason = 200

// Acknowledge closes a set-aside event for good: it stays out of the chain,
// Verify still counts it, but no longer as a problem. reason says why (no
// identifiers).
func Acknowledge(ctx context.Context, db *sqlx.DB, tenantID, eventID, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > maxAcknowledgeReason {
		return invalid("give a reason of 1 to %d bytes", maxAcknowledgeReason)
	}
	row, err := findSetAside(ctx, db, tenantID, eventID)
	if err != nil {
		return err
	}
	return moveEvent(ctx, db, row.Seq, StatusSetAside, StatusAcknowledged,
		`acknowledged_at = now(), acknowledged_reason = $4, facts = NULL`, reason)
}
