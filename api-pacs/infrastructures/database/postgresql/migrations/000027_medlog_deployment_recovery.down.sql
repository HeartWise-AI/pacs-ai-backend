-- Data-preserving downgrade: drop only the additive index introduced by 000027.
-- Intent rows, outbox facts, and quarantine metrics remain untouched.

DROP INDEX IF EXISTS medlog_deployment_intents_site_actionable_idx;
