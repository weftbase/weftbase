-- 0004 — a run counts the steps it began, one that failed or was cut off
-- included: StepBegun is the index after the last of them (runSteps is of
-- those a model answered).
ALTER TABLE weft_runs ADD COLUMN IF NOT EXISTS StepBegun SimpleAggregateFunction(max, Int32);

ALTER TABLE weft_runs_steps_mv MODIFY QUERY
SELECT ProjectId, Env, TenantId, RunId, Time AS Started, Time AS LastSeen,
    if(EventType = 'step_finish', Step + 1, 0) AS StepEnd, Step + 1 AS StepBegun
FROM weft_records
WHERE Step >= 0 AND (EventType IN ('step_start', 'step_finish') OR Kind = 'request' AND Pos >= 0 OR Kind = 'messages' AND Pos >= 0 AND Input = 0 AND Reason = '');

-- The view of 0001, with StepBegun; a call that was cut off is a problem
-- of its run.
ALTER TABLE weft_runs_traces_mv MODIFY QUERY
WITH if(mapContains(SpanAttributes, 'gen_ai.operation.name'),
       SpanAttributes['gen_ai.operation.name'] = 'invoke_agent',
       startsWith(SpanName, 'invoke_agent')) AS isInvoke,
     StatusCode IN ('Error', 'STATUS_CODE_ERROR') AS isError,
     SpanAttributes['gen_ai.operation.name'] AS op,
     mapFilter((k, v) -> NOT has([
        'weft.run.id', 'weft.parent.run.id', 'weft.parent.call.id',
        'weft.session.id', 'weft.session.namespace', 'weft.session.public_id', 'weft.turn', 'gen_ai.agent.name',
        'weft.record', 'weft.event.type', 'weft.event.pos', 'weft.delta.pos',
        'weft.messages.index', 'weft.step.index', 'weft.tool.seq',
        'weft.forked_from',
        'weft.messages.count', 'weft.messages.input', 'weft.content',
        'weft.content.truncated_bytes', 'weft.version', 'weft.manifest.hash',
        'weft.run.steps', 'weft.run.pending', 'weft.run.stop_reason',
        'weft.stop.raw', 'weft.model.tool_calls', 'weft.tool.approved',
        'weft.tool.pending', 'weft.tool.result_bytes', 'weft.metadata.dropped',
        'weft.override.hash',
        'gen_ai.operation.name', 'gen_ai.provider.name', 'gen_ai.request.model',
        'gen_ai.response.finish_reasons', 'gen_ai.usage.input_tokens',
        'gen_ai.usage.output_tokens', 'gen_ai.usage.cache_read.input_tokens',
        'gen_ai.usage.cache_creation.input_tokens', 'gen_ai.usage.reasoning.output_tokens',
        'gen_ai.tool.name', 'gen_ai.tool.call.id', 'gen_ai.conversation.id',
        'session.id', 'user.id', 'error.type',
        'weft.request.index', 'weft.prompt.index', 'weft.tools.index',
        'weft.system.hash', 'weft.catalog.hash', 'weft.attempt.index',
        'weft.instructions.hash', 'weft.messages.reason', 'weft.messages.from_seq',
        'weft.messages.to_seq', 'weft.compaction.hash', 'weft.compaction.scope',
        'gen_ai.response.model', 'weft.stream', 'weft.ttft_ms', 'weft.latency_ms',
        'weft.attempt.retry_after_ms',
        'weft.override.instructions', 'weft.override.max_steps',
        'weft.override.parallelism', 'weft.override.params', 'weft.override.park_all_except',
        'weft.override.park_on', 'weft.override.thinking', 'weft.override.tool_choice',
        'weft.override.tools',
        'weft.raw.index',
        'weft.run.stopped_by', 'weft.cancel.cause',
        'weft.run.events', 'weft.run.messages',
        'weft.records.dropped',
        'weft.run.denied', 'weft.tool.truncated_bytes', 'weft.tool.input_error',
        'weft.panic.layer',
        'weft.attempt.layer',
        'weft.tool.retry', 'weft.tool.retry_budget', 'weft.tap.panics',
        'weft.resumed_from', 'weft.resume.calls', 'weft.tool.denied', 'weft.tool.denied_kind',
        'weft.logs.bridged',
        'weft.attempt.wait_ms', 'http.response.status_code', 'weft.tool.pending.source',
        'weft.tool.timeout_ms', 'weft.tool.queue_ms', 'weft.subagent.pending', 'weft.output.submitted',
        'weft.caller.run.id', 'weft.caller.call.id',
        'weft.chat.role', 'weft.tool.approved_by', 'weft.grant.id',
        'weft.tool.denied_by', 'weft.tool.error_masked', 'weft.tool.args_repaired',
        'weft.layer.name', 'weft.layer.kind', 'weft.layer.index',
        'weft.tool.origin', 'weft.caller.remote',
        'weft.attempt.giveup_reason', 'weft.output.type'], k), SpanAttributes) AS metaMap
SELECT
    ProjectId, Env, TenantId,
    SpanAttributes['weft.run.id'] AS RunId,
    SpanAttributes['weft.parent.run.id'] AS ParentRunID,
    SpanAttributes['weft.parent.call.id'] AS ParentCallID,
    TraceId AS TraceID,
    SpanAttributes['gen_ai.agent.name'] AS Agent,
    if(isInvoke, SpanAttributes['gen_ai.provider.name'], '') AS Provider,
    if(isInvoke, SpanAttributes['gen_ai.request.model'], '') AS Model,
    SpanAttributes['weft.manifest.hash'] AS ManifestHash,
    if(isInvoke, if(SpanAttributes['weft.version'] != '', SpanAttributes['weft.version'], ResourceAttributes['weft.version']), '') AS WeftVersion,
    ServiceName AS Service,
    if(SpanAttributes['weft.session.id'] = '', '', SpanAttributes['weft.session.namespace']) AS Namespace,
    SpanAttributes['weft.session.id'] AS SessionID,
    SpanAttributes['weft.session.public_id'] AS PublicID,
    toInt32OrZero(SpanAttributes['weft.turn']) AS Turn,
    SpanAttributes['weft.forked_from'] AS ForkedFrom,
    if(length(metaMap) = 0, '', toJSONString(metaMap)) AS Meta,
    Timestamp AS Started,
    if(isInvoke, Timestamp + toIntervalNanosecond(toInt64(Duration)), NULL) AS Finished,
    Timestamp + toIntervalNanosecond(toInt64(Duration)) AS LastSeen,
    toUInt8(0) AS FinishedOK,
    toUInt8(isInvoke AND isError) AS Failed,
    if(isInvoke AND isError, StatusMessage, '') AS Err,
    if(isInvoke, toInt32OrZero(SpanAttributes['weft.run.steps']), 0) AS Steps,
    toInt32OrNull(SpanAttributes['weft.step.index']) AS FirstStep,
    ifNull(toInt32OrNull(SpanAttributes['weft.step.index']) + 1, 0) AS StepBegun,
    if(isInvoke, toInt32OrZero(SpanAttributes['weft.run.pending']), 0) AS Pending,
    if(isInvoke, SpanAttributes['weft.run.stop_reason'], '') AS StopReason,
    if(isInvoke, toInt64OrZero(SpanAttributes['gen_ai.usage.input_tokens']), 0) AS InputTokens,
    if(isInvoke, toInt64OrZero(SpanAttributes['gen_ai.usage.output_tokens']), 0) AS OutputTokens,
    if(isInvoke, toInt64OrZero(SpanAttributes['gen_ai.usage.cache_read.input_tokens']), 0) AS CachedInputTokens,
    if(isInvoke, toInt64OrZero(SpanAttributes['gen_ai.usage.cache_creation.input_tokens']), 0) AS CacheWriteTokens,
    if(isInvoke, toInt64OrZero(SpanAttributes['gen_ai.usage.reasoning.output_tokens']), 0) AS ReasoningTokens,
    toInt64(0) AS DeltaCount,
    if(isInvoke, SpanAttributes['weft.instructions.hash'], '') AS InstructionsHash,
    '' AS CatalogHash,
    toInt64(0) AS RequestCount,
    toUInt8(isInvoke) AS RootEnded,
    if(isInvoke, SpanAttributes['weft.run.stopped_by'], '') AS StoppedBy,
    if(isInvoke, SpanAttributes['weft.cancel.cause'], '') AS CancelCause,
    if(isInvoke, toInt64OrZero(SpanAttributes['weft.run.events']), 0) AS EventsEmitted,
    if(isInvoke, toInt64OrZero(SpanAttributes['weft.run.messages']), 0) AS MessagesEmitted,
    if(isInvoke, multiIf(SpanAttributes['error.type'] IN ('context.Canceled', 'context.DeadlineExceeded'), 'cancelled', SpanAttributes['error.type']), '') AS ErrorType,
    arrayFilter(x -> x != '', [
        if(SpanName = 'attempt' AND op = '',
           concat('attempt:', SpanId, ':', ParentSpanId, ':', toString(toInt64OrZero(SpanAttributes['weft.attempt.index'])), ':', if(isError, '1', '0')), ''),
        if(SpanName = 'attempt' AND op = '' AND NOT isError AND SpanAttributes['weft.attempt.layer'] = 'fallback', concat('fallback_answer:', SpanId), ''),
        if(op = 'execute_tool' AND isError AND SpanAttributes['weft.tool.denied'] != 'true' AND SpanAttributes['error.type'] != 'RETRY', concat(if(SpanAttributes['error.type'] = 'DENIED', 'denied:', 'tool_failed:'), SpanId), ''),
        if(op = 'execute_tool' AND toInt64OrZero(SpanAttributes['weft.tool.truncated_bytes']) > 0, concat('truncated:', SpanId), ''),
        if(op = 'execute_tool' AND SpanAttributes['weft.tool.args_repaired'] = 'true', concat('repaired:', SpanId), ''),
        if(op = 'invoke_agent' AND toInt64OrZero(SpanAttributes['weft.run.denied']) > 0,
           concat('denied_approval:', SpanId, ':', toString(toInt64OrZero(SpanAttributes['weft.run.denied']))), ''),
        if(op = 'invoke_agent' AND toInt64OrZero(SpanAttributes['weft.tap.panics']) > 0,
           concat('tap_panics:', SpanId, ':', toString(toInt64OrZero(SpanAttributes['weft.tap.panics']))), ''),
        if(op = 'invoke_agent' AND toInt64OrZero(SpanAttributes['weft.metadata.dropped']) > 0,
           concat('metadata_dropped:', SpanId, ':', toString(toInt64OrZero(SpanAttributes['weft.metadata.dropped']))), '')
    ]) AS Problems,
    toUInt8(SpanAttributes['weft.tool.origin'] = 'subagent') AS CalledSubagent,
    SpanAttributes['weft.resumed_from'] AS ResumedFrom,
    if(SpanAttributes['weft.caller.remote'] = 'true', '', SpanAttributes['weft.caller.run.id']) AS CallerRunID,
    if(SpanAttributes['weft.caller.remote'] = 'true', '', SpanAttributes['weft.caller.call.id']) AS CallerCallID,
    SpanAttributes['weft.session.parent'] AS SessionParent,
    toUInt8(op != 'execute_tool' AND SpanAttributes['weft.layer.kind'] != 'tool') AS IsRun
FROM otel_traces
WHERE SpanAttributes['weft.run.id'] != '' AND ResourceAttributes['weft.record.v'] IN ('', '2')
  AND arrayAll(k -> length(SpanAttributes[k]) <= 128, ['weft.session.id', 'weft.session.namespace'])
  AND arrayAll(k -> length(SpanAttributes[k]) <= 1024, ['weft.run.id', 'weft.parent.run.id', 'weft.parent.call.id', 'weft.caller.run.id', 'weft.caller.call.id',
    'weft.forked_from', 'weft.resumed_from', 'weft.session.public_id', 'weft.session.parent'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 50000, 1), ['weft.step.index', 'weft.run.steps'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 2147483647, 1), ['weft.turn', 'weft.tool.seq', 'weft.run.pending']);

INSERT INTO weft_runs (ProjectId, Env, TenantId, RunId, Started, LastSeen, StepBegun, IsRun)
SELECT ProjectId, Env, TenantId, RunId, min(Time), max(Time), max(Step) + 1, 0
FROM weft_records
WHERE Step >= 0 AND (EventType IN ('step_start', 'step_finish') OR Kind = 'request' AND Pos >= 0 OR Kind = 'messages' AND Pos >= 0 AND Input = 0 AND Reason = '')
GROUP BY ProjectId, Env, TenantId, RunId;

INSERT INTO weft_runs (ProjectId, Env, TenantId, RunId, Started, LastSeen, StepBegun, IsRun)
SELECT ProjectId, Env, TenantId, SpanAttributes['weft.run.id'], min(Timestamp), max(Timestamp), max(toInt32OrZero(SpanAttributes['weft.step.index'])) + 1, 0
FROM otel_traces
WHERE SpanAttributes['weft.run.id'] != '' AND ResourceAttributes['weft.record.v'] IN ('', '2')
  AND arrayAll(k -> length(SpanAttributes[k]) <= 128, ['weft.session.id', 'weft.session.namespace'])
  AND arrayAll(k -> length(SpanAttributes[k]) <= 1024, ['weft.run.id', 'weft.parent.run.id', 'weft.parent.call.id', 'weft.caller.run.id', 'weft.caller.call.id',
    'weft.forked_from', 'weft.resumed_from', 'weft.session.public_id', 'weft.session.parent'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 50000, 1), ['weft.step.index', 'weft.run.steps'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 2147483647, 1), ['weft.turn', 'weft.tool.seq', 'weft.run.pending'])
  AND SpanAttributes['weft.step.index'] != ''
GROUP BY ProjectId, Env, TenantId, SpanAttributes['weft.run.id'];

INSERT INTO weft_runs (ProjectId, Env, TenantId, RunId, Started, LastSeen, Problems, IsRun)
SELECT ProjectId, Env, TenantId, SpanAttributes['weft.run.id'], min(Timestamp), max(Timestamp), groupUniqArray(concat('tool_failed:', SpanId)), 0
FROM otel_traces
WHERE SpanAttributes['weft.run.id'] != '' AND ResourceAttributes['weft.record.v'] IN ('', '2')
  AND arrayAll(k -> length(SpanAttributes[k]) <= 128, ['weft.session.id', 'weft.session.namespace'])
  AND arrayAll(k -> length(SpanAttributes[k]) <= 1024, ['weft.run.id', 'weft.parent.run.id', 'weft.parent.call.id', 'weft.caller.run.id', 'weft.caller.call.id',
    'weft.forked_from', 'weft.resumed_from', 'weft.session.public_id', 'weft.session.parent'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 50000, 1), ['weft.step.index', 'weft.run.steps'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(SpanAttributes[k]) BETWEEN 0 AND 2147483647, 1), ['weft.turn', 'weft.tool.seq', 'weft.run.pending'])
  AND SpanAttributes['gen_ai.operation.name'] = 'execute_tool' AND StatusCode IN ('Error', 'STATUS_CODE_ERROR') AND SpanAttributes['weft.tool.denied'] != 'true'
  AND SpanAttributes['error.type'] IN ('context.Canceled', 'context.DeadlineExceeded')
GROUP BY ProjectId, Env, TenantId, SpanAttributes['weft.run.id'];
