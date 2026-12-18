-- Data-preserving downgrade: drop only additive indexes introduced by 000028.
-- Intent rows, fencing/attempt columns, outbox facts, and quarantine metrics
-- remain untouched. Application rollback is switching DEPLOYMENT_AUDIT_WRITER=a5
-- while keeping all schema and sealed evidence intact. Do not restore the
-- pre-000028 non-partial uniqueness constraints — they are incompatible with
-- multiple rejected attempts at the same sequence.

DROP INDEX IF EXISTS medlog_deployment_intents_lease_retry_idx;
DROP INDEX IF EXISTS medlog_outbox_deployment_attempt_dedupe_uidx;

-- Keep medlog_deployment_intents_committed_fact_uidx,
-- medlog_deployment_intents_attempt_uidx, and
-- medlog_outbox_deployment_committed_uidx so evidence uniqueness survives
-- writer rollback. Columns (attempt_id, transition_digest, owner_id,
-- lease_expires_at, fencing_token, retry_count, next_retry_at, max_retries)
-- are retained for the same reason.
