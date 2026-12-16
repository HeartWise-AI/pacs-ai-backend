CREATE TABLE model_deployment_predecessors (
    container_id text PRIMARY KEY,
    tenant_id text NOT NULL,
    registration_id text NOT NULL,
    image_id text NOT NULL,
    stopped_ns bigint NOT NULL,
    successor_id text NOT NULL,
    successor_image text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
