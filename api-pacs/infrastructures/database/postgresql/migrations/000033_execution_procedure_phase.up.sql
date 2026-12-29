-- The procedure phase of an execution (diagnostic, post_pci, ...).
--
-- A run a user starts from the viewer on series they chose is of the phase
-- they declare. api-pacs dispatches it, so it has an execution here, and
-- study-service's callbacks do not name the phase: the execution records it
-- when it is created. Every reader that means "the model's diagnostic result"
-- (AI Predictions, run history, worklist status, report counts, feedback)
-- keeps to procedure_phase = 'diagnostic'.
--
-- Every existing execution is diagnostic: until now only those had an
-- execution here.
--
-- Deploy: stop api-pacs, migrate, start the new build. An older build reads
-- executions with SELECT * into a struct without this column and fails on it.
--
-- A constant default: PostgreSQL adds the column without rewriting the table.
-- It gives up after 5 s instead of queueing behind a long reader.
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE ingestion_processing_jobs
    ADD COLUMN procedure_phase TEXT NOT NULL DEFAULT 'diagnostic'
    CONSTRAINT ck_ingestion_processing_jobs_procedure_phase
        CHECK (procedure_phase ~ '^[a-z][a-z0-9_]{0,31}$' AND procedure_phase <> 'all');
COMMIT;
