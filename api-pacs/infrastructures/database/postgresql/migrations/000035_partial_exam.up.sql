-- Models that run on an exam that is not wholly stored yet (model facts,
-- input_requirements.partial_exam; service/partial_exam.go).
--
-- 1. exam_coverage on an execution: what the run was sent, written by
--    api-pacs before the run is sent, with PARTIAL_EXAM_ENABLED on:
--      {"kind": "whole" | "partial", "series_read": n, "series_announced": m,
--       "reason": "..."}
--    A result is final only if its execution says "whole". An execution
--    created with the switch on is born {"kind": "partial", "reason":
--    "unknown"} and takes its coverage once, when it is sent: one that never
--    took it stays provisional. NULL: created with the switch off (and every
--    execution of before): final, as it always was.
-- 2. A run on a partial exam is a run of its own (id partial-exam-<id>, one
--    model). Its exam may have its study-wide run open, so like a viewer run
--    and the retry of a skipped study (migration 000030) it does not count as
--    the exam's one open run.
-- 3. ingestion_partial_exam_progress: since when the number of wholly stored
--    series of a candidate's exam has not changed (the timeout of the rule
--    is measured from it, on the database's clock).
-- 4. ingestion_partial_exam_rules: the partial_exam block of a model's
--    facts as last read from its container (no patient data), so that the
--    rule is known while the container sleeps and after a restart.
--
-- With the switch off nothing writes the column or the tables and no run has
-- such an id: every reader and the index behave as before.
--
-- Deploy: as migration 000033 (an older build reads executions with
-- SELECT * into a struct without the new column and fails on it):
--   docker compose stop api-pacs
--   cd api-pacs && make migrate-version          # expect 34
--   STEPS=1 make migrate-up                      # 35
--   docker compose up -d api-pacs                # the new build
--
-- Every step can be run again: a run that stopped half-way is retried from
-- version 34 (make migrate-force STEPS=34, then migrate-up).
BEGIN;
SET LOCAL lock_timeout = '5s';
-- No default: PostgreSQL adds the column without rewriting the table.
ALTER TABLE ingestion_processing_jobs
    ADD COLUMN IF NOT EXISTS exam_coverage JSONB;
ALTER TABLE ingestion_processing_jobs
    DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_exam_coverage;
-- Added without reading the table, validated on its own below.
ALTER TABLE ingestion_processing_jobs
    ADD CONSTRAINT ck_ingestion_processing_jobs_exam_coverage
        CHECK (exam_coverage IS NULL
               OR (jsonb_typeof(exam_coverage) = 'object'
                   AND exam_coverage->>'kind' IN ('whole', 'partial')
                   AND exam_coverage->>'reason' ~ '^[a-z][a-z_]{0,31}$')) NOT VALID;
COMMIT;
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_jobs
    VALIDATE CONSTRAINT ck_ingestion_processing_jobs_exam_coverage;
COMMIT;

-- The one-open-run index, as migration 000030 builds it: writes to the runs
-- wait for one scan of the table, never for more than 2 s. (This file runs
-- as one statement, in which CONCURRENTLY is not allowed.)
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
    WHERE phase <> 'TERMINAL' AND run_trigger <> 'VIEWER_REQUEST'
      AND id NOT LIKE 'skip-retry-%' AND id NOT LIKE 'partial-exam-%';
COMMIT;
-- The swap blocks reads too, for two changes of the catalog.
BEGIN;
SET LOCAL lock_timeout = '5s';
LOCK TABLE ingestion_processing_runs IN ACCESS EXCLUSIVE MODE;
DROP INDEX IF EXISTS uq_inference_ingestion_processing_runs_active_study;
ALTER INDEX uq_ingestion_processing_runs_active_study_new
    RENAME TO uq_inference_ingestion_processing_runs_active_study;
COMMIT;

BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TABLE IF NOT EXISTS ingestion_partial_exam_progress (
    tenant_id       text        NOT NULL,
    candidate_id    text        NOT NULL,
    model_name      text        NOT NULL,
    complete_series integer     NOT NULL,
    changed_at      timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (candidate_id, model_name)
);
-- The clocks of candidates closed long ago are removed by age, a few at a time.
CREATE INDEX IF NOT EXISTS ingestion_partial_exam_progress_changed_at
    ON ingestion_partial_exam_progress (changed_at);
CREATE TABLE IF NOT EXISTS ingestion_partial_exam_rules (
    container_id  text        NOT NULL PRIMARY KEY,
    model_version text        NOT NULL,
    rule          jsonb       NOT NULL,
    read_at       timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
COMMIT;
