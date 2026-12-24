-- 0004 — a run counts the steps it began, one that failed or was cut off
-- included: step_begun is the index after the last of them. steps stays
-- the count of those a model answered.
ALTER TABLE runs ADD COLUMN step_begun INTEGER NOT NULL DEFAULT 0;
UPDATE runs SET step_begun = max(step_end,
  coalesce((SELECT max(step) + 1 FROM spans AS s INDEXED BY spans_run WHERE s.run_id = runs.run_id AND s.run_id <> ''), 0),
  coalesce((SELECT max(step) + 1 FROM records AS r INDEXED BY records_step WHERE r.run_id = runs.run_id AND r.kind = 'event' AND r.step >= 0 AND r.event_type = 'step_start'), 0),
  coalesce((SELECT max(step) + 1 FROM records AS r INDEXED BY records_step WHERE r.run_id = runs.run_id AND r.kind = 'request' AND r.step >= 0 AND r.pos >= 0), 0),
  coalesce((SELECT max(step) + 1 FROM records AS r INDEXED BY records_step WHERE r.run_id = runs.run_id AND r.kind = 'messages' AND r.step >= 0 AND r.pos >= 0
    AND instr(r.attrs, '"weft.messages.reason"') = 0 AND coalesce(json_extract(r.attrs, '$."weft.messages.input"'), 0) NOT IN (1, 'true')), 0))
WHERE derived = 0;
