-- Data-preserving downgrade for A7.4 cutover gate.
-- Drops only the additive cutover table. Does not delete A5 outbox/chain
-- rows, MedLog deployment evidence, intents, or clinical MedLog history.

DROP INDEX IF EXISTS deployment_audit_cutover_state_idx;
DROP TABLE IF EXISTS deployment_audit_cutover;
