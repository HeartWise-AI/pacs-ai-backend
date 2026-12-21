-- Wake sessions of sleeping models: one row per model container that api-pacs
-- woke and still has to put back to sleep, so auto-sleep survives a restart.
-- No row means "sleeping" when the container is stopped and "always on" (never
-- put to sleep) when it runs; "sleeping" is therefore never stored.
-- The table holds at most one row per registered model and is read whole once,
-- at start-up; every other statement goes through the primary key.
CREATE TABLE IF NOT EXISTS model_power_sessions (
    container_id    TEXT PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    registration_id TEXT NOT NULL,
    model_name      TEXT NOT NULL DEFAULT '',
    -- Empty: the container is not pinned, the reservation counts on every GPU.
    gpu_uuid        TEXT NOT NULL DEFAULT '',
    reserved_mib    INTEGER NOT NULL DEFAULT 0,
    state           TEXT NOT NULL,
    state_since     TIMESTAMPTZ NOT NULL,
    woken_by        TEXT NOT NULL DEFAULT '',
    woken_at        TIMESTAMPTZ NOT NULL,
    last_used_at    TIMESTAMPTZ NOT NULL,
    -- Docker's start time of the container this session covers. Null until the
    -- start is seen. A container started again since is never stopped.
    started_at      TIMESTAMPTZ,
    CONSTRAINT model_power_sessions_state_check
        CHECK (state IN ('waking', 'running', 'idle_stopping', 'unavailable')),
    -- GPU memory is reserved while waking, and only then.
    CONSTRAINT model_power_sessions_reservation_check
        CHECK (CASE WHEN state = 'waking' THEN reserved_mib > 0 ELSE reserved_mib = 0 END)
);
