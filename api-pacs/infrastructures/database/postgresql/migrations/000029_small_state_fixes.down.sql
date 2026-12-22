-- Not during a model deployment: a paused job goes back to STOPPED, which is
-- how a pause looked before, but the running deployment may not resume it.
BEGIN;
ALTER TABLE ingestion_jobs DROP CONSTRAINT IF EXISTS ingestion_jobs_pause_check;
ALTER TABLE ingestion_jobs DROP COLUMN IF EXISTS paused_from_status;
UPDATE ingestion_jobs SET status = 'STOPPED' WHERE status::text = 'PAUSED_FOR_DEPLOY';
ALTER TYPE inference_ingestion_job_status RENAME TO inference_ingestion_job_status_old;
CREATE TYPE inference_ingestion_job_status AS ENUM ('RUNNING', 'STOPPED');
ALTER TABLE ingestion_jobs ALTER COLUMN status TYPE inference_ingestion_job_status
    USING status::text::inference_ingestion_job_status;
DROP TYPE inference_ingestion_job_status_old;
COMMIT;

BEGIN;
DROP INDEX IF EXISTS ix_iam_account_links_active_user;
COMMIT;

-- Nothing of a set-aside event is lost: its facts (pseudonyms only) go back to
-- source, and an acknowledgement to last_error, where the up migration finds
-- both again. Until then the older medlog-verify reports these events.
BEGIN;
DROP TRIGGER IF EXISTS trigger_medlog_outbox_guard_status ON medlog_outbox;
DROP FUNCTION IF EXISTS medlog_outbox_guard_status();
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_status_check;
UPDATE medlog_outbox SET source = facts WHERE status = 'set_aside' AND facts IS NOT NULL;
UPDATE medlog_outbox SET last_error = 'acknowledged: ' || acknowledged_reason WHERE status = 'acknowledged';
ALTER TABLE medlog_outbox
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS facts,
    DROP COLUMN IF EXISTS acknowledged_at,
    DROP COLUMN IF EXISTS acknowledged_reason;
DROP FUNCTION IF EXISTS medlog_outbox_status_of(char, timestamptz, timestamptz, timestamptz);
COMMIT;
