-- Set PARTIAL_EXAM_ENABLED=false before, and start the older build after.
--
-- Without the column a result made on a partial exam would read as a final
-- one everywhere. The column is therefore dropped only when no completed
-- or open execution says anything but "whole": let the open ones end, and
-- remove or archive the completed ones first. Without the index rule an open run on a partial exam would count as
-- its exam's one open run: wait for those runs to end, or cancel them.
--
-- Every step can be run again.
BEGIN;
SET LOCAL lock_timeout = '5s';
-- Locked before the checks: nothing of the kind can be stored between a
-- check and the change it guards.
LOCK TABLE ingestion_processing_runs IN ACCESS EXCLUSIVE MODE;
LOCK TABLE ingestion_processing_jobs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ingestion_processing_runs
               WHERE phase <> 'TERMINAL' AND id LIKE 'partial-exam-%') THEN
        RAISE EXCEPTION 'runs on a partial exam are open: let them end or cancel them before the downgrade';
    END IF;
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = current_schema()
          AND table_name = 'ingestion_processing_jobs' AND column_name = 'exam_coverage'
    ) THEN
        IF EXISTS (SELECT 1 FROM ingestion_processing_jobs
                   WHERE exam_coverage IS NOT NULL AND exam_coverage->>'kind' IS DISTINCT FROM 'whole'
                     AND status IN ('completed', 'pending', 'queued', 'running')) THEN
            RAISE EXCEPTION 'results made on a partial exam, or runs that are not known to be on the whole exam, exist: let the runs end and remove the results before dropping exam_coverage';
        END IF;
    END IF;
END
$$;
DROP INDEX IF EXISTS uq_ingestion_processing_runs_active_study_new;
SET LOCAL statement_timeout = '2s';
CREATE UNIQUE INDEX uq_ingestion_processing_runs_active_study_new
    ON ingestion_processing_runs (tenant_id, study_instance_uid)
    WHERE phase <> 'TERMINAL' AND run_trigger <> 'VIEWER_REQUEST' AND id NOT LIKE 'skip-retry-%';
DROP INDEX IF EXISTS uq_inference_ingestion_processing_runs_active_study;
ALTER INDEX uq_ingestion_processing_runs_active_study_new
    RENAME TO uq_inference_ingestion_processing_runs_active_study;
ALTER TABLE ingestion_processing_jobs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_exam_coverage;
ALTER TABLE ingestion_processing_jobs DROP COLUMN IF EXISTS exam_coverage;
DROP TABLE IF EXISTS ingestion_partial_exam_progress;
DROP TABLE IF EXISTS ingestion_partial_exam_rules;
COMMIT;
