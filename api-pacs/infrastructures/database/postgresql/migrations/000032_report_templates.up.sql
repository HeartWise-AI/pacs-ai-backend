-- Report templates (docs/report-templates.md): what a user's dot phrase, such
-- as .coro, writes in a report. A template belongs to one user of one tenant;
-- shared = true lets the other members of the tenant read and use it. Built-in
-- templates are in the code, not here.
--
-- content holds sections, questions and the ids of report elements. It never
-- holds a result or anything about a patient.
CREATE TABLE IF NOT EXISTS report_templates (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id varchar(50) NOT NULL,
    owner_id varchar(128) NOT NULL,
    name_fr varchar(120) NOT NULL DEFAULT '',
    name_en varchar(120) NOT NULL DEFAULT '',
    dot_phrase varchar(33) NOT NULL CHECK (dot_phrase ~ '^\.[a-z][a-z0-9-]{1,31}$'),
    exam_type varchar(32) NOT NULL DEFAULT '',
    shared boolean NOT NULL DEFAULT false,
    version integer NOT NULL DEFAULT 1 CHECK (version > 0),
    -- The languages every text of content is written in, for the list: 'fr,en'.
    languages varchar(8) NOT NULL DEFAULT '',
    content jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (name_fr <> '' OR name_en <> '')
);

-- A dot phrase names one template for a user. These two indexes hold the parts
-- one index can state; that a member's private template does not take the phrase
-- of a shared one is checked in the change's transaction, under a tenant lock.
CREATE UNIQUE INDEX IF NOT EXISTS report_templates_owner_phrase_key
    ON report_templates (tenant_id, owner_id, dot_phrase);
CREATE UNIQUE INDEX IF NOT EXISTS report_templates_shared_phrase_key
    ON report_templates (tenant_id, dot_phrase) WHERE shared;

-- The last 20 saved versions, the current one included.
CREATE TABLE IF NOT EXISTS report_template_versions (
    template_id uuid NOT NULL REFERENCES report_templates (id) ON DELETE CASCADE,
    version integer NOT NULL CHECK (version > 0),
    name_fr varchar(120) NOT NULL,
    name_en varchar(120) NOT NULL,
    content jsonb NOT NULL,
    created_by varchar(128) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (template_id, version)
);
