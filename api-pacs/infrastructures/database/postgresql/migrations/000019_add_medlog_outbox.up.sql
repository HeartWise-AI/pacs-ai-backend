-- MedLog AI usage log (PACS-456). Each model execution writes its events to
-- this outbox in the same transaction that changes the job, through the
-- trigger below, so no code path can run a model without logging it.
-- api-pacs's MedLog worker then pseudonymises each event (HMAC per tenant),
-- links it into the tenant's hash chain and ships it to the Elasticsearch data
-- stream medlog-events-<tenant>. `source` holds the raw facts only until the
-- event is chained; it is cleared then.
CREATE TABLE IF NOT EXISTS medlog_outbox (
    seq bigserial PRIMARY KEY,
    event_id uuid NOT NULL DEFAULT gen_random_uuid(),
    tenant_id varchar(50) NOT NULL CHECK (tenant_id <> ''),
    event_type varchar(32) NOT NULL CHECK (event_type IN (
        'inference-start', 'internal-artifact', 'human-output', 'user-feedback', 'outcome')),
    run_id varchar(128) NOT NULL CHECK (run_id <> ''),
    parent_event_id uuid NULL,
    event_time timestamptz NOT NULL DEFAULT clock_timestamp(),
    source jsonb NULL,
    received_time timestamptz NULL,
    chain_seq bigint NULL,
    prev_hash char(64) NULL,
    hash char(64) NULL,
    document jsonb NULL,
    rejected_at timestamptz NULL,
    shipped_at timestamptz NULL,
    attempts integer NOT NULL DEFAULT 0,
    last_error text NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT medlog_outbox_event_id_key UNIQUE (event_id),
    CONSTRAINT medlog_outbox_tenant_chain_key UNIQUE (tenant_id, chain_seq),
    -- Feedback and outcomes must point at the event they are about.
    CONSTRAINT medlog_outbox_parent_required CHECK (
        event_type NOT IN ('user-feedback', 'outcome') OR parent_event_id IS NOT NULL),
    CONSTRAINT medlog_outbox_parent_fk FOREIGN KEY (parent_event_id)
        REFERENCES medlog_outbox (event_id)
);

CREATE INDEX IF NOT EXISTS medlog_outbox_unchained_idx
    ON medlog_outbox (seq) WHERE hash IS NULL AND rejected_at IS NULL;
CREATE INDEX IF NOT EXISTS medlog_outbox_unshipped_idx
    ON medlog_outbox (seq) WHERE hash IS NOT NULL AND shipped_at IS NULL;
CREATE INDEX IF NOT EXISTS medlog_outbox_run_idx
    ON medlog_outbox (run_id, event_type, seq DESC);
CREATE INDEX IF NOT EXISTS medlog_outbox_received_idx
    ON medlog_outbox (tenant_id, received_time) WHERE hash IS NOT NULL;

-- Head of each tenant's hash chain.
CREATE TABLE IF NOT EXISTS medlog_chain (
    tenant_id varchar(50) PRIMARY KEY,
    last_seq bigint NOT NULL,
    last_hash char(64) NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Daily write-once archive files.
CREATE TABLE IF NOT EXISTS medlog_archive_days (
    tenant_id varchar(50) NOT NULL,
    day date NOT NULL,
    file_name text NOT NULL,
    sha256 char(64) NOT NULL,
    events integer NOT NULL,
    first_chain_seq bigint NULL,
    last_chain_seq bigint NULL,
    last_hash char(64) NULL,
    archived_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, day)
);

-- inference-start when a job is created or retried; human-output when it
-- reaches a terminal status (completed, failed, skipped, cancelled), linked to
-- the run's latest start. A failure here never blocks the job write: it is
-- raised as a warning and shows up as a count mismatch.
CREATE OR REPLACE FUNCTION medlog_processing_job_events() RETURNS trigger AS $$
DECLARE
    old_status text := CASE WHEN TG_OP = 'UPDATE' THEN OLD.status::text END;
    new_status text := NEW.status::text;
    old_terminal boolean := old_status IN ('completed', 'failed', 'skipped', 'cancelled');
    new_terminal boolean := new_status IN ('completed', 'failed', 'skipped', 'cancelled');
    src jsonb;
    start_id uuid;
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
            'run_trigger', r.run_trigger::text))
          INTO src
          FROM (SELECT 1) AS one
          LEFT JOIN ingestion_candidates c ON c.id = NEW.candidate_id
          LEFT JOIN ingestion_processing_runs r ON r.id = NEW.processing_run_id;

        IF TG_OP = 'INSERT' OR (old_terminal AND NOT new_terminal) THEN
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
            VALUES (NEW.tenant_id, 'inference-start', NEW.id, src);
        END IF;

        IF new_terminal AND (TG_OP = 'INSERT' OR NOT old_terminal) THEN
            SELECT event_id INTO start_id FROM medlog_outbox
             WHERE run_id = NEW.id AND event_type = 'inference-start'
             ORDER BY seq DESC LIMIT 1;
            IF start_id IS NULL THEN
                -- A job created before the log existed.
                INSERT INTO medlog_outbox (tenant_id, event_type, run_id, source)
                VALUES (NEW.tenant_id, 'inference-start', NEW.id, src || '{"backfilled": true}'::jsonb)
                RETURNING event_id INTO start_id;
            END IF;
            INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id, source)
            VALUES (NEW.tenant_id, 'human-output', NEW.id, start_id, src);
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'medlog: cannot log job % (%): %', NEW.id, new_status, SQLERRM;
    END;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trigger_medlog_processing_job_events ON ingestion_processing_jobs;
CREATE TRIGGER trigger_medlog_processing_job_events
    AFTER INSERT OR UPDATE OF status ON ingestion_processing_jobs
    FOR EACH ROW
    EXECUTE FUNCTION medlog_processing_job_events();
