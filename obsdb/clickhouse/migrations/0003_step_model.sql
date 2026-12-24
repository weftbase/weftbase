-- 0003 — a step's usage is its answering model's: a step_finish names it.
-- Records already stored name none.
ALTER TABLE weft_records ADD COLUMN IF NOT EXISTS Model LowCardinality(String) DEFAULT '';

ALTER TABLE weft_records_mv MODIFY QUERY
SELECT
    ProjectId, Env, TenantId,
    LogAttributes['weft.run.id'] AS RunId,
    LogAttributes['weft.record'] AS Kind,
    multiIf(LogAttributes['weft.event.pos'] != '', toInt64OrZero(LogAttributes['weft.event.pos']),
      LogAttributes['weft.messages.index'] != '', toInt64OrZero(LogAttributes['weft.messages.index']),
      LogAttributes['weft.request.index'] != '', toInt64OrZero(LogAttributes['weft.request.index']),
      LogAttributes['weft.prompt.index'] != '', toInt64OrZero(LogAttributes['weft.prompt.index']),
      LogAttributes['weft.tools.index'] != '', toInt64OrZero(LogAttributes['weft.tools.index']),
      LogAttributes['weft.raw.index'] != '', toInt64OrZero(LogAttributes['weft.raw.index']), -1) AS Pos,
    Timestamp AS Time,
    TraceId AS TraceId,
    SpanId AS SpanId,
    LogAttributes['weft.event.type'] AS EventType,
    if(LogAttributes['weft.step.index'] != '', toInt32OrZero(LogAttributes['weft.step.index']), -1) AS Step,
    LogAttributes['weft.messages.reason'] AS Reason,
    toInt8(LogAttributes['weft.messages.input'] = 'true') AS Input,
    LogAttributes['weft.content'] AS Content,
    toInt64OrZero(LogAttributes['weft.content.truncated_bytes']) AS TruncatedBytes,
    LogAttributes['weft.system.hash'] AS SystemHash,
    LogAttributes['weft.catalog.hash'] AS CatalogHash,
    if(LogAttributes['weft.session.id'] = '', '', LogAttributes['weft.session.namespace']) AS Namespace,
    LogAttributes['weft.session.id'] AS SessionId,
    multiIf(LogAttributes['weft.session.id'] = '', '', toInt32OrZero(LogAttributes['weft.turn']) > 0 AND TraceId != '', TraceId, LogAttributes['weft.run.id']) AS TurnKey,
    LogAttributes['weft.session.public_id'] AS PublicId,
    LogAttributes['gen_ai.agent.name'] AS Agent,
    toInt32OrZero(LogAttributes['weft.turn']) AS Turn,
    Body AS Body,
    LogAttributes['gen_ai.response.model'] AS Model
FROM otel_logs
WHERE LogAttributes['weft.record'] IN ('event', 'messages', 'request', 'prompt', 'tools', 'raw')
  AND LogAttributes['weft.run.id'] != '' AND ResourceAttributes['weft.record.v'] IN ('', '2')
  AND arrayAll(k -> length(LogAttributes[k]) <= 128, ['weft.session.id', 'weft.session.namespace'])
  AND arrayAll(k -> length(LogAttributes[k]) <= 1024, ['weft.run.id', 'weft.parent.run.id', 'weft.parent.call.id', 'weft.caller.run.id', 'weft.caller.call.id',
    'weft.forked_from', 'weft.resumed_from', 'weft.session.public_id', 'weft.session.parent'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(LogAttributes[k]) BETWEEN 0 AND 50000, 1), ['weft.step.index', 'weft.run.steps'])
  AND arrayAll(k -> ifNull(toFloat64OrNull(LogAttributes[k]) BETWEEN 0 AND 2147483647, 1), ['weft.turn', 'weft.tool.seq', 'weft.run.pending'])
  AND (LogAttributes['weft.event.type'] != 'run_finish' OR JSONExtractFloat(Body, 'steps') BETWEEN 0 AND 50000);
