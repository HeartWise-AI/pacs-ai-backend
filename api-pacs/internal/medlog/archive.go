package medlog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Archive writes each finished UTC day of each tenant's chain to a file that
// is created once and never rewritten: <Dir>/<tenant>/<day>.ndjson (one stored
// document per line, chain order) and <day>.ndjson.sha256 (file digest and
// chain head). Files are made read-only. Point Dir at storage outside the
// Elasticsearch host (on MHI the NAS), so a changed log can be compared with
// its copy and the chain head.
type Archive struct {
	Dir string
	// Lag is how long after midnight UTC a day is archived (default 1 h),
	// leaving time for late events to be chained.
	Lag time.Duration
}

type archiveDay struct {
	TenantID string    `db:"tenant_id"`
	Day      time.Time `db:"day"`
}

// Run archives every finished day not yet archived.
func (a *Archive) Run(ctx context.Context, db *sqlx.DB, now time.Time) error {
	if a == nil || strings.TrimSpace(a.Dir) == "" {
		return nil
	}
	lag := a.Lag
	if lag <= 0 {
		lag = time.Hour
	}
	cutoff := now.UTC().Add(-lag).Truncate(24 * time.Hour)
	var days []archiveDay
	if err := db.SelectContext(ctx, &days, `
		SELECT DISTINCT o.tenant_id, (o.received_time AT TIME ZONE 'UTC')::date AS day
		  FROM medlog_outbox o
		 WHERE o.hash IS NOT NULL
		   AND o.received_time < $1
		   AND NOT EXISTS (SELECT 1 FROM medlog_archive_days a
		                    WHERE a.tenant_id = o.tenant_id
		                      AND a.day = (o.received_time AT TIME ZONE 'UTC')::date)
		 ORDER BY 2, 1`, cutoff); err != nil {
		return err
	}
	for _, day := range days {
		if err := a.archiveDay(ctx, db, day.TenantID, day.Day); err != nil {
			return fmt.Errorf("%s %s: %w", day.TenantID, day.Day.Format("2006-01-02"), err)
		}
	}
	return nil
}

func (a *Archive) archiveDay(ctx context.Context, db *sqlx.DB, tenant string, day time.Time) error {
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	var rows []struct {
		ChainSeq int64  `db:"chain_seq"`
		Hash     string `db:"hash"`
		Document string `db:"document"`
	}
	if err := db.SelectContext(ctx, &rows, `
		SELECT chain_seq, hash, document::text AS document
		  FROM medlog_outbox
		 WHERE tenant_id = $1 AND hash IS NOT NULL
		   AND received_time >= $2 AND received_time < $3
		 ORDER BY chain_seq`, tenant, start, start.Add(24*time.Hour)); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	dir := filepath.Join(a.Dir, strings.TrimPrefix(IndexName(tenant), IndexPrefix))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	name := start.Format("2006-01-02") + ".ndjson"
	path := filepath.Join(dir, name)
	var body strings.Builder
	for _, row := range rows {
		body.WriteString(row.Document)
		body.WriteByte('\n')
	}
	digest := sha256.Sum256([]byte(body.String()))
	sum := hex.EncodeToString(digest[:])
	first, last := rows[0], rows[len(rows)-1]
	if err := writeOnce(path, body.String()); err != nil {
		return err
	}
	manifest := fmt.Sprintf("%s  %s\nevents %d\nfirst_chain_seq %d\nlast_chain_seq %d\nlast_hash %s\n",
		sum, name, len(rows), first.ChainSeq, last.ChainSeq, last.Hash)
	if err := writeOnce(path+".sha256", manifest); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO medlog_archive_days (tenant_id, day, file_name, sha256, events, first_chain_seq, last_chain_seq, last_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		tenant, start, path, sum, len(rows), first.ChainSeq, last.ChainSeq, last.Hash)
	return err
}

// writeOnce creates path, failing if it exists, and makes it read-only. A
// file left by a crash before the database row was written is kept only if
// its content is identical.
func writeOnce(path, content string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o440)
	if os.IsExist(err) {
		existing, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if string(existing) != content {
			return fmt.Errorf("%s exists with different content; not overwritten", path)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}
