-- Back to one row per tenant and study. Older rows of a study uploaded more
-- than once are removed (the open one, else the latest, stays), and so are
-- promoted rows, which the previous build deleted. A purge under way becomes an
-- expired upload again, which the previous build purges.
BEGIN;
SET LOCAL lock_timeout = '5s';

DELETE FROM tenant_study_uploads WHERE closed_reason = 'promoted';
DELETE FROM tenant_study_uploads stale
USING (
    SELECT id, row_number() OVER (
        PARTITION BY tenant_id, study_instance_uid
        ORDER BY (deleted_at IS NULL) DESC, (closed_reason IS DISTINCT FROM 'abandoned') DESC, uploaded_at DESC, id
    ) AS place
    FROM tenant_study_uploads
) ranked
WHERE stale.id = ranked.id AND ranked.place > 1;

DROP INDEX IF EXISTS tenant_study_uploads_status_idx;
DROP INDEX IF EXISTS tenant_study_uploads_study_idx;
ALTER TABLE tenant_study_uploads
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_status_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_closed_reason_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_closed_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_count_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_receiving_check,
    DROP COLUMN status,
    DROP COLUMN closed_reason,
    DROP COLUMN status_changed_at,
    DROP COLUMN open_requests,
    DROP COLUMN accepted_requests,
    DROP COLUMN receiving_until,
    ADD CONSTRAINT tenant_study_uploads_tenant_study_key UNIQUE (tenant_id, study_instance_uid);
CREATE INDEX IF NOT EXISTS tenant_study_uploads_expiry_idx
    ON tenant_study_uploads (expires_at) WHERE deleted_at IS NULL;

COMMIT;
