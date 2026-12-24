-- 0003 — a model call's usage is the model's that answered it: until now
-- a row held the provider and model it asked.
UPDATE span_stats SET (provider, model) = (SELECT
  COALESCE((SELECT NULLIF(json_extract(a.attrs, '$."gen_ai.provider.name"'), '') FROM spans AS a INDEXED BY spans_attempt
    WHERE a.trace_id = x.trace_id AND a.parent_span_id = x.span_id AND a.name = 'attempt' AND a.status_code <> 2
      AND json_extract(a.attrs, '$."gen_ai.response.model"') <> ''
    ORDER BY CAST(json_extract(a.attrs, '$."weft.attempt.index"') AS INTEGER) DESC LIMIT 1), json_extract(x.attrs, '$."gen_ai.provider.name"'), ''),
  COALESCE(NULLIF(json_extract(x.attrs, '$."gen_ai.response.model"'), ''), (SELECT NULLIF(json_extract(a.attrs, '$."gen_ai.response.model"'), '') FROM spans AS a INDEXED BY spans_attempt
    WHERE a.trace_id = x.trace_id AND a.parent_span_id = x.span_id AND a.name = 'attempt' AND a.status_code <> 2
      AND json_extract(a.attrs, '$."gen_ai.response.model"') <> ''
    ORDER BY CAST(json_extract(a.attrs, '$."weft.attempt.index"') AS INTEGER) DESC LIMIT 1), json_extract(x.attrs, '$."gen_ai.request.model"'), '')
  FROM spans AS x WHERE x.trace_id = span_stats.trace_id AND x.span_id = span_stats.span_id)
WHERE op = 'chat';

-- What a run's model calls used is read off the index alone.
DROP INDEX span_stats_run;
CREATE INDEX span_stats_run ON span_stats(run_id, op, step, provider, model,
  input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens);

-- The calls something went wrong in, of a turn of thousands.
CREATE INDEX spans_problem ON spans(trace_id, step, run_id)
  WHERE step >= 0 AND (status_code = 2 OR instr(attrs, '"weft.tool.truncated_bytes"') > 0 OR instr(attrs, '"weft.tool.args_repaired"') > 0);

-- The messages a running run was given.
CREATE INDEX records_steered ON records(run_id, pos) WHERE kind = 'event' AND event_type = 'steered';
