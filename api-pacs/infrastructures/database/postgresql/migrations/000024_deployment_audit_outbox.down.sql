DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_no_delete ON deployment_audit_outbox;
DROP TRIGGER IF EXISTS trigger_deployment_audit_outbox_append_only ON deployment_audit_outbox;
DROP FUNCTION IF EXISTS deployment_audit_outbox_no_delete();
DROP FUNCTION IF EXISTS deployment_audit_outbox_append_only();
DROP TABLE IF EXISTS deployment_audit_chain;
DROP TABLE IF EXISTS deployment_audit_outbox;
