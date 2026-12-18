-- A7.2 (#856): durable deployment transition intents and quarantine metadata
-- for MedLog writers. Additive and forward-compatible. Does not switch the
-- default writer (A5 remains authoritative until explicit selection + A7.4).
--
-- Intents are a recovery ledger, not a second audit hash chain. Sealed
-- evidence remains in medlog_outbox / medlog_chain (per tenant).

CREATE TABLE IF NOT EXISTS medlog_deployment_intents (
    intent_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id uuid NOT NULL,
    site_id varchar(128) NOT NULL CHECK (site_id <> ''),
    tenant_id varchar(50) NOT NULL CHECK (tenant_id <> ''),
    operation_id varchar(128) NOT NULL CHECK (operation_id <> ''),
    operation_seq bigint NOT NULL CHECK (operation_seq > 0),
    fact_kind varchar(32) NOT NULL CHECK (fact_kind IN ('committed', 'rejected', 'uncertain')),
    payload_digest char(64) NOT NULL CHECK (payload_digest <> ''),
    state varchar(32) NOT NULL CHECK (state IN (
        'intent_persisted',
        'firestore_committed',
        'firestore_aborted',
        'firestore_uncertain',
        'medlog_appended',
        'acknowledged',
        'quarantined'
    )),
    -- Validated pre-seal document JSON (BuildDeployment output). Never free-text errors.
    document jsonb NOT NULL,
    dedupe_key varchar(200) NOT NULL CHECK (dedupe_key <> ''),
    -- Allowlisted recovery/error codes only (never raw upstream text).
    last_error_code varchar(64) NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    quarantined_at timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT medlog_deployment_intents_event_id_key UNIQUE (event_id),
    CONSTRAINT medlog_deployment_intents_fact_key UNIQUE (site_id, tenant_id, operation_id, operation_seq, fact_kind)
);

CREATE INDEX IF NOT EXISTS medlog_deployment_intents_open_idx
    ON medlog_deployment_intents (tenant_id, state, updated_at)
    WHERE state <> 'acknowledged';

CREATE INDEX IF NOT EXISTS medlog_deployment_intents_operation_idx
    ON medlog_deployment_intents (site_id, tenant_id, operation_id, operation_seq);

-- Site-scoped non-sensitive quarantine counters for operator metrics.
CREATE TABLE IF NOT EXISTS medlog_deployment_quarantine_metrics (
    site_id varchar(128) NOT NULL CHECK (site_id <> ''),
    reason_code varchar(64) NOT NULL CHECK (reason_code <> ''),
    total bigint NOT NULL DEFAULT 0 CHECK (total >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, reason_code)
);
