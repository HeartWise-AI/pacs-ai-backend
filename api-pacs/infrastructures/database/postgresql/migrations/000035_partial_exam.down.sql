-- Set PARTIAL_EXAM_ENABLED=false before, or the build fails on the tables.
-- The record of which results were based on a partial exam is lost.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS ingestion_partial_exam_progress;
DROP TABLE IF EXISTS ingestion_partial_exam_runs;
COMMIT;
