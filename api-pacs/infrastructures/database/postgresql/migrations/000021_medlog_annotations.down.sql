ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_parent_required;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_parent_required CHECK (
    event_type NOT IN ('user-feedback', 'outcome') OR parent_event_id IS NOT NULL);
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_event_type_check;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_event_type_check CHECK (event_type IN (
    'inference-start', 'internal-artifact', 'human-output', 'user-feedback', 'outcome'));
