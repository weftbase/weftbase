-- 0005 — how far back the sweeps have cleaned (DB.KeptSince): a row a
-- sweep, of which a merge keeps the latest cutoff.
CREATE TABLE IF NOT EXISTS weft_swept (
    Before DateTime64(9) CODEC(Delta(8), ZSTD(1))
) ENGINE = ReplacingMergeTree(Before)
ORDER BY tuple();
