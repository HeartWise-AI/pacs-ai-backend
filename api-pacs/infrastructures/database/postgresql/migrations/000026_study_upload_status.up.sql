-- State of a private upload, explicit instead of derived from deleted_at,
-- instance_count and expires_at:
--
--   claimed    recorded, nothing stored
--   receiving  STOW-RS requests are storing instances, or one ended without a
--              trusted count; receiving_until is its timed exit
--   live       instances stored and counted
--   purging    retention is deleting the study from Orthanc
--   closed     ended, see closed_reason; the row stays as a tombstone that
--              keeps the study out of the default tenant's reach
--
-- The transitions are in module/orthanc/domain/entity/StudyUploadStatus.go.
-- One row per upload: uploading a closed study again inserts a new row, so the
-- (tenant_id, study_instance_uid) key goes. api-pacs builds older than this
-- migration cannot claim uploads (their INSERT ... ON CONFLICT needs that key,
-- the request fails and stores nothing): migrate, then start the new build.
--
-- One short transaction: the table has one row per uploaded study, and a
-- half-applied change would let the running build write rows the constraints
-- refuse. It gives up after 5 s instead of queueing behind a long reader.
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE tenant_study_uploads
    ADD COLUMN status varchar(16) NOT NULL DEFAULT 'claimed',
    ADD COLUMN closed_reason varchar(16) NULL,
    ADD COLUMN status_changed_at timestamptz NOT NULL DEFAULT now(),
    -- requests being stored now, and requests ever accepted
    ADD COLUMN open_requests integer NOT NULL DEFAULT 0,
    ADD COLUMN accepted_requests integer NOT NULL DEFAULT 0,
    ADD COLUMN receiving_until timestamptz NULL;

-- Expired rows not purged yet stay live: the next retention pass purges them.
-- Why an old row was closed was only written to the audit log: 'legacy'.
UPDATE tenant_study_uploads SET
    instance_count = GREATEST(instance_count, 0),
    status = CASE
        WHEN deleted_at IS NOT NULL THEN 'closed'
        WHEN instance_count > 0 THEN 'live'
        ELSE 'claimed' END,
    closed_reason = CASE
        WHEN deleted_at IS NULL THEN NULL
        WHEN instance_count <= 0 AND deleted_at < expires_at THEN 'abandoned'
        ELSE 'legacy' END,
    status_changed_at = COALESCE(deleted_at, uploaded_at);

ALTER TABLE tenant_study_uploads
    ADD CONSTRAINT tenant_study_uploads_status_check
        CHECK (status IN ('claimed', 'receiving', 'live', 'purging', 'closed')),
    ADD CONSTRAINT tenant_study_uploads_closed_reason_check
        CHECK (closed_reason IN ('abandoned', 'deleted', 'kept', 'missing', 'promoted', 'legacy')),
    ADD CONSTRAINT tenant_study_uploads_closed_check
        CHECK ((status = 'closed') = (closed_reason IS NOT NULL) AND (status = 'closed') = (deleted_at IS NOT NULL)),
    ADD CONSTRAINT tenant_study_uploads_count_check
        CHECK (instance_count >= 0 AND (status <> 'live' OR instance_count > 0) AND (status <> 'claimed' OR instance_count = 0)),
    ADD CONSTRAINT tenant_study_uploads_receiving_check
        CHECK (open_requests >= 0 AND (status = 'receiving' OR open_requests = 0) AND (status <> 'receiving' OR receiving_until IS NOT NULL)),
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_tenant_study_key;

-- Every upload of a study, closed ones included (who may read it).
CREATE INDEX tenant_study_uploads_study_idx
    ON tenant_study_uploads (study_instance_uid, tenant_id);

-- Retention's sweeps and the count of uploads in each state.
CREATE INDEX tenant_study_uploads_status_idx
    ON tenant_study_uploads (status, expires_at);
DROP INDEX IF EXISTS tenant_study_uploads_expiry_idx;

COMMIT;
