-- Data-preserving downgrade for A7.2 intent/quarantine tables.
-- Does not delete intent or outbox rows. Operators must archive before any
-- later DROP TABLE. Sealed medlog_outbox deployment documents are untouched.

DROP INDEX IF EXISTS medlog_deployment_intents_operation_idx;
DROP INDEX IF EXISTS medlog_deployment_intents_open_idx;

-- Retain tables and rows. Explicit DROP is a separate operator step after archive.
-- This down migration only removes indexes so a forward re-apply can recreate them.
