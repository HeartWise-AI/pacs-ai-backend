-- Data-preserving downgrade for A7.4 cutover gate and writer fences.
-- Drops only additive triggers/functions and the cutover/admission tables.
-- Does not delete A5 outbox/chain rows, MedLog deployment evidence, intents,
-- or clinical MedLog history.
--
-- Refuses to drop while any cutover is in progress/active, while open
-- admissions remain, or while MedLog deployment evidence / unresolved intents
-- remain.
-- medlog_chain is shared with clinical MedLog; clinical-only chain heads must
-- not block cutover downgrade when there is no deployment audit cutover activity.
--
-- Entire eligibility check + DROP sequence runs inside one DO block so the
-- __sites__ advisory xact lock serializes against BeginQuiesce/Activate/
-- ClearActiveWhenEmpty and A5/MedLog insert triggers even under autocommit psql.

DO $$
DECLARE
    non_inactive bigint;
    open_admissions bigint;
    deployment_rows bigint;
    unresolved_intents bigint;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('deployment_audit_cutover:__sites__'));

    IF to_regclass('public.deployment_audit_cutover') IS NOT NULL THEN
        SELECT COUNT(*) INTO non_inactive
          FROM deployment_audit_cutover
         WHERE state <> 'inactive';
        IF non_inactive > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: cutover gate is not inactive';
        END IF;
    END IF;

    IF to_regclass('public.deployment_audit_admission') IS NOT NULL THEN
        SELECT COUNT(*) INTO open_admissions
          FROM deployment_audit_admission
         WHERE completed_at IS NULL;
        IF open_admissions > 0 THEN
            RAISE EXCEPTION
                'refusing 000030 downgrade: open deployment admissions remain';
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

    EXECUTE 'DROP TRIGGER IF EXISTS trigger_medlog_deployment_intents_cutover_gate ON medlog_deployment_intents';
    EXECUTE 'DROP FUNCTION IF EXISTS medlog_deployment_intents_cutover_gate()';
    EXECUTE 'DROP TRIGGER IF EXISTS trigger_medlog_outbox_deployment_cutover_gate ON medlog_outbox';
    EXECUTE 'DROP FUNCTION IF EXISTS medlog_outbox_deployment_cutover_gate()';
    EXECUTE 'DROP FUNCTION IF EXISTS medlog_cutover_require_active_site(text)';
    EXECUTE 'DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_cutover_gate ON deployment_audit_outbox';
    EXECUTE 'DROP FUNCTION IF EXISTS deployment_audit_outbox_cutover_gate()';
    EXECUTE 'DROP INDEX IF EXISTS deployment_audit_admission_uncertain_idx';
    EXECUTE 'DROP INDEX IF EXISTS deployment_audit_admission_open_expires_idx';
    EXECUTE 'DROP INDEX IF EXISTS deployment_audit_admission_open_operation_uidx';
    EXECUTE 'DROP TABLE IF EXISTS deployment_audit_admission';
    EXECUTE 'DROP INDEX IF EXISTS deployment_audit_cutover_single_non_inactive_idx';
    EXECUTE 'DROP INDEX IF EXISTS deployment_audit_cutover_state_idx';
    EXECUTE 'DROP TABLE IF EXISTS deployment_audit_cutover';
END $$;
