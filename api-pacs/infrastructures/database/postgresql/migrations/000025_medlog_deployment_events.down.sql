-- Data-preserving downgrade for A7.1. Clinical rows, sealed documents and
-- chain hashes are untouched. Deployment correlation indexes/constraints are
-- removed so older application binaries can run. The event_type allowlist keeps
-- 'deployment' so any rows written by a later writer do not violate the check;
-- archive or drain those rows before dropping the columns in a follow-up.

DROP INDEX IF EXISTS medlog_outbox_deployment_tenant_operation_idx;
DROP INDEX IF EXISTS medlog_outbox_deployment_operation_idx;
DROP INDEX IF EXISTS medlog_outbox_deployment_dedupe_idx;

ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_clinical_no_deployment_cols;
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_fields;
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_no_parent;
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_deployment_run_id;

-- Leave site_id / operation_* / fact_kind / deployment_payload_digest columns
-- in place (nullable). Dropping them is a separate, explicit operator step
-- after deployment rows have been archived.
