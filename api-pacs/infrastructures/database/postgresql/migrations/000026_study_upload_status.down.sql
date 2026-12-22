-- Back to one row per tenant and study, for the build before 000026. Stop
-- api-pacs, migrate down, then start that build: the new one fails on every
-- upload query without these columns.
--
-- Kept: every open upload, and the latest closed one of each study. Lost: the
-- older rows of a study uploaded more than once in a tenant, and
-- promoted rows, which the previous build deleted; migrating up again does not
-- bring them back.
--
-- A purge under way becomes an expired upload again, which the previous build
-- purges. An upload still receiving has a count that build must not trust (it
-- keeps, and then shows to the default tenant, a study holding more than
-- recorded): with no count it recounts the study, or deletes it once expired.
BEGIN;
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS tenant_study_upload_instances;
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
UPDATE tenant_study_uploads SET instance_count = 0 WHERE status = 'receiving';

DROP INDEX IF EXISTS tenant_study_uploads_status_idx;
DROP INDEX IF EXISTS tenant_study_uploads_study_idx;
ALTER TABLE tenant_study_uploads
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_status_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_closed_reason_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_closed_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_count_check,
    DROP CONSTRAINT IF EXISTS tenant_study_uploads_lease_check,
    DROP COLUMN status,
    DROP COLUMN closed_reason,
    DROP COLUMN status_changed_at,
    DROP COLUMN open_requests,
    DROP COLUMN accepted_requests,
    DROP COLUMN lease_until,
    DROP COLUMN uncertain_until,
    DROP COLUMN deleting_until,
    ADD CONSTRAINT tenant_study_uploads_tenant_study_key UNIQUE (tenant_id, study_instance_uid);
CREATE INDEX IF NOT EXISTS tenant_study_uploads_expiry_idx
    ON tenant_study_uploads (expires_at) WHERE deleted_at IS NULL;

COMMIT;
