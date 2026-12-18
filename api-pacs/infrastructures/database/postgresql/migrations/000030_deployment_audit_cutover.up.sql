-- A7.4 (#858): site-scoped cutover gate for first MedLog deployment-audit
-- activation, plus database-level writer fences so stale/pre-A7.4 binaries
-- cannot append after quiesce/activate. Additive and data-preserving.
-- Does not rewrite sealed A5 or MedLog rows or clinical processing.
--
-- Lock protocol (deadlock-free ordering — always advisory before row locks):
--   1. pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'))
--      taken by every cutover mutation and by blank/'unknown' A5 inserts (so
--      unset-PACS_SITE_ID writers cannot slip past an active site gate).
--   2. pg_advisory_xact_lock(hashtext('deployment_audit_cutover:' || site))
--      for the concrete site (known-site triggers + BeginQuiesce/Activate/Clear).
--   3. SELECT … FOR SHARE on deployment_audit_cutover rows in triggers so
--      Activate/Clear (row UPDATE) wait for in-flight inserts, and inserts
--      wait for in-flight gate transitions. Missing gate row still allows
--      inactive A5 appends; the site advisory serializes with EnsureInactive.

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

-- Atomic A5 fence: BEFORE INSERT rejects outbox rows unless the site gate is
-- missing (legacy / not yet cut over) or explicitly inactive. Holds against
-- stale Go writers that never call AssertWriterAllowed.
CREATE OR REPLACE FUNCTION deployment_audit_outbox_cutover_gate() RETURNS trigger AS $$
DECLARE
    gate_state varchar(32);
    site_key text;
BEGIN
    site_key := lower(btrim(COALESCE(NEW.site_id, '')));
    IF site_key = '' OR site_key = 'unknown' THEN
        -- Serialize with any cutover mutation; fence if any site is non-inactive.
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
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:' || site_key));
    SELECT state INTO gate_state
      FROM deployment_audit_cutover
     WHERE site_id = NEW.site_id
       FOR SHARE;
    IF gate_state IS NOT NULL AND gate_state <> 'inactive' THEN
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

-- Atomic MedLog deployment fence: deployment outbox rows require an active gate.
-- Clinical MedLog rows are unchanged.
CREATE OR REPLACE FUNCTION medlog_outbox_deployment_cutover_gate() RETURNS trigger AS $$
DECLARE
    gate_state varchar(32);
    site_key text;
BEGIN
    IF NEW.event_type IS DISTINCT FROM 'deployment' THEN
        RETURN NEW;
    END IF;
    site_key := lower(btrim(COALESCE(NEW.site_id, '')));
    IF site_key = '' OR site_key = 'unknown' THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:' || site_key));
    SELECT state INTO gate_state
      FROM deployment_audit_cutover
     WHERE site_id = NEW.site_id
       FOR SHARE;
    IF gate_state IS DISTINCT FROM 'active' THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_medlog_outbox_deployment_cutover_gate ON medlog_outbox;
CREATE TRIGGER trigger_medlog_outbox_deployment_cutover_gate
    BEFORE INSERT ON medlog_outbox
    FOR EACH ROW
    EXECUTE FUNCTION medlog_outbox_deployment_cutover_gate();
