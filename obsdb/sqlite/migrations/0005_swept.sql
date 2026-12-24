-- 0005 — how far back the sweeps have cleaned (DB.KeptSince): one row, the
-- latest cutoff.
CREATE TABLE swept (
  one       INTEGER PRIMARY KEY CHECK (one = 1),
  before_ns INTEGER NOT NULL
);
