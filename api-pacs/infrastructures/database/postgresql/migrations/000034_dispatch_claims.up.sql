-- The claim of an execution that is about to be sent to study-service.
--
-- One row per execution of a study-wide run (run, candidate, model), written
-- under the study's lock just before the execution is sent, so that of the
-- paths that may send it (the retrieval worker, the recovery of an execution
-- that was never sent) and a viewer run of the same model, one runs. A claim
-- is completed when the execution was sent (dispatched_at), removed when the
-- sending failed, and may be taken over once it is older than the claim
-- lifetime (a process that stopped between the claim and the sending).
--
-- stage: 'final' on a complete exam; 'early' on an exam that is not complete
-- yet, for a model that needs only some series (model facts,
-- input_requirements.minimum_series). An early claim records what the model
-- ran on, counts only: complete_series of announced_series, and the minimum.
-- One early execution at most per candidate and model.
--
-- A new table: no existing table changes, so a build that does not know it
-- keeps reading the others. Written only with EXAM_COMPLETE_GATE_ENABLED on.
--
-- Deploy: migrate, then start the new build:
--   cd api-pacs && make migrate-version          # expect 33
--   STEPS=1 make migrate-up                      # 34
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TABLE IF NOT EXISTS ingestion_dispatch_claims (
    tenant_id          text        NOT NULL,
    study_instance_uid text        NOT NULL,
    processing_run_id  text        NOT NULL,
    candidate_id       text        NOT NULL,
    model_name         text        NOT NULL,
    stage              text        NOT NULL DEFAULT 'final' CHECK (stage IN ('early', 'final')),
    claimed_at         timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    dispatched_at      timestamptz,
    complete_series    integer,
    announced_series   integer,
    minimum_series     integer,
    PRIMARY KEY (processing_run_id, candidate_id, model_name)
);
CREATE UNIQUE INDEX IF NOT EXISTS ingestion_dispatch_claims_one_early
    ON ingestion_dispatch_claims (tenant_id, candidate_id, model_name)
    WHERE stage = 'early';
CREATE INDEX IF NOT EXISTS ingestion_dispatch_claims_study
    ON ingestion_dispatch_claims (tenant_id, study_instance_uid, model_name);
COMMIT;
