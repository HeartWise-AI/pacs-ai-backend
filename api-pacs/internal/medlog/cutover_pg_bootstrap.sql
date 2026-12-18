-- Minimal stubs so A7.4 cutover migrations apply on an empty disposable Postgres.
-- Not used in production. Synthetic only.
--
-- The disposable marker table proves this database was provisioned only for
-- destructive cutover_pg tests. Production / unmarked databases must never
-- contain this table.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE IF NOT EXISTS cutover_pg_disposable_marker (
    marker text PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO cutover_pg_disposable_marker (marker)
VALUES ('MEDLOG_CUTOVER_PG_DISPOSABLE')
ON CONFLICT (marker) DO NOTHING;

CREATE TABLE IF NOT EXISTS ingestion_candidates (
    id varchar(50) PRIMARY KEY,
    study_instance_uid text
);

CREATE TABLE IF NOT EXISTS ingestion_processing_runs (
    id varchar(50) PRIMARY KEY,
    requested_by_user_id text,
    run_trigger text
);

CREATE TABLE IF NOT EXISTS ingestion_processing_jobs (
    id varchar(50) PRIMARY KEY,
    candidate_id varchar(50),
    tenant_id varchar(50),
    model_name text,
    model_version text,
    modality text,
    status text,
    processing_run_id varchar(50),
    study_service_job_id text,
    skip_reason_code text
);
