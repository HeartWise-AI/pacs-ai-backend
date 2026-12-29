-- Runs of a model on an exam that is not wholly stored yet (model facts,
-- input_requirements.partial_exam). Written and read only with
-- PARTIAL_EXAM_ENABLED on (and EXAM_COMPLETE_GATE_ENABLED on): a build
-- without the switch never touches these tables.
--
-- ingestion_partial_exam_runs: one row per run that was started on a partial
-- exam, whatever started it.
--   origin: 'early' (the model's minimum was met), 'timeout' (no new series
--           for the time the facts give), 'viewer' (a user asked).
--   state:  'claimed'  about to be sent; one that stays so past the claim
--                      lifetime was never sent (the process stopped);
--           'sent'     study-service has the job;
--           'deferred' study-service did not start the model (too few views);
--           'failed'   the run could not be sent.
--   complete_series of announced_series of the model's modality were wholly
--   stored, minimum_series is what the rule asked: counts only.
-- The dispatch itself is claimed in ingestion_dispatch_claims as any other.
--
-- ingestion_partial_exam_progress: since when the number of wholly stored
-- series of a candidate's exam has not changed (the timeout of the rule is
-- measured from it, on the database's clock).
--
-- New tables only: no existing table changes.
--
-- Deploy: migrate, then start the new build:
--   cd api-pacs && make migrate-version          # expect 34
--   STEPS=1 make migrate-up                      # 35
BEGIN;
SET LOCAL lock_timeout = '5s';
CREATE TABLE IF NOT EXISTS ingestion_partial_exam_runs (
    tenant_id          text        NOT NULL,
    study_instance_uid text        NOT NULL,
    processing_run_id  text        NOT NULL,
    candidate_id       text        NOT NULL,
    model_name         text        NOT NULL,
    origin             text        NOT NULL CHECK (origin IN ('early', 'timeout', 'viewer')),
    state              text        NOT NULL CHECK (state IN ('claimed', 'sent', 'deferred', 'failed')),
    complete_series    integer     NOT NULL,
    announced_series   integer     NOT NULL,
    minimum_series     integer     NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (processing_run_id, candidate_id, model_name)
);
CREATE INDEX IF NOT EXISTS ingestion_partial_exam_runs_candidate
    ON ingestion_partial_exam_runs (tenant_id, candidate_id, model_name);
CREATE INDEX IF NOT EXISTS ingestion_partial_exam_runs_study
    ON ingestion_partial_exam_runs (tenant_id, study_instance_uid);
CREATE TABLE IF NOT EXISTS ingestion_partial_exam_progress (
    tenant_id       text        NOT NULL,
    candidate_id    text        NOT NULL,
    model_name      text        NOT NULL,
    complete_series integer     NOT NULL,
    changed_at      timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (candidate_id, model_name)
);
COMMIT;
