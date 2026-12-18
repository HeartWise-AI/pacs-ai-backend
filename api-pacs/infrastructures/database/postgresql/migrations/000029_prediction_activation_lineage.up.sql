-- A7.3: immutable activation history and per-attempt ingestion bindings.
-- Side tables only: ingestion_processing_jobs and medlog_outbox keep SELECT *
-- compatibility with older binaries during rolling deploys.
-- Idempotent on retained data (CREATE IF NOT EXISTS / CREATE OR REPLACE).

CREATE TABLE IF NOT EXISTS model_deployment_activations (
    activation_id varchar(64) PRIMARY KEY,
    tenant_id varchar(128) NOT NULL,
    registration_id varchar(128) NOT NULL,
    activation_seq bigint NOT NULL CHECK (activation_seq > 0),
    operation_id varchar(128) NOT NULL DEFAULT '',
    generation bigint NOT NULL DEFAULT 0,
    catalog_version_id varchar(128) NOT NULL DEFAULT '',
    image_digest varchar(256) NOT NULL DEFAULT '',
    image_reference text NOT NULL DEFAULT '',
    local_image_id varchar(256) NOT NULL DEFAULT '',
    container_id varchar(128) NOT NULL DEFAULT '',
    model_name varchar(256) NOT NULL DEFAULT '',
    model_version varchar(128) NOT NULL DEFAULT '',
    restored_from_activation_id varchar(64) NOT NULL DEFAULT '',
    activated_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS model_deployment_activations_registration_seq_idx
    ON model_deployment_activations (tenant_id, registration_id, activation_seq);

CREATE INDEX IF NOT EXISTS model_deployment_activations_tenant_registration_idx
    ON model_deployment_activations (tenant_id, registration_id, activated_at DESC);

-- Atomic attempt counters (avoids racy MAX(attempt)+1 allocation).
CREATE TABLE IF NOT EXISTS ingestion_processing_job_attempt_counters (
    job_id varchar(50) PRIMARY KEY REFERENCES ingestion_processing_jobs (id) ON DELETE CASCADE,
    last_attempt integer NOT NULL DEFAULT 0 CHECK (last_attempt >= 0)
);

-- Monotonic pointer to the latest bound attempt for a job. Terminal MedLog
-- attribution uses exact attempt_id = job_id || ':' || study_service_job_id,
-- never this pointer.
CREATE TABLE IF NOT EXISTS ingestion_processing_job_active_attempts (
    job_id varchar(50) PRIMARY KEY REFERENCES ingestion_processing_jobs (id) ON DELETE CASCADE,
    attempt integer NOT NULL CHECK (attempt > 0),
    -- job_id (varchar(50)) || ':' || study_service_job_id (varchar(50))
    attempt_id text NOT NULL,
    bound_at timestamptz NOT NULL DEFAULT now()
);

-- Append-only per-attempt binding for ingestion jobs. Retries keep prior rows.
CREATE TABLE IF NOT EXISTS ingestion_processing_job_activations (
    job_id varchar(50) NOT NULL REFERENCES ingestion_processing_jobs (id) ON DELETE CASCADE,
    attempt integer NOT NULL CHECK (attempt > 0),
    -- job_id (varchar(50)) || ':' || study_service_job_id (varchar(50))
    attempt_id text NOT NULL,
    tenant_id varchar(128) NOT NULL,
    activation_id varchar(64) NOT NULL DEFAULT '',
    activation_seq bigint NOT NULL DEFAULT 0,
    registration_id varchar(128) NOT NULL DEFAULT '',
    container_id varchar(128) NOT NULL DEFAULT '',
    image_digest varchar(256) NOT NULL DEFAULT '',
    model_version varchar(128) NOT NULL DEFAULT '',
    catalog_version_id varchar(128) NOT NULL DEFAULT '',
    operation_id varchar(128) NOT NULL DEFAULT '',
    generation bigint NOT NULL DEFAULT 0,
    provenance varchar(32) NOT NULL DEFAULT 'unknown'
        CHECK (provenance IN ('trusted', 'unknown')),
    bound_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, attempt),
    UNIQUE (attempt_id)
);

CREATE INDEX IF NOT EXISTS ingestion_processing_job_activations_tenant_activation_idx
    ON ingestion_processing_job_activations (tenant_id, activation_id)
    WHERE activation_id <> '';

-- Widen attempt_id if an earlier 000029 draft created varchar(64).
ALTER TABLE ingestion_processing_job_active_attempts
    ALTER COLUMN attempt_id TYPE text;
ALTER TABLE ingestion_processing_job_activations
    ALTER COLUMN attempt_id TYPE text;

-- Rebuild the job trigger so terminal human-output events attribute by the
-- completing attempt's exact attempt_id (job_id || ':' || study_service_job_id).
-- Missing or empty study_service_job_id yields explicit unknown — never inherit
-- a prior attempt via the active pointer. Start events still fire before
-- dispatch; the durable link is parent_event_id on human-output.
CREATE OR REPLACE FUNCTION medlog_processing_job_events() RETURNS trigger AS $$
DECLARE
    old_status text := CASE WHEN TG_OP = 'UPDATE' THEN OLD.status::text END;
    new_status text := NEW.status::text;
    old_terminal boolean := old_status IN ('completed', 'failed', 'skipped', 'cancelled');
    new_terminal boolean := new_status IN ('completed', 'failed', 'skipped', 'cancelled');
    src jsonb;
    binding jsonb;
    start_id uuid;
    ss_job_id text := NULLIF(BTRIM(COALESCE(NEW.study_service_job_id, '')), '');
BEGIN
    IF TG_OP = 'UPDATE' AND old_status IS NOT DISTINCT FROM new_status THEN
        RETURN NEW;
    END IF;
    BEGIN
        SELECT jsonb_strip_nulls(jsonb_build_object(
            'source', 'ingestion-job',
            'job_id', NEW.id,
            'processing_run_id', NEW.processing_run_id,
            'model_name', NEW.model_name,
            'model_version', NEW.model_version,
            'modality', NEW.modality,
            'status', new_status,
            'skip_reason_code', NEW.skip_reason_code,
            'study_service_job_id', NEW.study_service_job_id,
            'study_instance_uid', c.study_instance_uid,
            'requested_by_user_id', r.requested_by_user_id,
            'run_trigger', r.run_trigger::text,
            'run_origin', (SELECT o.origin FROM ingestion_processing_run_origins o WHERE o.run_id = NEW.processing_run_id)))
          INTO src
          FROM (SELECT 1) AS one
          LEFT JOIN ingestion_candidates c ON c.id = NEW.candidate_id
          LEFT JOIN ingestion_processing_runs r ON r.id = NEW.processing_run_id;

        IF ss_job_id IS NOT NULL THEN
            SELECT jsonb_strip_nulls(jsonb_build_object(
                'x-activation_id', NULLIF(a.activation_id, ''),
                'x-activation_seq', NULLIF(a.activation_seq, 0),
                'x-registration_id', NULLIF(a.registration_id, ''),
                'x-image_digest', NULLIF(a.image_digest, ''),
                'x-operation_id', NULLIF(a.operation_id, ''),
                'x-generation', NULLIF(a.generation, 0),
                'x-catalog_version_id', NULLIF(a.catalog_version_id, ''),
                'x-activation_provenance', a.provenance))
              INTO binding
              FROM ingestion_processing_job_activations a
             WHERE a.attempt_id = NEW.id || ':' || ss_job_id;
        END IF;

        IF binding IS NULL THEN
            binding := '{"x-activation_provenance":"unknown"}'::jsonb;
        END IF;

        IF TG_OP = 'INSERT' OR (old_terminal AND NOT new_terminal) THEN
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
            VALUES (NEW.tenant_id, 'inference-start', NEW.id, src);
        END IF;

        IF new_terminal AND (TG_OP = 'INSERT' OR NOT old_terminal) THEN
            SELECT event_id INTO start_id FROM medlog_outbox
             WHERE run_id = NEW.id AND event_type = 'inference-start'
             ORDER BY seq DESC LIMIT 1;
            IF start_id IS NULL THEN
                INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
                VALUES (NEW.tenant_id, 'inference-start', NEW.id, src || '{"backfilled": true}'::jsonb)
                RETURNING event_id INTO start_id;
            END IF;
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, source)
            VALUES (
                NEW.tenant_id,
                'human-output',
                NEW.id,
                start_id,
                src || jsonb_build_object('local', binding)
            );
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'medlog: cannot log job % (%): %', NEW.id, new_status, SQLERRM;
    END;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
