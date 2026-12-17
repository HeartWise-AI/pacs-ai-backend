-- Data-preserving downgrade: remove only fencing columns/indexes introduced by
-- 000028. Intent rows and sealed outbox/chain evidence remain. Restores the
-- pre-000028 committed/rejected/uncertain fact uniqueness constraint.

DROP INDEX IF EXISTS medlog_deployment_intents_lease_retry_idx;
DROP INDEX IF EXISTS medlog_deployment_intents_attempt_uidx;
DROP INDEX IF EXISTS medlog_deployment_intents_committed_fact_uidx;

ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_retry_count_check,
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_max_retries_check,
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_fencing_token_check;

ALTER TABLE medlog_deployment_intents
    DROP COLUMN IF EXISTS attempt_id,
    DROP COLUMN IF EXISTS transition_digest,
    DROP COLUMN IF EXISTS owner_id,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS fencing_token,
    DROP COLUMN IF EXISTS retry_count,
    DROP COLUMN IF EXISTS next_retry_at,
    DROP COLUMN IF EXISTS max_retries;

ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_fact_key;
ALTER TABLE medlog_deployment_intents
    ADD CONSTRAINT medlog_deployment_intents_fact_key
    UNIQUE (site_id, tenant_id, operation_id, operation_seq, fact_kind);

-- Restore pre-000028 outbox uniqueness (one row per fact_kind at a sequence).
DROP INDEX IF EXISTS medlog_outbox_deployment_attempt_dedupe_uidx;
DROP INDEX IF EXISTS medlog_outbox_deployment_committed_uidx;

CREATE UNIQUE INDEX IF NOT EXISTS medlog_outbox_deployment_dedupe_idx
    ON medlog_outbox (site_id, tenant_id, operation_id, operation_seq, fact_kind)
    WHERE event_type = 'deployment'
      AND site_id IS NOT NULL
      AND operation_id IS NOT NULL
      AND operation_seq IS NOT NULL
      AND fact_kind IS NOT NULL;
