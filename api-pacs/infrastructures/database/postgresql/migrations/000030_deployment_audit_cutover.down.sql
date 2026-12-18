-- Data-preserving downgrade for A7.4 cutover gate and writer fences.
-- Drops only additive triggers/functions and the cutover table.
-- Does not delete A5 outbox/chain rows, MedLog deployment evidence, intents,
-- or clinical MedLog history.

DROP TRIGGER IF EXISTS trigger_medlog_outbox_deployment_cutover_gate ON medlog_outbox;
DROP FUNCTION IF EXISTS medlog_outbox_deployment_cutover_gate();
DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_cutover_gate ON deployment_audit_outbox;
DROP FUNCTION IF EXISTS deployment_audit_outbox_cutover_gate();
DROP INDEX IF EXISTS deployment_audit_cutover_state_idx;
DROP TABLE IF EXISTS deployment_audit_cutover;
