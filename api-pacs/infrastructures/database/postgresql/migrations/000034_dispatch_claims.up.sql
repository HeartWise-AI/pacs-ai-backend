-- The claim of an execution that is about to be sent to study-service.
--
-- One row per execution of a study-wide run (run, candidate, model), written
-- under the study's lock just before the execution is sent, so that of the
-- paths that may send it (the retrieval worker, the recovery of an execution
-- that was never sent) and a viewer run of the same model, one runs. A claim
-- is completed when the execution was sent (dispatched_at), removed when the
-- sending failed, and may be taken over once it is older than the claim
-- lifetime (a process that stopped between the claim and the sending). Its
-- times are the database's. claim_token is the mark of the one who took the
-- claim: only its holder completes or removes it.
--
-- A completed claim is never taken over: the execution was sent. Claims of
-- runs that ended long ago are removed as new ones are written.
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
    claimed_at         timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    claim_token        text        NOT NULL,
    dispatched_at      timestamptz,
    PRIMARY KEY (processing_run_id, candidate_id, model_name)
);
-- Read by its key only; the index serves the removal of old claims.
CREATE INDEX IF NOT EXISTS ingestion_dispatch_claims_claimed_at
    ON ingestion_dispatch_claims (claimed_at);
COMMIT;
