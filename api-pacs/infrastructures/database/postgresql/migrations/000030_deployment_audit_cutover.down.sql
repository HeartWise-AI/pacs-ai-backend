-- Data-preserving downgrade for A7.4 cutover gate and writer fences.
-- Drops only additive triggers/functions and the cutover table.
-- Does not delete A5 outbox/chain rows, MedLog deployment evidence, intents,
-- or clinical MedLog history.
--
-- Refuses to drop while any cutover is in progress/active or while MedLog
-- deployment evidence / unresolved intents remain.

DO $$
DECLARE
    genesis_hash text := repeat('0', 64);
    non_inactive bigint;
    deployment_rows bigint;
    advanced_chain bigint;
    unresolved_intents bigint;
BEGIN
    IF to_regclass('public.deployment_audit_cutover') IS NOT NULL THEN
        SELECT COUNT(*) INTO non_inactive
          FROM deployment_audit_cutover
         WHERE state <> 'inactive';
        IF non_inactive > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: cutover gate is not inactive';
        END IF;
    END IF;

    IF to_regclass('public.medlog_outbox') IS NOT NULL THEN
        SELECT COUNT(*) INTO deployment_rows
          FROM medlog_outbox
         WHERE event_type = 'deployment';
        IF deployment_rows > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: MedLog deployment outbox evidence exists';
        END IF;
    END IF;

    IF to_regclass('public.medlog_chain') IS NOT NULL THEN
        SELECT COUNT(*) INTO advanced_chain
          FROM medlog_chain
         WHERE last_seq > 0
            OR (last_hash IS DISTINCT FROM genesis_hash AND last_hash <> '');
        IF advanced_chain > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: advanced MedLog chain evidence exists';
        END IF;
    END IF;

    IF to_regclass('public.medlog_deployment_intents') IS NOT NULL THEN
        SELECT COUNT(*) INTO unresolved_intents
          FROM medlog_deployment_intents
         WHERE state <> 'acknowledged'
            OR COALESCE(last_error_code, '') = 'RETRIES_EXHAUSTED';
        IF unresolved_intents > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: unresolved MedLog deployment intents exist';
        END IF;
    END IF;
END $$;

DROP TRIGGER IF EXISTS trigger_medlog_deployment_intents_cutover_gate ON medlog_deployment_intents;
DROP FUNCTION IF EXISTS medlog_deployment_intents_cutover_gate();
DROP TRIGGER IF EXISTS trigger_medlog_outbox_deployment_cutover_gate ON medlog_outbox;
DROP FUNCTION IF EXISTS medlog_outbox_deployment_cutover_gate();
DROP FUNCTION IF EXISTS medlog_cutover_require_active_site(text);
DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_cutover_gate ON deployment_audit_outbox;
DROP FUNCTION IF EXISTS deployment_audit_outbox_cutover_gate();
DROP INDEX IF EXISTS deployment_audit_cutover_single_non_inactive_idx;
DROP INDEX IF EXISTS deployment_audit_cutover_state_idx;
DROP TABLE IF EXISTS deployment_audit_cutover;
