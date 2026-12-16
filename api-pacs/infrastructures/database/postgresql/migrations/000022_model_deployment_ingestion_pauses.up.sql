-- The pause and snapshot share a transaction timestamp. The ingestion_jobs
-- update trigger changes updated_at on later writes, including stop/start edits.
CREATE TABLE model_deployment_ingestion_pauses (
    operation_id text PRIMARY KEY,
    snapshot jsonb NOT NULL,
    paused_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
