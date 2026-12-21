BEGIN;
DROP TRIGGER IF EXISTS trigger_medlog_outbox_guard_status ON medlog_outbox;
DROP FUNCTION IF EXISTS medlog_outbox_guard_status();
DROP INDEX IF EXISTS medlog_outbox_set_aside_idx;
ALTER TABLE medlog_outbox
    DROP CONSTRAINT IF EXISTS medlog_outbox_status_check,
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS facts,
    DROP COLUMN IF EXISTS acknowledged_at,
    DROP COLUMN IF EXISTS acknowledged_reason;
DROP FUNCTION IF EXISTS medlog_outbox_status_of(char, timestamptz, timestamptz, timestamptz);
COMMIT;
