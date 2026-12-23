-- When a parked run's approvals expire: its approval expiry timer's due
-- time, kept on the run so that a reader of the run or of its approvals
-- can say it. NULL: they do not expire.
ALTER TABLE runs ADD COLUMN approvals_expire_at TEXT;

UPDATE runs SET approvals_expire_at = t.due_at
FROM timers AS t WHERE t.kind = 'run.approval_expiry' AND t.ref = runs.id;

-- The runs no worker started, which the run lists read beside the traces.
CREATE INDEX runs_unstarted ON runs (project_id, env, created_at, id) WHERE started_at IS NULL;
