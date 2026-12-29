-- The procedure phase of an execution (diagnostic, post_pci, ...).
--
-- A run a user starts from the viewer on series they chose is of the phase
-- they declare. api-pacs dispatches it, so it has an execution here, and
-- the execution records its phase when it is created (study-service's
-- callbacks name it too, as a cross-check only). Every reader that means "the model's diagnostic result"
-- (AI Predictions, run history, worklist status, report counts, feedback)
-- keeps to procedure_phase = 'diagnostic'.
--
-- Every existing execution is diagnostic: until now only those had an
-- execution here.
--
-- Deploy: stop api-pacs, migrate, start the new build. An older build reads
-- executions with SELECT * into a struct without this column and fails on it
-- (any added column does, whatever its type or position), so the migration
-- cannot be made compatible with a running older build:
--   docker compose stop api-pacs
--   cd api-pacs && make migrate-version          # expect 32
--   STEPS=1 make migrate-up                      # 33
--   docker compose up -d api-pacs                # the new build
-- (POSTGRES_DB_* exported as in docs/deployment-guide.md, "Database
-- migrations".)
--
-- A constant default: PostgreSQL adds the column without rewriting the table.
-- It gives up after 5 s instead of queueing behind a long reader.
-- The check is added without reading the table (NOT VALID still applies to
-- every new row), then validated on its own, under a lock that lets readers
-- and writers through.
--
-- Every step can be run again: a run that stopped half-way is retried from
-- version 32 (make migrate-force STEPS=32, then migrate-up).
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_jobs
    ADD COLUMN IF NOT EXISTS procedure_phase TEXT NOT NULL DEFAULT 'diagnostic';
ALTER TABLE ingestion_processing_jobs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_procedure_phase;
ALTER TABLE ingestion_processing_jobs
    ADD CONSTRAINT ck_ingestion_processing_jobs_procedure_phase
        CHECK (procedure_phase ~ '^[a-z][a-z0-9_]{0,31}$' AND procedure_phase <> 'all') NOT VALID;
COMMIT;
BEGIN;
ALTER TABLE ingestion_processing_jobs
    VALIDATE CONSTRAINT ck_ingestion_processing_jobs_procedure_phase;
COMMIT;

-- The AI usage log names the phase of an execution of another phase: its
-- documents are sealed and never rewritten, so it is said from the start.
BEGIN;
SET LOCAL lock_timeout = '5s';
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
            -- Only of another phase than the diagnostic one: a diagnostic event is as before.
            'procedure_phase', NULLIF(NEW.procedure_phase, 'diagnostic'),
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

-- The status of a candidate is that of its latest diagnostic run: a run of
-- another phase (post-PCI) neither completes nor fails the candidate. The
-- function of migration 000030 with the phase in both places.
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
          WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = p_candidate_id
            AND jobs.procedure_phase = 'diagnostic')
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
        FROM ingestion_processing_jobs jobs
        WHERE jobs.candidate_id = p_candidate_id AND jobs.processing_run_id IS NULL
          AND jobs.procedure_phase = 'diagnostic';
    END IF;

    UPDATE ingestion_candidates
    SET processing_status = next_status,
        processing_status_at = CASE WHEN next_status IS NULL THEN NULL ELSE CURRENT_TIMESTAMP END
    WHERE id = p_candidate_id
      AND (processing_status IS DISTINCT FROM next_status
           OR (processing_status_at IS NULL) <> (next_status IS NULL));
END;
$$ LANGUAGE plpgsql;
COMMIT;
