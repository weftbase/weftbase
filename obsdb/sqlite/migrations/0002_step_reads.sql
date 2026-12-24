-- 0002 — a step is read without the rest of its run (DB.StepRecords): a
-- run or a turn may have 10,000. And a run cut off has its steps.

-- A run's spans, by step; before, by start.
DROP INDEX spans_run;
CREATE INDEX spans_run ON spans(run_id, step) WHERE run_id <> '';

-- The calls of a session's step: their spans name the call, not the run.
CREATE INDEX spans_step ON spans(trace_id, step, run_id) WHERE step >= 0;

-- The runs of a session's steps.
DROP INDEX runs_trace;
CREATE INDEX runs_trace ON runs(trace_id, first_step);

-- A step's messages, and the event it starts with.
CREATE INDEX records_step ON records(run_id, kind, step) WHERE step >= 0;

-- A run's compaction views, of thousands of messages records.
CREATE INDEX records_view ON records (run_id) WHERE kind = 'messages' AND instr(attrs, '"weft.messages.reason"') > 0;

-- A run that ended nowhere has the steps that ended: step_end is the
-- index after the last of them.
ALTER TABLE runs ADD COLUMN step_end INTEGER NOT NULL DEFAULT 0;
UPDATE runs SET step_end = coalesce((SELECT max(step) + 1 FROM records r WHERE r.run_id = runs.run_id AND r.kind = 'event' AND r.event_type = 'step_finish'), 0);
UPDATE runs SET steps = max(steps, step_end - max(first_step, 0));
