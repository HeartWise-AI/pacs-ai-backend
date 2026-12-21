-- Explicit states for small state machines (state machine audit, item 9).
--
-- 1. medlog_outbox.status: pending -> chained -> shipped, or
--    pending -> set_aside -> pending (requeued) | acknowledged (closed).
--    An event that is set aside no longer keeps its raw identifiers.
-- 2. ingestion_jobs.status gains PAUSED_FOR_DEPLOY, and paused_from_status
--    keeps the status to go back to. A deployment that is running while this
--    migration is applied still resumes its STOPPED jobs (see 000022).
-- 3. iam_account_links: an index to revoke the links of a deleted user.
--
-- Each phase is its own short transaction: the backfill takes row locks only,
-- so jobs keep writing their events while it runs. Every step can be run again.

-- Phase 1: columns (constant default, no table rewrite).
BEGIN;
ALTER TABLE medlog_outbox
    ADD COLUMN IF NOT EXISTS status varchar(16) NOT NULL DEFAULT 'pending',
    -- What Build needs to log a set-aside event later, with every identifier
    -- already replaced by its pseudonym.
    ADD COLUMN IF NOT EXISTS facts jsonb NULL,
    ADD COLUMN IF NOT EXISTS acknowledged_at timestamptz NULL,
    ADD COLUMN IF NOT EXISTS acknowledged_reason varchar(200) NULL;

CREATE OR REPLACE FUNCTION medlog_outbox_status_of(
    hash char, shipped_at timestamptz, rejected_at timestamptz, acknowledged_at timestamptz
) RETURNS varchar AS $$
    SELECT CASE
        WHEN rejected_at IS NOT NULL AND acknowledged_at IS NOT NULL THEN 'acknowledged'
        WHEN rejected_at IS NOT NULL THEN 'set_aside'
        WHEN hash IS NOT NULL AND shipped_at IS NOT NULL THEN 'shipped'
        WHEN hash IS NOT NULL THEN 'chained'
        ELSE 'pending' END
$$ LANGUAGE sql IMMUTABLE;
COMMIT;

-- Phase 2: backfill. Events set aside before this migration still hold their
-- raw source and SQL cannot pseudonymise it, so they go back to pending: the
-- worker builds them again and logs them, or sets them aside without
-- identifiers. The other repairs cover states no code path should have made.
UPDATE medlog_outbox SET rejected_at = NULL
 WHERE rejected_at IS NOT NULL AND acknowledged_at IS NULL
   AND (hash IS NOT NULL OR (source IS NOT NULL AND facts IS NULL));
UPDATE medlog_outbox SET shipped_at = NULL WHERE shipped_at IS NOT NULL AND hash IS NULL;
UPDATE medlog_outbox
   SET status = medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at),
       source = CASE WHEN hash IS NULL AND rejected_at IS NULL THEN source END
 WHERE status IS DISTINCT FROM medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at)
    OR (source IS NOT NULL AND (hash IS NOT NULL OR rejected_at IS NOT NULL));

-- Phase 3: catch up with rows written since phase 2, then guard the table.
BEGIN;
LOCK TABLE medlog_outbox IN SHARE ROW EXCLUSIVE MODE;
UPDATE medlog_outbox
   SET status = medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at),
       source = CASE WHEN hash IS NULL AND rejected_at IS NULL THEN source END
 WHERE status IS DISTINCT FROM medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at)
    OR (source IS NOT NULL AND (hash IS NOT NULL OR rejected_at IS NOT NULL));

-- Refuses a move that is not in the table (internal/medlog/status.go). An
-- api-pacs older than this migration writes only the marker columns: its
-- status follows them, and a source it leaves on a set-aside row is cleared.
CREATE OR REPLACE FUNCTION medlog_outbox_guard_status() RETURNS trigger AS $$
BEGIN
    IF NEW.status = OLD.status THEN
        NEW.status := medlog_outbox_status_of(NEW.hash, NEW.shipped_at, NEW.rejected_at, NEW.acknowledged_at);
    END IF;
    IF NEW.status = 'set_aside' THEN
        NEW.source := NULL;
    END IF;
    IF NEW.status <> OLD.status AND (OLD.status, NEW.status) NOT IN (
        ('pending', 'chained'), ('pending', 'set_aside'),
        ('chained', 'shipped'), ('shipped', 'chained'),
        ('set_aside', 'pending'), ('set_aside', 'acknowledged')
    ) THEN
        RAISE EXCEPTION 'medlog_outbox: illegal move % -> % (seq %)', OLD.status, NEW.status, OLD.seq
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_medlog_outbox_guard_status ON medlog_outbox;
CREATE TRIGGER trigger_medlog_outbox_guard_status
    BEFORE UPDATE ON medlog_outbox
    FOR EACH ROW
    EXECUTE FUNCTION medlog_outbox_guard_status();

ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_status_check;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_status_check CHECK (
    CASE status
        WHEN 'pending' THEN hash IS NULL AND shipped_at IS NULL AND rejected_at IS NULL AND acknowledged_at IS NULL
        WHEN 'chained' THEN hash IS NOT NULL AND shipped_at IS NULL AND rejected_at IS NULL AND source IS NULL
        WHEN 'shipped' THEN hash IS NOT NULL AND shipped_at IS NOT NULL AND rejected_at IS NULL AND source IS NULL
        WHEN 'set_aside' THEN hash IS NULL AND rejected_at IS NOT NULL AND acknowledged_at IS NULL AND source IS NULL
        WHEN 'acknowledged' THEN hash IS NULL AND rejected_at IS NOT NULL AND acknowledged_at IS NOT NULL AND source IS NULL
        ELSE false
    END) NOT VALID;

-- Serves the list of set-aside events; empty on a healthy log.
CREATE INDEX IF NOT EXISTS medlog_outbox_set_aside_idx
    ON medlog_outbox (tenant_id, seq) WHERE status = 'set_aside';
COMMIT;

-- Phase 4: check the existing rows without blocking writers.
ALTER TABLE medlog_outbox VALIDATE CONSTRAINT medlog_outbox_status_check;

-- Ingestion job pause. The new value may not be used in the transaction that
-- adds it, so the checks compare text.
ALTER TYPE inference_ingestion_job_status ADD VALUE IF NOT EXISTS 'PAUSED_FOR_DEPLOY';
ALTER TABLE ingestion_jobs
    ADD COLUMN IF NOT EXISTS paused_from_status inference_ingestion_job_status NULL;
ALTER TABLE ingestion_jobs DROP CONSTRAINT IF EXISTS ingestion_jobs_pause_check;
-- A plain "SET status" on a paused job breaks this check: only a resume, which
-- also clears paused_from_status, can end a pause.
ALTER TABLE ingestion_jobs ADD CONSTRAINT ingestion_jobs_pause_check CHECK (
    (status::text = 'PAUSED_FOR_DEPLOY') = (paused_from_status IS NOT NULL)
    AND (paused_from_status IS NULL OR paused_from_status::text IN ('RUNNING', 'STOPPED')));

-- One row per linked user: small table, short lock.
CREATE INDEX IF NOT EXISTS ix_iam_account_links_active_user
    ON iam_account_links (tenant_id, pacs_user_id) WHERE revoked_at IS NULL;
