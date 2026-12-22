-- One status vocabulary for runs. The outcome of a run is derived in one place,
-- AggregateInferenceIngestionProcessingRun (api-pacs), and stored on the run.
-- The candidate's legacy processing_status stops counting executions by itself
-- and is read from the stored phase and outcome.
--
-- Safe on a live table: each step is its own short transaction that gives up
-- after waiting 5 s for a lock, the scan of the runs (VALIDATE) does not block
-- reads or writes, and no transaction takes a stronger table lock than its first
-- one. Every step can be repeated: after a timeout, force version 29 and run it
-- again.

-- 1. A finished run has an outcome and an unfinished one has none. New writes are
--    held to it before the old rows are repaired, so that none slips in between.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_runs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_runs_terminal_outcome;
ALTER TABLE ingestion_processing_runs
    ADD CONSTRAINT ck_ingestion_processing_runs_terminal_outcome
    CHECK ((phase = 'TERMINAL') = (outcome IS NOT NULL)) NOT VALID;
COMMIT;

-- 2. Runs whose stored outcome is not the one the aggregate gives for their
--    executions. This is the last time SQL applies its rules
--    (aggregateProcessingRunOutcome, in the same order). A stored CANCELLED is
--    kept: that a whole run was cancelled is not always visible in its
--    executions. Runs that still hold an unfinished execution are left alone,
--    and so is the outcome of a run whose executions are gone: they were deleted
--    with their candidate after the run had ended.
BEGIN;
SET LOCAL lock_timeout = '5s';
UPDATE ingestion_processing_runs
SET outcome = NULL, version = version + 1
WHERE phase <> 'TERMINAL' AND outcome IS NOT NULL;
COMMIT;
BEGIN;
SET LOCAL lock_timeout = '5s';

WITH counts AS (
    SELECT processing_run_id AS run_id,
        COUNT(*) AS expected,
        COUNT(*) FILTER (WHERE status = 'completed') AS completed,
        COUNT(*) FILTER (WHERE status = 'failed') AS failed,
        COUNT(*) FILTER (WHERE status = 'skipped') AS skipped,
        COUNT(*) FILTER (WHERE status = 'cancelled') AS cancelled
    FROM ingestion_processing_jobs
    WHERE processing_run_id IS NOT NULL
    GROUP BY processing_run_id
), derived AS (
    SELECT runs.id, runs.version, (CASE
        -- An empty run is closed without a result (InferenceProcessingRunExpiry.go).
        WHEN counts.run_id IS NULL THEN 'NO_RESULT'
        WHEN runs.cancelled_at IS NOT NULL AND counts.cancelled > 0 AND counts.completed = 0 THEN 'CANCELLED'
        WHEN counts.completed = counts.expected THEN 'SUCCESS'
        WHEN counts.completed > 0 AND counts.failed + counts.cancelled > 0 THEN 'PARTIAL_SUCCESS'
        WHEN counts.completed > 0 AND counts.skipped > 0 THEN 'SUCCESS_WITH_SKIPS'
        WHEN counts.skipped = counts.expected THEN 'NO_RESULT'
        ELSE 'FAILED'
    END)::inference_ingestion_processing_run_outcome AS outcome
    FROM ingestion_processing_runs runs
    LEFT JOIN counts ON counts.run_id = runs.id
    WHERE runs.phase = 'TERMINAL'
      AND (runs.outcome IS NULL
           OR (runs.outcome <> 'CANCELLED'
               AND counts.expected = counts.completed + counts.failed + counts.skipped + counts.cancelled))
)
UPDATE ingestion_processing_runs runs
SET outcome = derived.outcome, version = runs.version + 1
FROM derived
WHERE runs.id = derived.id
  AND runs.version = derived.version
  AND runs.outcome IS DISTINCT FROM derived.outcome;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_runs
    VALIDATE CONSTRAINT ck_ingestion_processing_runs_terminal_outcome;
COMMIT;

-- 3. The rollup. After the repair, whose rows it need not follow one by one.
BEGIN;
SET LOCAL lock_timeout = '5s';

-- The only translation of a run's stored state into the legacy status, whose
-- enum has no value for skipped or cancelled. Readers that must tell them apart
-- read the outcome of the run.
CREATE OR REPLACE FUNCTION func_candidate_status_from_run(
    p_phase inference_ingestion_processing_run_phase,
    p_outcome inference_ingestion_processing_run_outcome
) RETURNS inference_ingestion_candidate_processing_status AS $$
    SELECT (CASE
        WHEN p_phase = 'QUEUED' THEN 'queued'
        WHEN p_phase = 'PROCESSING' THEN 'running'
        WHEN p_outcome IN ('SUCCESS', 'SUCCESS_WITH_SKIPS', 'NO_RESULT') THEN 'completed'
        WHEN p_outcome = 'PARTIAL_SUCCESS' THEN 'partial'
        WHEN p_phase IS NOT NULL THEN 'failed'
    END)::inference_ingestion_candidate_processing_status;
$$ LANGUAGE sql IMMUTABLE;

-- The candidate's status is that of its latest run: the highest run number among
-- the runs that hold an execution of the candidate.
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

CREATE OR REPLACE FUNCTION trigger_refresh_candidate_rollup_from_run() RETURNS trigger AS $$
BEGIN
    PERFORM func_refresh_inference_ingestion_candidate_processing_rollup(candidates.candidate_id)
    FROM (
        SELECT DISTINCT candidate_id FROM ingestion_processing_jobs
        WHERE processing_run_id = NEW.id
        ORDER BY candidate_id
    ) candidates;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

-- The execution trigger (000003) stays for what the run's trigger does not see: an
-- execution that is added, deleted, moved to another run or has none. The new
-- status of an execution changes the candidate through its run, which is written
-- in the same transaction. Refreshed from both, one candidate was locked before
-- the others of its run, out of order, and two transactions could deadlock.
CREATE OR REPLACE FUNCTION trigger_refresh_inference_ingestion_candidate_processing_rollup()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.processing_run_id IS NOT NULL
        AND NEW.processing_run_id IS NOT DISTINCT FROM OLD.processing_run_id
        AND NEW.candidate_id = OLD.candidate_id THEN
        RETURN NEW;
    END IF;
    PERFORM func_refresh_inference_ingestion_candidate_processing_rollup(COALESCE(NEW.candidate_id, OLD.candidate_id));
    RETURN COALESCE(NEW, OLD);
END;
$$ language 'plpgsql';

DROP TRIGGER IF EXISTS trigger_refresh_candidate_rollup_from_run ON ingestion_processing_runs;
CREATE TRIGGER trigger_refresh_candidate_rollup_from_run
    AFTER UPDATE OF phase, outcome ON ingestion_processing_runs
    FOR EACH ROW
    WHEN (OLD.phase IS DISTINCT FROM NEW.phase OR OLD.outcome IS DISTINCT FROM NEW.outcome)
    EXECUTE FUNCTION trigger_refresh_candidate_rollup_from_run();
COMMIT;

-- 4. Candidates whose status is not that of their latest run, and only those.
--    They are looked for without a lock. Then a tenth of them at a time is
--    locked, in the order the trigger uses, and their runs are read again: a run
--    that ended meanwhile counts. Only events of those candidates wait.
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TEMP TABLE stale_candidates AS
SELECT candidates.id, NTILE(10) OVER (ORDER BY candidates.id) AS tenth
FROM ingestion_candidates candidates
CROSS JOIN LATERAL (
    SELECT runs.phase, runs.outcome
    FROM ingestion_processing_runs runs
    WHERE runs.tenant_id = candidates.tenant_id
      AND runs.study_instance_uid = candidates.study_instance_uid
      AND EXISTS (
          SELECT 1 FROM ingestion_processing_jobs jobs
          WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = candidates.id)
    ORDER BY runs.run_number DESC
    LIMIT 1
) latest
WHERE candidates.processing_status IS DISTINCT FROM func_candidate_status_from_run(latest.phase, latest.outcome);
ANALYZE stale_candidates;
CREATE FUNCTION pg_temp.refresh_stale_candidates(p_tenth integer) RETURNS void AS $$
BEGIN
    PERFORM candidates.id FROM ingestion_candidates candidates
    JOIN stale_candidates stale USING (id)
    WHERE stale.tenth = p_tenth
    ORDER BY candidates.id
    FOR NO KEY UPDATE OF candidates;
    UPDATE ingestion_candidates candidates
    SET processing_status = latest.status, processing_status_at = CURRENT_TIMESTAMP
    FROM stale_candidates stale
    JOIN ingestion_candidates own ON own.id = stale.id
    CROSS JOIN LATERAL (
        SELECT func_candidate_status_from_run(runs.phase, runs.outcome) AS status
        FROM ingestion_processing_runs runs
        WHERE runs.tenant_id = own.tenant_id
          AND runs.study_instance_uid = own.study_instance_uid
          AND EXISTS (
              SELECT 1 FROM ingestion_processing_jobs jobs
              WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = own.id)
        ORDER BY runs.run_number DESC
        LIMIT 1
    ) latest
    WHERE candidates.id = stale.id AND stale.tenth = p_tenth
      AND candidates.processing_status IS DISTINCT FROM latest.status;
END;
$$ LANGUAGE plpgsql SET lock_timeout = '5s';
COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(1); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(2); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(3); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(4); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(5); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(6); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(7); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(8); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(9); COMMIT;
BEGIN; SELECT pg_temp.refresh_stale_candidates(10); COMMIT;
BEGIN;
DROP FUNCTION pg_temp.refresh_stale_candidates(integer);
DROP TABLE stale_candidates;
COMMIT;

-- 5. A skipped study that study-service runs again by itself gets a run of its
--    own (id skip-retry-<hash>, entity.SkipRetryRunID), because the skipped
--    execution is final. It holds one model, and its study may have another
--    study-wide run open, or several retries, so like a viewer run it does not
--    count as the study's one open run. The build holds back writes to the runs,
--    not reads, for one scan of the table and never for more than 2 s. (This
--    file runs as one statement, in which CONCURRENTLY is not allowed.)
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS uq_ingestion_processing_runs_active_study_new;
COMMIT;
BEGIN;
SET LOCAL lock_timeout = '5s';
LOCK TABLE ingestion_processing_runs IN SHARE MODE;
SET LOCAL statement_timeout = '2s';
CREATE UNIQUE INDEX uq_ingestion_processing_runs_active_study_new
    ON ingestion_processing_runs (tenant_id, study_instance_uid)
    WHERE phase <> 'TERMINAL' AND run_trigger <> 'VIEWER_REQUEST' AND id NOT LIKE 'skip-retry-%';
COMMIT;
-- The swap blocks reads too, for two changes of the catalog.
BEGIN;
SET LOCAL lock_timeout = '5s';
LOCK TABLE ingestion_processing_runs IN ACCESS EXCLUSIVE MODE;
DROP INDEX IF EXISTS uq_inference_ingestion_processing_runs_active_study;
ALTER INDEX uq_ingestion_processing_runs_active_study_new
    RENAME TO uq_inference_ingestion_processing_runs_active_study;
COMMIT;
