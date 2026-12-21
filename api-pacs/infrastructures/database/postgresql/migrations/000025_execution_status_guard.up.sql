-- The status of a model execution (ingestion_processing_jobs) is final once it
-- is completed, failed, skipped or cancelled, and a final execution has a
-- completion time. api-pacs writes it through one transition function; this is
-- the database side of the same rule.
--
-- Safe on a live table: each step is its own short transaction, the two ALTER
-- steps give up after 5 s instead of queueing in front of the writers, and the
-- scan of the table (VALIDATE) does not block reads or writes. Every step can
-- be repeated: after a lock timeout, force version 24 and run it again.

-- 1. Completion times that earlier releases did not write (a dispatch that
--    failed). The last write to such a row is the one that ended it.
BEGIN;
UPDATE ingestion_processing_jobs
SET completed_at = updated_at
WHERE status IN ('completed', 'failed', 'skipped', 'cancelled') AND completed_at IS NULL;
COMMIT;

-- 2. The guard. Keep the pairs equal to CanTransitionTo in
--    module/inference/domain/entity/InferenceIngestionProcessingJob.go;
--    TestExecutionStatusGuardMatchesTheTransitionTable compares them.
BEGIN;
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION func_guard_ingestion_processing_job_status() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.status = OLD.status THEN
            RETURN NEW;
        END IF;
        IF NOT (
            (OLD.status = 'pending' AND NEW.status IN ('queued', 'completed', 'failed', 'skipped', 'cancelled'))
            OR (OLD.status = 'queued' AND NEW.status IN ('running', 'completed', 'failed', 'skipped', 'cancelled'))
            OR (OLD.status = 'running' AND NEW.status IN ('completed', 'failed', 'skipped', 'cancelled'))
        ) THEN
            RAISE EXCEPTION 'execution % cannot go from % to %', OLD.id, OLD.status, NEW.status
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    -- A writer that ends an execution without saying when (the release before
    -- this one) ends it now; a row inserted already finished ended when it was
    -- last written. Erasing the time later is refused by the CHECK.
    IF NEW.status IN ('completed', 'failed', 'skipped', 'cancelled') AND NEW.completed_at IS NULL THEN
        NEW.completed_at = CASE WHEN TG_OP = 'INSERT' THEN NEW.updated_at ELSE CURRENT_TIMESTAMP END;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_guard_ingestion_processing_job_status ON ingestion_processing_jobs;
CREATE TRIGGER trigger_guard_ingestion_processing_job_status
    BEFORE INSERT OR UPDATE OF status ON ingestion_processing_jobs
    FOR EACH ROW
    EXECUTE FUNCTION func_guard_ingestion_processing_job_status();

ALTER TABLE ingestion_processing_jobs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_terminal_completed_at;
ALTER TABLE ingestion_processing_jobs
    ADD CONSTRAINT ck_ingestion_processing_jobs_terminal_completed_at
    CHECK (completed_at IS NOT NULL OR status NOT IN ('completed', 'failed', 'skipped', 'cancelled'))
    NOT VALID;
COMMIT;

-- 3. The rows the old race left behind: a finished run holding an execution
--    that was set back to queued after its result had arrived. When the
--    outcome says how every execution of the run ended, the execution gets
--    that status back.
BEGIN;
UPDATE ingestion_processing_jobs
SET completed_at = updated_at
WHERE status IN ('completed', 'failed', 'skipped', 'cancelled') AND completed_at IS NULL;

UPDATE ingestion_processing_jobs jobs
SET status = CASE runs.outcome
        WHEN 'SUCCESS' THEN 'completed'::inference_ingestion_processing_job_status
        ELSE 'skipped'::inference_ingestion_processing_job_status
    END,
    completed_at = COALESCE(jobs.completed_at, runs.completed_at, jobs.updated_at)
FROM ingestion_processing_runs runs
WHERE runs.id = jobs.processing_run_id
  AND runs.phase = 'TERMINAL'
  AND runs.outcome IN ('SUCCESS', 'NO_RESULT')
  AND jobs.status IN ('pending', 'queued', 'running');

--    Any other outcome does not say it. The run is opened again, so the
--    reconciliation worker reads the job's state from study-service (or closes
--    the execution when the job is gone). Only one study-wide run per study
--    may be open: when a later or open one exists, the execution is failed
--    instead.
UPDATE ingestion_processing_runs runs
SET phase = CASE WHEN EXISTS (
            SELECT 1 FROM ingestion_processing_jobs running
            WHERE running.processing_run_id = runs.id AND running.status = 'running'
        ) THEN 'PROCESSING'::inference_ingestion_processing_run_phase
        ELSE 'QUEUED'::inference_ingestion_processing_run_phase END,
    outcome = NULL, completed_at = NULL, version = runs.version + 1
WHERE runs.phase = 'TERMINAL'
  AND EXISTS (
      SELECT 1 FROM ingestion_processing_jobs jobs
      WHERE jobs.processing_run_id = runs.id AND jobs.status IN ('pending', 'queued', 'running'))
  AND (runs.run_trigger = 'VIEWER_REQUEST' OR NOT EXISTS (
      SELECT 1 FROM ingestion_processing_runs other
      WHERE other.tenant_id = runs.tenant_id
        AND other.study_instance_uid = runs.study_instance_uid
        AND other.run_trigger <> 'VIEWER_REQUEST'
        AND other.id <> runs.id
        AND (other.run_number > runs.run_number OR other.phase <> 'TERMINAL')));

UPDATE ingestion_processing_jobs jobs
SET status = 'failed',
    error_message = 'The state of this execution was lost and a later run of the study replaced it',
    completed_at = COALESCE(jobs.completed_at, runs.completed_at, jobs.updated_at)
FROM ingestion_processing_runs runs
WHERE runs.id = jobs.processing_run_id
  AND runs.phase = 'TERMINAL'
  AND jobs.status IN ('pending', 'queued', 'running');

UPDATE ingestion_processing_runs runs
SET outcome = 'PARTIAL_SUCCESS', version = runs.version + 1
WHERE runs.phase = 'TERMINAL' AND runs.outcome = 'SUCCESS_WITH_SKIPS'
  AND EXISTS (
      SELECT 1 FROM ingestion_processing_jobs jobs
      WHERE jobs.processing_run_id = runs.id AND jobs.status = 'failed');

--    A run whose executions all failed at dispatch ended without a time.
UPDATE ingestion_processing_runs runs
SET completed_at = COALESCE(
    (SELECT MAX(jobs.completed_at) FROM ingestion_processing_jobs jobs WHERE jobs.processing_run_id = runs.id),
    runs.updated_at)
WHERE runs.phase = 'TERMINAL' AND runs.completed_at IS NULL;
COMMIT;

-- 4. Prove the rule for every existing row.
BEGIN;
ALTER TABLE ingestion_processing_jobs
    VALIDATE CONSTRAINT ck_ingestion_processing_jobs_terminal_completed_at;
COMMIT;

-- 5. The reconciliation and expiry workers look for unfinished runs, a handful
--    among all runs ever made.
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE INDEX IF NOT EXISTS idx_ingestion_processing_runs_unfinished
    ON ingestion_processing_runs (updated_at)
    WHERE phase <> 'TERMINAL';
COMMIT;
