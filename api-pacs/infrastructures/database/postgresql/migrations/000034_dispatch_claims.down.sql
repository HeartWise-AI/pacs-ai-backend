-- Claims are working state: dropping them loses the record of early runs
-- (which series a model ran on before its exam was complete). Set
-- EXAM_COMPLETE_GATE_ENABLED=false before, or the new build fails on it.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS ingestion_dispatch_claims;
COMMIT;
