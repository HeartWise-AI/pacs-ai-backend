-- Append-only deployment audit outbox (A5 / #822). Local durable evidence of
-- who requested, approved and executed each deployment transition. A worker
-- forwards sealed documents to the independently protected site log
-- (Elasticsearch index deployment-audit-events). Payload columns are never
-- updated after insert; only shipping metadata may change.
CREATE TABLE IF NOT EXISTS deployment_audit_outbox (
    seq bigserial PRIMARY KEY,
    event_id uuid NOT NULL DEFAULT gen_random_uuid(),
    site_id varchar(128) NOT NULL CHECK (site_id <> ''),
    tenant_id varchar(50) NOT NULL CHECK (tenant_id <> ''),
    operation_id varchar(128) NOT NULL CHECK (operation_id <> ''),
    operation_seq bigint NOT NULL CHECK (operation_seq > 0),
    event_kind varchar(64) NOT NULL CHECK (event_kind <> ''),
    occurred_at timestamptz NOT NULL,
    document jsonb NOT NULL,
    chain_seq bigint NULL,
    prev_hash char(64) NULL,
    hash char(64) NULL,
    shipped_at timestamptz NULL,
    attempts integer NOT NULL DEFAULT 0,
    last_error text NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT deployment_audit_outbox_event_id_key UNIQUE (event_id),
    CONSTRAINT deployment_audit_outbox_operation_seq_key UNIQUE (operation_id, operation_seq),
    CONSTRAINT deployment_audit_outbox_site_chain_key UNIQUE (site_id, chain_seq)
);

CREATE INDEX IF NOT EXISTS deployment_audit_outbox_unshipped_idx
    ON deployment_audit_outbox (seq)
    WHERE hash IS NOT NULL AND shipped_at IS NULL;
CREATE INDEX IF NOT EXISTS deployment_audit_outbox_tenant_idx
    ON deployment_audit_outbox (tenant_id, seq DESC);
CREATE INDEX IF NOT EXISTS deployment_audit_outbox_operation_idx
    ON deployment_audit_outbox (operation_id, operation_seq);

CREATE TABLE IF NOT EXISTS deployment_audit_chain (
    site_id varchar(128) PRIMARY KEY,
    last_seq bigint NOT NULL,
    last_hash char(64) NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Refuse payload mutation after insert. Shipping metadata is the only exception.
CREATE OR REPLACE FUNCTION deployment_audit_outbox_append_only() RETURNS trigger AS $$
BEGIN
    IF NEW.event_id IS DISTINCT FROM OLD.event_id
        OR NEW.site_id IS DISTINCT FROM OLD.site_id
        OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.operation_id IS DISTINCT FROM OLD.operation_id
        OR NEW.operation_seq IS DISTINCT FROM OLD.operation_seq
        OR NEW.event_kind IS DISTINCT FROM OLD.event_kind
        OR NEW.occurred_at IS DISTINCT FROM OLD.occurred_at
        OR NEW.document IS DISTINCT FROM OLD.document
        OR NEW.chain_seq IS DISTINCT FROM OLD.chain_seq
        OR NEW.prev_hash IS DISTINCT FROM OLD.prev_hash
        OR NEW.hash IS DISTINCT FROM OLD.hash
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deployment_audit_outbox is append-only';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_append_only ON deployment_audit_outbox;
CREATE TRIGGER trigger_deployment_audit_outbox_append_only
    BEFORE UPDATE ON deployment_audit_outbox
    FOR EACH ROW
    EXECUTE FUNCTION deployment_audit_outbox_append_only();

CREATE OR REPLACE FUNCTION deployment_audit_outbox_no_delete() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'deployment_audit_outbox is append-only';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_no_delete ON deployment_audit_outbox;
CREATE TRIGGER trigger_deployment_audit_outbox_no_delete
    BEFORE DELETE ON deployment_audit_outbox
    FOR EACH ROW
    EXECUTE FUNCTION deployment_audit_outbox_no_delete();
