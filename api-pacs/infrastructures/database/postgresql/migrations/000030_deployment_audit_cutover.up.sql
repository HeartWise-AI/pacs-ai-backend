-- A7.4 (#858): site-scoped cutover gate for first MedLog deployment-audit
-- activation. Additive and data-preserving. Does not alter A5 outbox/chain
-- tables, sealed MedLog rows, or clinical processing.

CREATE TABLE IF NOT EXISTS deployment_audit_cutover (
    site_id varchar(128) PRIMARY KEY CHECK (site_id <> ''),
    generation bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    state varchar(32) NOT NULL,
    quiesce_token uuid NULL,
    quiesce_expires_at timestamptz NULL,
    activated_at timestamptz NULL,
    last_reason_code varchar(64) NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT deployment_audit_cutover_state_check CHECK (
        state IN ('inactive', 'quiescing', 'active', 'rollback_review')
    )
);

CREATE INDEX IF NOT EXISTS deployment_audit_cutover_state_idx
    ON deployment_audit_cutover (state, updated_at);
