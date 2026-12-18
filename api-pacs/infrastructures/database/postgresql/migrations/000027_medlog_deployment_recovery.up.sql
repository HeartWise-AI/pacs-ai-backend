-- A7.2 recovery hardening: site-scoped actionable open-intent index.
-- Quarantined intents stay operator-only and are excluded from automatic work.
-- Additive and data-preserving.

CREATE INDEX IF NOT EXISTS medlog_deployment_intents_site_actionable_idx
    ON medlog_deployment_intents (site_id, updated_at, intent_id)
    WHERE state NOT IN ('acknowledged', 'quarantined');
