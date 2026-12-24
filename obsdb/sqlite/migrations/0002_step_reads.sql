-- 0002 — a step is read without the rest of its run (DB.StepRecords): a
-- run or a turn may have 10,000.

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
