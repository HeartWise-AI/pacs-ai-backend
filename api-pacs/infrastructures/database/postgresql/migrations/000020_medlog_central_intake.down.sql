DROP INDEX IF EXISTS medlog_outbox_tenant_run_idx;
DROP INDEX IF EXISTS medlog_outbox_dedupe_idx;
ALTER TABLE medlog_outbox DROP COLUMN IF EXISTS dedupe_key, DROP COLUMN IF EXISTS request_digest, DROP COLUMN IF EXISTS producer;
DROP TABLE IF EXISTS ingestion_processing_run_origins;
CREATE OR REPLACE FUNCTION medlog_processing_job_events() RETURNS trigger AS $$
DECLARE
    old_status text := CASE WHEN TG_OP = 'UPDATE' THEN OLD.status::text END;
    new_status text := NEW.status::text;
    old_terminal boolean := old_status IN ('completed', 'failed', 'skipped', 'cancelled');
    new_terminal boolean := new_status IN ('completed', 'failed', 'skipped', 'cancelled');
    src jsonb;
    start_id uuid;
BEGIN
    IF TG_OP = 'UPDATE' AND old_status IS NOT DISTINCT FROM new_status THEN
        RETURN NEW;
    END IF;
    BEGIN
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'source', 'ingestion-job',
            'job_id', NEW.id,
            'processing_run_id', NEW.processing_run_id,
            'model_name', NEW.model_name,
            'model_version', NEW.model_version,
            'modality', NEW.modality,
            'status', new_status,
            'skip_reason_code', NEW.skip_reason_code,
            'study_service_job_id', NEW.study_service_job_id,
            'study_instance_uid', c.study_instance_uid,
            'requested_by_user_id', r.requested_by_user_id,
            'run_trigger', r.run_trigger::text))
          INTO src
          FROM (SELECT 1) AS one
          LEFT JOIN ingestion_candidates c ON c.id = NEW.candidate_id
          LEFT JOIN ingestion_processing_runs r ON r.id = NEW.processing_run_id;

        IF TG_OP = 'INSERT' OR (old_terminal AND NOT new_terminal) THEN
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
            VALUES (NEW.tenant_id, 'inference-start', NEW.id, src);
        END IF;

        IF new_terminal AND (TG_OP = 'INSERT' OR NOT old_terminal) THEN
            SELECT event_id INTO start_id FROM medlog_outbox
             WHERE run_id = NEW.id AND event_type = 'inference-start'
             ORDER BY seq DESC LIMIT 1;
            IF start_id IS NULL THEN
                -- A job created before the log existed.
                INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
                VALUES (NEW.tenant_id, 'inference-start', NEW.id, src || '{"backfilled": true}'::jsonb)
                RETURNING event_id INTO start_id;
            END IF;
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, source)
            VALUES (NEW.tenant_id, 'human-output', NEW.id, start_id, src);
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'medlog: cannot log job % (%): %', NEW.id, new_status, SQLERRM;
    END;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

