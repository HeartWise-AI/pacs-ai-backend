-- AI usage log (PACS-455): appended annotations and votes on a whole model.
-- An annotation states something about an earlier event (its parent), such as
-- the trigger code of an event logged before triggers were a field; events
-- are never rewritten. A vote on a whole model (old votes saved before votes
-- named the rated result) has run_id model:<model> and no parent.
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_event_type_check;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_event_type_check CHECK (event_type IN (
    'inference-start', 'internal-artifact', 'human-output', 'user-feedback', 'outcome', 'annotation'));
ALTER TABLE medlog_outbox DROP CONSTRAINT IF EXISTS medlog_outbox_parent_required;
ALTER TABLE medlog_outbox ADD CONSTRAINT medlog_outbox_parent_required CHECK (
    parent_event_id IS NOT NULL
    OR event_type NOT IN ('user-feedback', 'outcome', 'annotation')
    OR (event_type = 'user-feedback' AND run_id LIKE 'model:%'));
