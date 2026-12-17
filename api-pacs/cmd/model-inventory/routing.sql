-- Operator projection for the database member of model inventory v1.
-- One site only. Requires migration 22. Use a SELECT-only role on a
-- consistent snapshot covering the same tenants as registry.models.
BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '15s';
WITH routes AS (
    SELECT tenant_id AS "tenantId", model_id AS "modelId",
           model_name AS "modelName", model_version AS "modelVersion",
           container_id AS "containerId", status, count(*) AS count
    FROM ingestion_jobs
    GROUP BY tenant_id, model_id, model_name, model_version, container_id, status
), pauses AS (
    -- The pause journal contains Go's exported field names. Preserve even
    -- an empty pause as a recovery finding. Never export the raw snapshot.
    SELECT p.snapshot->>'TenantID' AS "tenantId",
           p.snapshot->>'RegistrationID' AS "registrationId",
           count(*) FILTER (WHERE j.item->>'Status' = 'RUNNING') AS running,
           count(*) FILTER (WHERE j.item->>'Status' = 'STOPPED') AS stopped
    FROM model_deployment_ingestion_pauses AS p
    LEFT JOIN LATERAL jsonb_array_elements(p.snapshot->'Jobs') AS j(item) ON TRUE
    GROUP BY p.snapshot->>'TenantID', p.snapshot->>'RegistrationID'
)
SELECT jsonb_build_object(
    'jobs', COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r."tenantId", r."modelId",
                          r."containerId", r."modelName", r."modelVersion", r.status)
                      FROM routes AS r), '[]'),
    'pauses', COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p."tenantId", p."registrationId")
                        FROM pauses AS p), '[]')
);
ROLLBACK;
