-- A7.2 recovery fencing: attempt identity, canonical transition digest,
-- writer ownership/lease, and bounded retry accounting.
-- Additive and data-preserving. Does not rewrite sealed outbox evidence.

ALTER TABLE medlog_deployment_intents
    ADD COLUMN IF NOT EXISTS attempt_id uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN IF NOT EXISTS transition_digest char(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS owner_id varchar(128) NULL,
    ADD COLUMN IF NOT EXISTS lease_expires_at timestamptz NULL,
    ADD COLUMN IF NOT EXISTS fencing_token bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS retry_count integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_retry_at timestamptz NULL,
    ADD COLUMN IF NOT EXISTS max_retries integer NOT NULL DEFAULT 8;

ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_retry_count_check;
ALTER TABLE medlog_deployment_intents
    ADD CONSTRAINT medlog_deployment_intents_retry_count_check
    CHECK (retry_count >= 0);

ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_max_retries_check;
ALTER TABLE medlog_deployment_intents
    ADD CONSTRAINT medlog_deployment_intents_max_retries_check
    CHECK (max_retries > 0);

ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_fencing_token_check;
ALTER TABLE medlog_deployment_intents
    ADD CONSTRAINT medlog_deployment_intents_fencing_token_check
    CHECK (fencing_token >= 0);

-- One committed fact per operation sequence; rejected/uncertain may retry
-- with distinct attempt_id values without colliding.
ALTER TABLE medlog_deployment_intents
    DROP CONSTRAINT IF EXISTS medlog_deployment_intents_fact_key;

CREATE UNIQUE INDEX IF NOT EXISTS medlog_deployment_intents_committed_fact_uidx
    ON medlog_deployment_intents (site_id, tenant_id, operation_id, operation_seq)
    WHERE fact_kind = 'committed';

CREATE UNIQUE INDEX IF NOT EXISTS medlog_deployment_intents_attempt_uidx
    ON medlog_deployment_intents (site_id, tenant_id, operation_id, operation_seq, fact_kind, attempt_id);

CREATE INDEX IF NOT EXISTS medlog_deployment_intents_lease_retry_idx
    ON medlog_deployment_intents (site_id, next_retry_at, updated_at, intent_id)
    WHERE state NOT IN ('acknowledged', 'quarantined');

-- Outbox: keep one committed fact per sequence; allow multiple rejected /
-- uncertain attempts via attempt-scoped dedupe_key values.
DROP INDEX IF EXISTS medlog_outbox_deployment_dedupe_idx;

CREATE UNIQUE INDEX IF NOT EXISTS medlog_outbox_deployment_committed_uidx
    ON medlog_outbox (site_id, tenant_id, operation_id, operation_seq)
    WHERE event_type = 'deployment'
      AND site_id IS NOT NULL
      AND operation_id IS NOT NULL
      AND operation_seq IS NOT NULL
      AND fact_kind = 'committed';

CREATE UNIQUE INDEX IF NOT EXISTS medlog_outbox_deployment_attempt_dedupe_uidx
    ON medlog_outbox (dedupe_key)
    WHERE event_type = 'deployment'
      AND site_id IS NOT NULL
      AND operation_id IS NOT NULL
      AND fact_kind IN ('rejected', 'uncertain');
