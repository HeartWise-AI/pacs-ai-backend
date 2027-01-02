-- Without the column an execution of another phase than the diagnostic one
-- would read as a diagnostic one in every list, count and export. The column
-- is therefore dropped only when there is none: remove or archive those
-- executions first (and keep phases.enabled off in the viewer).
BEGIN;
SET LOCAL lock_timeout = '5s';
-- Locked before the check: no execution of another phase can be stored
-- between the check and the drop.
LOCK TABLE ingestion_processing_jobs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = current_schema()
          AND table_name = 'ingestion_processing_jobs' AND column_name = 'procedure_phase'
    ) THEN
        IF EXISTS (SELECT 1 FROM ingestion_processing_jobs WHERE procedure_phase <> 'diagnostic') THEN
            RAISE EXCEPTION 'executions of another procedure phase exist: remove them before dropping procedure_phase';
        END IF;
    END IF;
END
$$;
-- The function of migration 000020, which does not read the column.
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
            'run_trigger', r.run_trigger::text,
            'run_origin', (SELECT o.origin FROM ingestion_processing_run_origins o WHERE o.run_id = NEW.processing_run_id)))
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
-- The function of migration 000030, which does not read the column.
CREATE OR REPLACE FUNCTION func_refresh_inference_ingestion_candidate_processing_rollup(p_candidate_id varchar)
RETURNS void AS $$
DECLARE
    candidate_tenant_id varchar(50);
    candidate_study_instance_uid varchar(255);
    next_status inference_ingestion_candidate_processing_status;
BEGIN
    -- Locked before the run is read: of two transactions that end two runs of
    -- one candidate, the second one waits here and then sees both.
    SELECT tenant_id, study_instance_uid
    INTO candidate_tenant_id, candidate_study_instance_uid
    FROM ingestion_candidates WHERE id = p_candidate_id
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT func_candidate_status_from_run(runs.phase, runs.outcome)
    INTO next_status
    FROM ingestion_processing_runs runs
    WHERE runs.tenant_id = candidate_tenant_id
      AND runs.study_instance_uid = candidate_study_instance_uid
      AND EXISTS (
          SELECT 1 FROM ingestion_processing_jobs jobs
          WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = p_candidate_id)
    ORDER BY runs.run_number DESC
    LIMIT 1;

    IF NOT FOUND THEN
        -- Executions written before runs existed have no stored outcome.
        SELECT (CASE
            WHEN COUNT(*) = 0 THEN NULL
            WHEN COUNT(*) FILTER (WHERE status = 'running') > 0 THEN 'running'
            WHEN COUNT(*) FILTER (WHERE status IN ('pending', 'queued')) > 0 THEN 'queued'
            WHEN COUNT(*) FILTER (WHERE status IN ('failed', 'cancelled')) = 0 THEN 'completed'
            WHEN COUNT(*) FILTER (WHERE status = 'completed') > 0 THEN 'partial'
            ELSE 'failed'
        END)::inference_ingestion_candidate_processing_status
        INTO next_status
        FROM ingestion_processing_jobs
        WHERE candidate_id = p_candidate_id AND processing_run_id IS NULL;
    END IF;

    UPDATE ingestion_candidates
    SET processing_status = next_status,
        processing_status_at = CASE WHEN next_status IS NULL THEN NULL ELSE CURRENT_TIMESTAMP END
    WHERE id = p_candidate_id
      AND (processing_status IS DISTINCT FROM next_status
           OR (processing_status_at IS NULL) <> (next_status IS NULL));
END;
$$ LANGUAGE plpgsql;
ALTER TABLE ingestion_processing_jobs DROP COLUMN IF EXISTS procedure_phase;
COMMIT;
