-- A7.4 (#858): site-scoped cutover gate for first MedLog deployment-audit
-- activation, plus database-level writer fences so stale/pre-A7.4 binaries
-- cannot append after quiesce/activate. Additive and data-preserving.
-- Does not rewrite sealed A5 or MedLog rows or clinical processing.
--
-- Single-site database assumption: at most one non-inactive gate row.
--
-- Lock protocol (deadlock-free ordering — always advisory before row locks):
--   1. pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'))
--   2. pg_advisory_xact_lock(hashtext('deployment_audit_cutover:' || site))
--      (per-site locks for known-site MedLog writers / mutations)
--   3. SELECT … FOR SHARE on deployment_audit_cutover rows in triggers

CREATE TABLE IF NOT EXISTS deployment_audit_cutover (
    site_id varchar(128) PRIMARY KEY,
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

-- Gate rows must store canonical site identity (lowercased, trimmed, not unknown).
ALTER TABLE deployment_audit_cutover
    DROP CONSTRAINT IF EXISTS deployment_audit_cutover_site_id_check;
ALTER TABLE deployment_audit_cutover
    DROP CONSTRAINT IF EXISTS deployment_audit_cutover_site_id_canonical_check;
ALTER TABLE deployment_audit_cutover
    ADD CONSTRAINT deployment_audit_cutover_site_id_canonical_check CHECK (
        site_id = lower(btrim(site_id))
        AND site_id <> ''
        AND site_id <> 'unknown'
    );

CREATE INDEX IF NOT EXISTS deployment_audit_cutover_state_idx
    ON deployment_audit_cutover (state, updated_at);

-- At most one non-inactive gate in the database (single-site cutover).
CREATE UNIQUE INDEX IF NOT EXISTS deployment_audit_cutover_single_non_inactive_idx
    ON deployment_audit_cutover ((1))
    WHERE state <> 'inactive';

-- Atomic A5 fence: when ANY gate is non-inactive, block EVERY A5 insert
-- (including blank/unknown and stale replicas with a different explicit site_id).
CREATE OR REPLACE FUNCTION deployment_audit_outbox_cutover_gate() RETURNS trigger AS $$
DECLARE
    gate_state varchar(32);
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));
    SELECT state INTO gate_state
      FROM deployment_audit_cutover
     WHERE state <> 'inactive'
     LIMIT 1
       FOR SHARE;
    IF gate_state IS NOT NULL THEN
        RAISE EXCEPTION 'A5_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_cutover_gate ON deployment_audit_outbox;
CREATE TRIGGER trigger_deployment_audit_outbox_cutover_gate
    BEFORE INSERT ON deployment_audit_outbox
    FOR EACH ROW
    EXECUTE FUNCTION deployment_audit_outbox_cutover_gate();

-- Shared MedLog writer fence: require canonical NEW.site_id and exactly one
-- active gate whose site_id matches. Never rewrite NEW.site_id (sealed payload
-- identity must stay consistent with the inserted column value).
CREATE OR REPLACE FUNCTION medlog_cutover_require_active_site(p_site_id text) RETURNS void AS $$
DECLARE
    site_key text;
    non_inactive_count int;
    gate_state varchar(32);
    gate_site text;
BEGIN
    site_key := lower(btrim(COALESCE(p_site_id, '')));
    IF p_site_id IS DISTINCT FROM site_key
       OR site_key = ''
       OR site_key = 'unknown' THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:' || site_key));

    -- Lock rows first (FOR SHARE cannot combine with aggregates).
    PERFORM 1 FROM deployment_audit_cutover WHERE state <> 'inactive' FOR SHARE;
    SELECT COUNT(*) INTO non_inactive_count
      FROM deployment_audit_cutover
     WHERE state <> 'inactive';
    IF non_inactive_count IS DISTINCT FROM 1 THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;

    SELECT state, site_id INTO gate_state, gate_site
      FROM deployment_audit_cutover
     WHERE state <> 'inactive'
     LIMIT 1;
    IF gate_state IS DISTINCT FROM 'active' OR gate_site IS DISTINCT FROM site_key THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Atomic MedLog deployment outbox fence.
CREATE OR REPLACE FUNCTION medlog_outbox_deployment_cutover_gate() RETURNS trigger AS $$
BEGIN
    IF NEW.event_type IS DISTINCT FROM 'deployment' THEN
        RETURN NEW;
    END IF;
    PERFORM medlog_cutover_require_active_site(NEW.site_id);
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_medlog_outbox_deployment_cutover_gate ON medlog_outbox;
CREATE TRIGGER trigger_medlog_outbox_deployment_cutover_gate
    BEFORE INSERT ON medlog_outbox
    FOR EACH ROW
    EXECUTE FUNCTION medlog_outbox_deployment_cutover_gate();

-- Atomic MedLog deployment intent fence (same lock protocol as outbox).
CREATE OR REPLACE FUNCTION medlog_deployment_intents_cutover_gate() RETURNS trigger AS $$
BEGIN
    PERFORM medlog_cutover_require_active_site(NEW.site_id);
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_medlog_deployment_intents_cutover_gate ON medlog_deployment_intents;
CREATE TRIGGER trigger_medlog_deployment_intents_cutover_gate
    BEFORE INSERT ON medlog_deployment_intents
    FOR EACH ROW
    EXECUTE FUNCTION medlog_deployment_intents_cutover_gate();
