-- The repaired rows keep their repaired state.

-- The index of 000009 allows one open study-wide run per study: a retry of a
-- skipped study that is open beside another one is closed first. The runs are
-- locked against writes, not reads, from before they are read until the index is
-- there: nothing ends or opens a run in between.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS uq_ingestion_processing_runs_active_study_old;
COMMIT;
BEGIN;
SET LOCAL lock_timeout = '5s';
LOCK TABLE ingestion_processing_runs IN EXCLUSIVE MODE;
SET LOCAL statement_timeout = '2s';
CREATE TEMP TABLE conflicting_skip_retries AS
SELECT retry.id FROM ingestion_processing_runs retry
WHERE retry.id LIKE 'skip-retry-%' AND retry.phase <> 'TERMINAL'
  AND EXISTS (
      SELECT 1 FROM ingestion_processing_runs other
      WHERE other.tenant_id = retry.tenant_id AND other.study_instance_uid = retry.study_instance_uid
        AND other.phase <> 'TERMINAL' AND other.run_trigger <> 'VIEWER_REQUEST'
        AND other.id <> retry.id AND (other.id NOT LIKE 'skip-retry-%' OR other.id < retry.id));
UPDATE ingestion_processing_runs
SET phase = 'TERMINAL', outcome = 'FAILED', completed_at = CURRENT_TIMESTAMP, version = version + 1
WHERE id IN (SELECT id FROM conflicting_skip_retries) AND phase <> 'TERMINAL';
UPDATE ingestion_processing_jobs
SET status = 'failed', completed_at = CURRENT_TIMESTAMP,
    error_message = 'Closed by a database rollback; the result is in study-service'
WHERE processing_run_id IN (SELECT id FROM conflicting_skip_retries)
  AND status IN ('pending', 'queued', 'running');
DROP TABLE conflicting_skip_retries;
CREATE UNIQUE INDEX uq_ingestion_processing_runs_active_study_old
    ON ingestion_processing_runs (tenant_id, study_instance_uid)
    WHERE phase <> 'TERMINAL' AND run_trigger <> 'VIEWER_REQUEST';
COMMIT;
BEGIN;
SET LOCAL lock_timeout = '5s';
LOCK TABLE ingestion_processing_runs IN ACCESS EXCLUSIVE MODE;
DROP INDEX IF EXISTS uq_inference_ingestion_processing_runs_active_study;
ALTER INDEX uq_ingestion_processing_runs_active_study_old
    RENAME TO uq_inference_ingestion_processing_runs_active_study;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_ingestion_processing_jobs_study_service_job;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TRIGGER IF EXISTS trigger_refresh_candidate_rollup_from_run ON ingestion_processing_runs;
DROP FUNCTION IF EXISTS trigger_refresh_candidate_rollup_from_run();
ALTER TABLE ingestion_processing_runs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_runs_terminal_outcome;

-- The execution trigger of 000003.
CREATE OR REPLACE FUNCTION trigger_refresh_inference_ingestion_candidate_processing_rollup()
RETURNS TRIGGER AS $$
BEGIN
    PERFORM func_refresh_inference_ingestion_candidate_processing_rollup(COALESCE(NEW.candidate_id, OLD.candidate_id));
    RETURN COALESCE(NEW, OLD);
END;
$$ language 'plpgsql';

-- The rollup of 000005.
CREATE OR REPLACE FUNCTION func_refresh_inference_ingestion_candidate_processing_rollup(p_candidate_id varchar)
RETURNS void AS $$
DECLARE
    latest_processing_run_id varchar(50);
    total_count integer;
    pending_count integer;
    queued_count integer;
    running_count integer;
    completed_count integer;
    failed_count integer;
    skipped_count integer;
    cancelled_count integer;
    next_status inference_ingestion_candidate_processing_status;
BEGIN
    SELECT runs.id
    INTO latest_processing_run_id
    FROM ingestion_processing_runs runs
    JOIN ingestion_candidates candidates
      ON candidates.tenant_id = runs.tenant_id
     AND candidates.study_instance_uid = runs.study_instance_uid
    WHERE candidates.id = p_candidate_id
    ORDER BY runs.run_number DESC, runs.created_at DESC, runs.id DESC
    LIMIT 1;

    SELECT
        COUNT(*),
        COUNT(*) FILTER (WHERE status = 'pending'),
        COUNT(*) FILTER (WHERE status = 'queued'),
        COUNT(*) FILTER (WHERE status = 'running'),
        COUNT(*) FILTER (WHERE status = 'completed'),
        COUNT(*) FILTER (WHERE status = 'failed'),
        COUNT(*) FILTER (WHERE status = 'skipped'),
        COUNT(*) FILTER (WHERE status = 'cancelled')
    INTO
        total_count,
        pending_count,
        queued_count,
        running_count,
        completed_count,
        failed_count,
        skipped_count,
        cancelled_count
    FROM ingestion_processing_jobs
    WHERE candidate_id = p_candidate_id
      AND (
          processing_run_id = latest_processing_run_id
          OR (latest_processing_run_id IS NULL AND processing_run_id IS NULL)
      );

    IF total_count = 0 THEN
        UPDATE ingestion_candidates
        SET processing_status = NULL,
            processing_status_at = NULL
        WHERE id = p_candidate_id;
        RETURN;
    END IF;

    IF running_count > 0 THEN
        next_status = 'running';
    ELSIF pending_count + queued_count > 0 THEN
        next_status = 'queued';
    ELSIF completed_count > 0 AND failed_count + cancelled_count > 0 THEN
        next_status = 'partial';
    ELSIF completed_count > 0 THEN
        next_status = 'completed';
    ELSIF failed_count + cancelled_count > 0 THEN
        next_status = 'failed';
    ELSIF skipped_count = total_count THEN
        -- The legacy enum has no NO_RESULT state; skipped work is terminal and non-failing.
        next_status = 'completed';
    ELSE
        next_status = 'queued';
    END IF;

    UPDATE ingestion_candidates
    SET processing_status = next_status,
        processing_status_at = CASE
            WHEN processing_status IS DISTINCT FROM next_status OR processing_status_at IS NULL
                THEN CURRENT_TIMESTAMP
            ELSE processing_status_at
        END
    WHERE id = p_candidate_id;
END;
$$ language 'plpgsql';

DROP FUNCTION IF EXISTS func_candidate_status_from_run(
    inference_ingestion_processing_run_phase, inference_ingestion_processing_run_outcome);
COMMIT;
