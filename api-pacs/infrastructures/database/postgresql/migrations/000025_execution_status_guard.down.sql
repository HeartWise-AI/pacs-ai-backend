-- The repaired rows keep their repaired state.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_ingestion_processing_runs_unfinished;
ALTER TABLE ingestion_processing_jobs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_terminal_completed_at;
DROP TRIGGER IF EXISTS trigger_guard_ingestion_processing_job_status ON ingestion_processing_jobs;
DROP FUNCTION IF EXISTS func_guard_ingestion_processing_job_status();
COMMIT;
