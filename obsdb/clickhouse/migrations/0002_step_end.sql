-- 0002 — a run that ended nowhere has the steps that ended: StepEnd is
-- the index after the last of them (runSteps).
ALTER TABLE weft_runs ADD COLUMN IF NOT EXISTS StepEnd SimpleAggregateFunction(max, Int32);

CREATE MATERIALIZED VIEW IF NOT EXISTS weft_runs_steps_mv TO weft_runs AS
SELECT ProjectId, Env, TenantId, RunId, Time AS Started, Time AS LastSeen, Step + 1 AS StepEnd
FROM weft_records
WHERE EventType = 'step_finish' AND Step >= 0;

INSERT INTO weft_runs (ProjectId, Env, TenantId, RunId, Started, LastSeen, StepEnd)
SELECT ProjectId, Env, TenantId, RunId, Time, Time, Step + 1
FROM weft_records
WHERE EventType = 'step_finish' AND Step >= 0;
