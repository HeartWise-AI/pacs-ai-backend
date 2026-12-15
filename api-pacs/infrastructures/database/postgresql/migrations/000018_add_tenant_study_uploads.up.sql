-- Studies a user uploaded through the gateway's DICOMweb STOW-RS. An uploaded
-- study is visible to its uploader (and to users holding uploads.view_all in
-- the same tenant) only while no tenant owns it in orthanc_tenant_studies; the
-- ownership sync never gives it to the default tenant. A retrieve of the same
-- study by the tenant removes the row. api-pacs's retention job deletes the
-- study from Orthanc once expires_at is past and sets deleted_at.
CREATE TABLE IF NOT EXISTS tenant_study_uploads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id varchar(50) NOT NULL,
    study_instance_uid varchar(64) NOT NULL,
    uploaded_by_user_id varchar(128) NOT NULL,
    uploaded_by_name text NOT NULL DEFAULT '',
    uploaded_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    instance_count integer NOT NULL DEFAULT 0,
    deleted_at timestamptz NULL,
    CONSTRAINT tenant_study_uploads_tenant_study_key UNIQUE (tenant_id, study_instance_uid)
);

-- One live upload per study across tenants: a study UID uploaded by one
-- tenant cannot be uploaded into by another.
CREATE UNIQUE INDEX IF NOT EXISTS tenant_study_uploads_live_study_idx
    ON tenant_study_uploads (study_instance_uid) WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS tenant_study_uploads_tenant_user_idx
    ON tenant_study_uploads (tenant_id, uploaded_by_user_id) WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS tenant_study_uploads_expiry_idx
    ON tenant_study_uploads (expires_at) WHERE deleted_at IS NULL;
