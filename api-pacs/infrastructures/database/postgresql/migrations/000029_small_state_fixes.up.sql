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
-- The whole file is sent as one message, where a statement outside
-- BEGIN/COMMIT would join the transaction that follows it: every statement is
-- in an explicit transaction. Every step can be run again: when one fails, force
-- the previous version and retry.

-- medlog_outbox is live and large, and a write to it that waits too long loses
-- its event. So no scan of it runs under a lock that stops writers:
--   1. add the columns (no row is rewritten: nearly every row is shipped, the
--      constant default of the new column) and note the last event;
--   2. with reads only, list the older events that are not plainly shipped;
--   3. under a second short lock, repair those and the events written since,
--      found by primary key, and install the guard and the check.
-- Until 3, an api-pacs that runs writes the marker columns only, as before.
-- The lock is tried for 1 s at a time, up to 30 times, so that writers never
-- queue behind it for long.
BEGIN;
CREATE OR REPLACE FUNCTION pg_temp.lock_medlog_outbox() RETURNS void AS $$
BEGIN
    PERFORM set_config('lock_timeout', '1s', true);
    FOR attempt IN 1..30 LOOP
        BEGIN
            LOCK TABLE medlog_outbox IN ACCESS EXCLUSIVE MODE;
            RETURN;
        EXCEPTION WHEN lock_not_available THEN
            PERFORM pg_sleep(0.5);
        END;
    END LOOP;
    RAISE EXCEPTION 'medlog_outbox is busy: force the previous version and retry';
END;
$$ LANGUAGE plpgsql;
DROP TABLE IF EXISTS pg_temp.medlog_outbox_to_check;
CREATE TEMP TABLE medlog_outbox_to_check (seq bigint PRIMARY KEY);
CREATE TEMP TABLE IF NOT EXISTS medlog_outbox_last (seq bigint);
TRUNCATE pg_temp.medlog_outbox_last;
SELECT pg_temp.lock_medlog_outbox();
ALTER TABLE medlog_outbox
    ADD COLUMN IF NOT EXISTS status varchar(16) NOT NULL DEFAULT 'shipped',
    -- What Build needs to log a set-aside event later, with every identifier
    -- already replaced by its pseudonym.
    ADD COLUMN IF NOT EXISTS facts jsonb NULL,
    ADD COLUMN IF NOT EXISTS acknowledged_at timestamptz NULL,
    ADD COLUMN IF NOT EXISTS acknowledged_reason varchar(200) NULL;
ALTER TABLE medlog_outbox ALTER COLUMN status SET DEFAULT 'pending';
-- The lock waited for every open insert, so an event missing here gets a
-- higher seq.
INSERT INTO medlog_outbox_last SELECT COALESCE(MAX(seq), 0) FROM medlog_outbox;
COMMIT;

BEGIN;
INSERT INTO medlog_outbox_to_check
SELECT seq FROM medlog_outbox
 WHERE seq <= (SELECT seq FROM medlog_outbox_last)
   AND (status <> 'shipped' OR hash IS NULL OR shipped_at IS NULL
        OR num_nonnulls(source, facts, rejected_at, acknowledged_at) > 0);
COMMIT;

BEGIN;
SELECT pg_temp.lock_medlog_outbox();
INSERT INTO medlog_outbox_to_check
SELECT seq FROM medlog_outbox WHERE seq > (SELECT seq FROM medlog_outbox_last);
ANALYZE medlog_outbox_to_check;
DROP TRIGGER IF EXISTS trigger_medlog_outbox_guard_status ON medlog_outbox;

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

-- Events set aside before this migration still hold their raw source and SQL
-- cannot pseudonymise it, so they go back to pending: the worker builds them
-- again and logs them, or sets them aside without identifiers. Acknowledged
-- events come back from a down migration with their reason in last_error. The
-- other repairs cover states no code path should have made.
UPDATE medlog_outbox o SET acknowledged_at = rejected_at, acknowledged_reason = substr(last_error, 15)
 FROM medlog_outbox_to_check c WHERE o.seq = c.seq AND rejected_at IS NOT NULL AND acknowledged_at IS NULL AND hash IS NULL AND source IS NULL
   AND last_error LIKE 'acknowledged: _%';
UPDATE medlog_outbox o SET rejected_at = NULL
 FROM medlog_outbox_to_check c WHERE o.seq = c.seq AND rejected_at IS NOT NULL AND acknowledged_at IS NULL
   AND (hash IS NOT NULL OR (source IS NOT NULL AND facts IS NULL));
UPDATE medlog_outbox o SET shipped_at = NULL FROM medlog_outbox_to_check c WHERE o.seq = c.seq AND shipped_at IS NOT NULL AND hash IS NULL;
UPDATE medlog_outbox o
   SET status = medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at),
       source = CASE WHEN hash IS NULL AND rejected_at IS NULL THEN source END
 FROM medlog_outbox_to_check c WHERE o.seq = c.seq AND (status IS DISTINCT FROM medlog_outbox_status_of(hash, shipped_at, rejected_at, acknowledged_at)
    OR (source IS NOT NULL AND (hash IS NOT NULL OR rejected_at IS NOT NULL)));

-- Refuses a move that is not in the table (internal/medlog/status.go), an
-- event that does not start as pending, and any change to what an event is or
-- to its sealed place in the chain. An api-pacs older than this migration
-- writes only the marker columns: its status follows them. It would drop the
-- facts of an event it sets aside, so that is refused: its batch rolls back
-- and the events wait, pending, for the new version.
CREATE OR REPLACE FUNCTION medlog_outbox_guard_status() RETURNS trigger AS $$
DECLARE
    older_writer boolean;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'pending' THEN
            RAISE EXCEPTION 'medlog_outbox: an event starts as pending, not %', NEW.status
                USING ERRCODE = 'check_violation';
        END IF;
        -- medlog-verify finds a stuck event by its age.
        IF NEW.created_at > clock_timestamp() + interval '5 seconds' THEN
            RAISE EXCEPTION 'medlog_outbox: created_at is in the future'
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;
    older_writer := NEW.status = OLD.status;
    IF older_writer THEN
        NEW.status := medlog_outbox_status_of(NEW.hash, NEW.shipped_at, NEW.rejected_at, NEW.acknowledged_at);
    END IF;
    IF NEW.status <> OLD.status AND (OLD.status, NEW.status) NOT IN (
        ('pending', 'chained'), ('pending', 'set_aside'),
        ('chained', 'shipped'), ('shipped', 'chained'),
        ('set_aside', 'pending'), ('set_aside', 'acknowledged')
    ) THEN
        RAISE EXCEPTION 'medlog_outbox: illegal move % -> % (seq %)', OLD.status, NEW.status, OLD.seq
            USING ERRCODE = 'check_violation';
    END IF;
    IF older_writer AND OLD.status = 'pending' AND NEW.status = 'set_aside' AND NEW.facts IS NULL THEN
        RAISE EXCEPTION 'medlog_outbox: event seq % set aside without its facts: it stays pending until api-pacs is updated', OLD.seq
            USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.status = 'chained' AND NEW.status = 'shipped' AND NEW.shipped_at > clock_timestamp() + interval '5 seconds' THEN
        RAISE EXCEPTION 'medlog_outbox: shipped_at is in the future (seq %)', OLD.seq
            USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.seq, NEW.event_id, NEW.tenant_id, NEW.event_type, NEW.run_id, NEW.parent_event_id, NEW.event_time,
        NEW.created_at, NEW.producer, NEW.request_digest, NEW.dedupe_key)
        IS DISTINCT FROM (OLD.seq, OLD.event_id, OLD.tenant_id, OLD.event_type, OLD.run_id, OLD.parent_event_id, OLD.event_time,
        OLD.created_at, OLD.producer, OLD.request_digest, OLD.dedupe_key)
       OR OLD.status = 'pending' AND NEW.status = 'pending' AND NEW.source IS DISTINCT FROM OLD.source
       OR OLD.status IN ('chained', 'shipped')
          AND (NEW.chain_seq, NEW.prev_hash, NEW.hash, NEW.document, NEW.received_time)
              IS DISTINCT FROM (OLD.chain_seq, OLD.prev_hash, OLD.hash, OLD.document, OLD.received_time)
       OR OLD.status = NEW.status AND OLD.status IN ('shipped', 'acknowledged') AND NEW IS DISTINCT FROM OLD
    THEN
        RAISE EXCEPTION 'medlog_outbox: a % event cannot be rewritten (seq %)', OLD.status, OLD.seq
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_medlog_outbox_guard_status
    BEFORE INSERT OR UPDATE ON medlog_outbox
    FOR EACH ROW
    EXECUTE FUNCTION medlog_outbox_guard_status();

ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_status_check;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_status_check CHECK (
    CASE WHEN status IN ('chained', 'shipped') THEN
        num_nulls(chain_seq, prev_hash, hash, document, received_time) = 0
        AND num_nonnulls(source, facts, rejected_at, acknowledged_at, acknowledged_reason) = 0
        AND (shipped_at IS NOT NULL) = (status = 'shipped')
    WHEN status IN ('pending', 'set_aside', 'acknowledged') THEN
        num_nonnulls(chain_seq, prev_hash, hash, document, received_time, shipped_at) = 0
        AND CASE status
            WHEN 'pending' THEN num_nonnulls(facts, rejected_at, acknowledged_at, acknowledged_reason) = 0
            WHEN 'set_aside' THEN rejected_at IS NOT NULL AND num_nonnulls(source, acknowledged_at, acknowledged_reason) = 0
            ELSE rejected_at IS NOT NULL AND acknowledged_at IS NOT NULL AND num_nonnulls(source, facts) = 0
                 AND btrim(COALESCE(acknowledged_reason, '')) <> '' END
    ELSE false END) NOT VALID;
COMMIT;

-- Check the existing rows without blocking writers. A row that SQL
-- cannot repair (a chained event without its document) must not leave the
-- migration half applied: the constraint still holds for every new write.
BEGIN;
DO $$
BEGIN
    ALTER TABLE medlog_outbox VALIDATE CONSTRAINT medlog_outbox_status_check;
EXCEPTION WHEN check_violation THEN
    RAISE WARNING 'medlog_outbox: existing rows break medlog_outbox_status_check; run medlog-verify';
END;
$$;
COMMIT;

-- Ingestion job pause. The new value may not be used in the transaction that
-- adds it, so the checks compare text.
BEGIN;
SET LOCAL lock_timeout = '10s';
ALTER TYPE inference_ingestion_job_status ADD VALUE IF NOT EXISTS 'PAUSED_FOR_DEPLOY';
ALTER TABLE ingestion_jobs
    ADD COLUMN IF NOT EXISTS paused_from_status inference_ingestion_job_status NULL;
ALTER TABLE ingestion_jobs DROP CONSTRAINT IF EXISTS ingestion_jobs_pause_check;
-- A plain "SET status" on a paused job breaks this check: only a resume, which
-- also clears paused_from_status, can end a pause.
ALTER TABLE ingestion_jobs ADD CONSTRAINT ingestion_jobs_pause_check CHECK (
    (status::text = 'PAUSED_FOR_DEPLOY') = (paused_from_status IS NOT NULL)
    AND (paused_from_status IS NULL OR paused_from_status::text IN ('RUNNING', 'STOPPED')));
COMMIT;

-- One row per linked user: small table, short lock.
BEGIN;
SET LOCAL lock_timeout = '10s';
CREATE INDEX IF NOT EXISTS ix_iam_account_links_active_user
    ON iam_account_links (tenant_id, pacs_user_id) WHERE revoked_at IS NULL;
COMMIT;
