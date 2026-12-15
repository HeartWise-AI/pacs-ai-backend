DROP TRIGGER IF EXISTS trigger_medlog_processing_job_events ON ingestion_processing_jobs;
DROP FUNCTION IF EXISTS medlog_processing_job_events();
DROP TABLE IF EXISTS medlog_archive_days;
DROP TABLE IF EXISTS medlog_chain;
DROP TABLE IF EXISTS medlog_outbox;
