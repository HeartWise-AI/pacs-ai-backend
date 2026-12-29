-- Claims are working state: nothing else is lost with them. Set
-- EXAM_COMPLETE_GATE_ENABLED=false before, or the new build fails on it.
BEGIN;
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS ingestion_dispatch_claims;
COMMIT;
