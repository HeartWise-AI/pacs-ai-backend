-- Research cohorts (docs/research-cohorts.md): tenant-scoped saved
-- definitions of a set of exams whose AI outputs researchers export again and
-- again as pseudonymised JSON Lines. A cohort is either a filter set (the
-- filters of the AI Predictions JSON Lines export) or an explicit list of
-- Study Instance UIDs given by an authorised user. The UIDs stay on the
-- server: the API returns counts only and exports carry pseudonyms.
CREATE TABLE IF NOT EXISTS research_cohorts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id varchar(50) NOT NULL,
    name varchar(120) NOT NULL,
    description text NOT NULL DEFAULT '',
    kind varchar(16) NOT NULL CHECK (kind IN ('filters', 'studies')),
    -- kind = filters: {"view","model","status","modality","from","to"}.
    filters jsonb NOT NULL DEFAULT '{}'::jsonb,
    -- kind = studies: JSON array of Study Instance UIDs.
    study_instance_uids jsonb NOT NULL DEFAULT '[]'::jsonb,
    created_by varchar(128) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS research_cohorts_tenant_created_idx
    ON research_cohorts (tenant_id, created_at DESC);

-- Frozen memberships: the exams a cohort resolved to when it was frozen.
-- Versions start at 1 and are never reused, so an export of version N is
-- reproducible (same exams, runs created up to frozen_at).
CREATE TABLE IF NOT EXISTS research_cohort_snapshots (
    cohort_id uuid NOT NULL REFERENCES research_cohorts (id) ON DELETE CASCADE,
    tenant_id varchar(50) NOT NULL,
    version integer NOT NULL CHECK (version > 0),
    study_instance_uids jsonb NOT NULL,
    study_count integer NOT NULL,
    truncated boolean NOT NULL DEFAULT false,
    frozen_by varchar(128) NOT NULL,
    frozen_at timestamptz NOT NULL,
    PRIMARY KEY (cohort_id, version)
);

CREATE INDEX IF NOT EXISTS research_cohort_snapshots_tenant_idx
    ON research_cohort_snapshots (tenant_id, cohort_id);
