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
--
-- Quiesce expiry: state='quiescing' with quiesce_expires_at <= clock_timestamp()
-- is treated as inactive for writer fences and AnyNonInactiveGate (active and
-- rollback_review never expire). Mutating paths expire the row durably;
-- preflight/PeekGate stay read-only.
--
-- Admission: deployment_audit_admission tracks in-flight OperationManager.Start
-- from permission+admit through durable initial audit (or safe abort). BeginQuiesce
-- / Activate refuse while an unexpired open admission exists so Firestore cannot
-- be created after cutover without an audit trail. Pre-A7.4 binaries that never
-- call Admit cannot participate — operators must drain those replicas first.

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

-- In-flight Start admission (crash-safe via expires_at lease for pre-create
-- 'admitted' rows only). outcome distinguishes:
--   admitted              — Firestore create not attempted; may TTL-expire
--   firestore_uncertain   — create attempted / about to run; never TTL-expire;
--                           blocks BeginQuiesce/Activate/downgrade until
--                           reconciled or operator-resolved
--   abandoned             — safe pre-create abort or TTL sweep
--   definitively_rejected — Firestore proved no commit
--   committed_audited     — initial audit durable; Start completed
--   operator_resolved     — explicit operator escalation cleared the lease
CREATE TABLE IF NOT EXISTS deployment_audit_admission (
    admission_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    operation_id varchar(128) NOT NULL CHECK (operation_id <> ''),
    writer_mode varchar(16) NOT NULL CHECK (writer_mode IN ('a5', 'medlog')),
    outcome varchar(32) NOT NULL DEFAULT 'admitted'
        CHECK (outcome IN (
            'admitted',
            'firestore_uncertain',
            'abandoned',
            'definitively_rejected',
            'committed_audited',
            'operator_resolved'
        )),
    admitted_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    completed_at timestamptz NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS deployment_audit_admission_open_operation_uidx
    ON deployment_audit_admission (operation_id)
    WHERE completed_at IS NULL;

CREATE INDEX IF NOT EXISTS deployment_audit_admission_open_expires_idx
    ON deployment_audit_admission (expires_at)
    WHERE completed_at IS NULL AND outcome = 'admitted';

CREATE INDEX IF NOT EXISTS deployment_audit_admission_uncertain_idx
    ON deployment_audit_admission (admitted_at)
    WHERE completed_at IS NULL AND outcome = 'firestore_uncertain';

-- Atomic A5 fence: when ANY effective non-inactive gate exists, block EVERY
-- A5 insert (including blank/unknown and wrong explicit site_id). Expired
-- quiesce does not fence.
CREATE OR REPLACE FUNCTION deployment_audit_outbox_cutover_gate() RETURNS trigger AS $$
DECLARE
    gate_state varchar(32);
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));
    PERFORM 1 FROM deployment_audit_cutover WHERE state <> 'inactive' FOR SHARE;
    SELECT state INTO gate_state
      FROM deployment_audit_cutover
     WHERE state IN ('active', 'rollback_review')
        OR (
             state = 'quiescing'
         AND (quiesce_expires_at IS NULL OR quiesce_expires_at > clock_timestamp())
           )
     LIMIT 1;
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
-- effective active gate whose site_id matches. Expired quiesce is ignored.
-- Never rewrite NEW.site_id (sealed payload identity must stay consistent).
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

    PERFORM 1 FROM deployment_audit_cutover WHERE state <> 'inactive' FOR SHARE;
    SELECT COUNT(*) INTO non_inactive_count
      FROM deployment_audit_cutover
     WHERE state IN ('active', 'rollback_review')
        OR (
             state = 'quiescing'
         AND (quiesce_expires_at IS NULL OR quiesce_expires_at > clock_timestamp())
           );
    IF non_inactive_count IS DISTINCT FROM 1 THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;

    SELECT state, site_id INTO gate_state, gate_site
      FROM deployment_audit_cutover
     WHERE state IN ('active', 'rollback_review')
        OR (
             state = 'quiescing'
         AND (quiesce_expires_at IS NULL OR quiesce_expires_at > clock_timestamp())
           )
     LIMIT 1;
    IF gate_state IS DISTINCT FROM 'active' OR gate_site IS DISTINCT FROM site_key THEN
        RAISE EXCEPTION 'MEDLOG_WRITER_FENCED'
            USING ERRCODE = 'check_violation';
    END IF;
END;
$$ LANGUAGE plpgsql;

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
