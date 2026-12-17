-- A7.1 (#855): forward-compatible MedLog columns and constraints for
-- deployment facts. No production writer switch in this migration — A7.2
-- activates durable writes. Clinical event types and existing rows are
-- unchanged. Deployment events are excluded from clinical usage counts.

ALTER TABLE medlog_outbox
    ADD COLUMN IF NOT EXISTS site_id varchar(128) NULL,
    ADD COLUMN IF NOT EXISTS operation_id varchar(128) NULL,
    ADD COLUMN IF NOT EXISTS operation_seq bigint NULL,
    ADD COLUMN IF NOT EXISTS fact_kind varchar(32) NULL,
    ADD COLUMN IF NOT EXISTS deployment_payload_digest char(64) NULL;

ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_event_type_check;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_event_type_check CHECK (event_type IN (
    'inference-start', 'internal-artifact', 'human-output', 'user-feedback', 'outcome', 'annotation', 'deployment'));

-- Deployment correlation uses a bounded deploy: run_id, never an inference job id.
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_run_id;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_deployment_run_id CHECK (
    event_type <> 'deployment' OR run_id LIKE 'deploy:%'
);

-- Deployment facts are roots: they do not parent on clinical events.
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_no_parent;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_deployment_no_parent CHECK (
    event_type <> 'deployment' OR parent_event_id IS NULL
);

-- Required deployment correlation columns when event_type = deployment.
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_fields;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_deployment_fields CHECK (
    event_type <> 'deployment' OR (
        site_id IS NOT NULL AND site_id <> '' AND
        operation_id IS NOT NULL AND operation_id <> '' AND
        operation_seq IS NOT NULL AND operation_seq > 0 AND
        fact_kind IN ('committed', 'rejected', 'uncertain') AND
        deployment_payload_digest IS NOT NULL AND deployment_payload_digest <> ''
    )
);

-- Clinical rows must not carry deployment correlation columns.
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_clinical_no_deployment_cols;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_clinical_no_deployment_cols CHECK (
    event_type = 'deployment' OR (
        site_id IS NULL AND
        operation_id IS NULL AND
        operation_seq IS NULL AND
        fact_kind IS NULL AND
        deployment_payload_digest IS NULL
    )
);

-- Dedupe key: (site, tenant, operation_id, sequence, fact_kind).
-- Identical replay vs conflict is decided by deployment_payload_digest
-- equality on the same key (same digest = replay; different = conflict).
CREATE UNIQUE INDEX IF NOT EXISTS medlog_outbox_deployment_dedupe_idx
    ON medlog_outbox (site_id, tenant_id, operation_id, operation_seq, fact_kind)
    WHERE event_type = 'deployment';

-- Per-operation ordering within site and tenant.
CREATE INDEX IF NOT EXISTS medlog_outbox_deployment_operation_idx
    ON medlog_outbox (site_id, tenant_id, operation_id, operation_seq)
    WHERE event_type = 'deployment';

CREATE INDEX IF NOT EXISTS medlog_outbox_deployment_registration_idx
    ON medlog_outbox (tenant_id, operation_id)
    WHERE event_type = 'deployment' AND operation_id IS NOT NULL;
