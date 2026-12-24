-- 0004 — the steps a run began, the approvals that are open, and what a
-- run's issues are read from.

-- A run counts the steps it began, one that failed or was cut off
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

-- What waits for a person is found without what was ever asked:
-- asking_until is, on a turn's requests for approval, the second by which
-- every one that no record closed has expired (the greatest integer: one
-- never does), 0 when each is closed.
ALTER TABLE session_events ADD COLUMN asking_until INTEGER NOT NULL DEFAULT 0;
CREATE INDEX session_events_asking ON session_events(asking_until, namespace, session_id) WHERE asking_until > 0;
WITH e AS MATERIALIZED (
  SELECT namespace, session_id, turn_key, event_name AS kind, time_ns, CASE WHEN json_valid(body) THEN body ELSE '{}' END AS b
  FROM session_events WHERE event_name IN ('weft.thread.approval.request', 'weft.thread.approval.decision', 'weft.thread.grant.use')
), r AS (
  SELECT namespace, session_id, turn_key, b ->> 'wait_id' AS wait, b ->> 'call_id' AS call, min(time_ns) AS at,
    max(coalesce(b ->> 'quorum', 1), 1) - (coalesce(b ->> 'revision_of', '') <> '') AS needs,
    CASE WHEN coalesce(b ->> 'expiry', '') = '' OR b ->> 'expiry' LIKE '0001-%' THEN 9223372036854775807 ELSE unixepoch(b ->> 'expiry') + 1 END AS until
  FROM e WHERE kind = 'weft.thread.approval.request' AND b ->> 'wait_id' <> '' GROUP BY 1, 2, 3, 4
), d AS (
  SELECT namespace, session_id, turn_key, b ->> 'wait_id' AS wait, count(DISTINCT CASE WHEN b ->> 'outcome' = 'approve' THEN coalesce(b ->> 'entry', time_ns) END) AS approved,
    max(b ->> 'outcome' IN ('deny', 'edit', 'resolve', 'resolve_error', 'expired', 'canceled')) AS closed
  FROM e WHERE kind = 'weft.thread.approval.decision' AND coalesce(b ->> 'refused', '') = '' GROUP BY 1, 2, 3, 4
), g AS (
  SELECT namespace, session_id, turn_key, b ->> 'call_id' AS call, max(time_ns) AS at
  FROM e WHERE kind = 'weft.thread.grant.use' GROUP BY 1, 2, 3, 4
), o AS (
  SELECT r.namespace, r.session_id, r.turn_key, max(r.until) AS until FROM r
  LEFT JOIN d ON d.namespace = r.namespace AND d.session_id = r.session_id AND d.turn_key = r.turn_key AND d.wait = r.wait
  LEFT JOIN g ON g.namespace = r.namespace AND g.session_id = r.session_id AND g.turn_key = r.turn_key AND g.call = r.call AND g.at >= r.at
  WHERE coalesce(d.closed, 0) = 0 AND coalesce(d.approved, 0) < r.needs AND g.at IS NULL
  GROUP BY 1, 2, 3
)
UPDATE session_events SET asking_until = o.until FROM o
WHERE session_events.namespace = o.namespace AND session_events.session_id = o.session_id AND session_events.turn_key = o.turn_key
  AND session_events.event_name = 'weft.thread.approval.request';

-- The spans and the results a run's issues are read from, of a run of
-- thousands of steps.
CREATE INDEX spans_issue ON spans(run_id) WHERE run_id <> '' AND (status_code = 2
  OR instr(attrs, '"weft.tool.denied"') > 0 OR instr(attrs, '"weft.tool.truncated_bytes"') > 0 OR instr(attrs, '"weft.tool.args_repaired"') > 0
  OR instr(attrs, '"weft.attempt.layer":"fallback"') > 0 OR instr(attrs, '"weft.tap.panics"') > 0);
CREATE INDEX records_failed ON records(run_id, pos)
  WHERE kind = 'event' AND event_type = 'tool_finish' AND instr(body, '"is_error":true') > 0;

-- A call that was cut off is a problem of its run: it may have done its
-- work. The set stays sorted, as the writer keeps it.
WITH cut AS (
  SELECT run_id, 'tool_failed:' || span_id AS token FROM spans
  WHERE run_id <> '' AND status_code = 2 AND json_extract(attrs, '$."gen_ai.operation.name"') = 'execute_tool'
    AND json_extract(attrs, '$."error.type"') IN ('context.Canceled', 'context.DeadlineExceeded')
    AND coalesce(json_extract(attrs, '$."weft.tool.denied"'), 0) NOT IN (1, 'true')
)
UPDATE runs SET problems = (SELECT json_group_array(token) FROM (
  SELECT token FROM cut WHERE cut.run_id = runs.run_id UNION SELECT value FROM json_each(CASE WHEN runs.problems = '' THEN '[]' ELSE runs.problems END) ORDER BY 1))
WHERE run_id IN (SELECT run_id FROM cut);
