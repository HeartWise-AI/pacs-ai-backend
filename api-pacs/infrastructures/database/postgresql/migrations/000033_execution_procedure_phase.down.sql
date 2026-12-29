-- The executions of another phase than the diagnostic one would read as
-- diagnostic without the column: they stay in the table, and the build that
-- goes with this schema must not be given the viewer's declared runs
-- (phases.enabled off) before it is started.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_jobs DROP COLUMN IF EXISTS procedure_phase;
COMMIT;
