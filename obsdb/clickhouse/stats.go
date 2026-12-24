package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// The aggregates (obsdb.Aggregator): native GROUP BY over otel_traces
// and the collapsed weft_runs rows, no rollup table — the columnar scan
// is the rollup. Every number is the
// record contract's rule restated over the collector's string-valued
// SpanAttributes map (statsSpans), the rules SQLite's span_stats
// derivation (obsdb/sqlite stats.go) computes at ingest; the
// conformance suite holds the two backends to equal answers,
// percentiles included (both nearest-rank, exact).
//
// One Stats runs on a connection of its own, over temporary tables: the
// runs it counts are read once (sr), not again in every statement that
// names them.

var _ obsdb.Aggregator = (*DB)(nil)

// statsRunsSQL makes sr: runsInner's list (every RunQuery filter, the
// retention cut) started in the window, the status filter, each run with
// its bucket rb and, of a run-level query, its group rkey; for
// error_type the failed runs alone. ropen, rended and what rtokens says
// are obsdb.UnknownRuns': the run may still report its usage, or never
// did. Its columns are r-prefixed: ClickHouse aliases are query-global,
// and the list's own aliases (max(Agent) AS Agent, …) must not meet the
// spans' columns.
func statsRunsSQL(q obsdb.StatsQuery, names linkNames, buckets int, width time.Duration, now time.Time, cut runsCut) (string, []any) {
	rq := q.RunQuery
	rq.Before, rq.BeforeID = time.Time{}, ""
	inner, innerArgs := runsInner(rq, names, cut)
	conds := []string{"toUnixTimestamp64Nano(Started) >= ?", "toUnixTimestamp64Nano(Started) < ?"}
	condArgs := []any{q.Since.UnixNano(), q.Until.UnixNano()}
	if sc, sa := statusConds(rq.Status, now, cut); len(sc) > 0 {
		conds = append(conds, sc...)
		condArgs = append(condArgs, sa...)
	}
	const cancelled = "ErrorType = '" + obsdb.ErrorTypeCancelled + "'"
	if q.By == obsdb.StatsByErrorType || q.Status == obsdb.StatusFailed {
		conds = append(conds, "Failed = 1 AND NOT "+cancelled)
	}
	if q.Status == obsdb.StatusSucceeded {
		conds = append(conds, "(Pending = 0 OR RunId IN ("+resumedFromSet(cut)+"))")
	}
	key := map[obsdb.StatsBy]string{obsdb.StatsByAgent: "Agent", obsdb.StatsByErrorType: "ErrorType", obsdb.StatsByModel: "Model"}[q.By]
	if key == "" {
		key = "''"
	}
	args := []any{int64(buckets - 1), q.Since.UnixNano(), int64(width)}
	args = append(args, innerArgs...)
	args = append(args, condArgs...)
	return `CREATE TEMPORARY TABLE sr ENGINE = Memory AS SELECT RunId AS rid, ` + key + ` AS rkey, toInt64(Failed = 1 AND NOT ` + cancelled + `) AS rfailed,
		toInt64(Failed = 1 AND ` + cancelled + `) AS rcancelled, toUnixTimestamp64Nano(Started) AS rstart, Finished AS rfin,
		TraceID AS rtrace, ifNull(FirstStep, -1) AS rfirst,
		SessionID != '' AND Turn > 0 AND TraceID != '' AND rfirst >= 0 AND ParentRunID = '' AND CallerRunID = '' AS rstep,
		Derived AS rderived, Provider AS rprovider, Model AS rmodel,
		InputTokens AS rIn, OutputTokens AS rOut, CachedInputTokens AS rCached, CacheWriteTokens AS rCacheWrite, ReasoningTokens AS rReasoning,
		` + openSQL(now) + ` AS ropen, ` + endedSQL + ` AS rended, CalledSubagent AS rsub,
		least(?, intDiv(toUnixTimestamp64Nano(Started) - ?, ?)) AS rb
		FROM (` + inner + `) WHERE ` + strings.Join(conds, " AND "), args
}

// openSQL is whether a collapsed run may still report its usage
// (obsdb.StatusRunning); endedSQL, of one that may not, whether it ended
// without one.
func openSQL(now time.Time) string {
	return fmt.Sprintf("(Failed = 0 AND FinishedOK = 0 AND RootEnded = 0 AND toUnixTimestamp64Nano(LastSeen) >= %d)", now.Add(-obsdb.InterruptedAfter).UnixNano())
}

const endedSQL = `(Finished IS NULL OR Derived = 1 AND InputTokens + OutputTokens = 0)`

// shortSQL are the runs of table — its id, tokens and derived columns
// named — that reported more than their stored calls and children come to
// (turns.Spend), none of which still may.
func shortSQL(table, id, tokens, derived string, cut runsCut) string {
	ids := "SELECT " + id + " FROM " + table
	return `SELECT ` + id + ` FROM ` + table + ` LEFT JOIN (` + spentSQL(ids, cut) + `) AS u ON u.uId = ` + id + `
		WHERE ` + derived + ` = 0 AND ` + tokens + ` > u.tIn + u.tOut AND ` + id + ` NOT IN (SELECT kParent FROM (` + heldSQL(ids, cut) + `) WHERE kFin IS NULL)`
}

// statsAsked makes asked, the ids the Subagent children and the calls of
// sr's runs name: the run's own and, for a session's step, those of the
// calls that are its (turns.Asked), each good in the run's trace alone.
// Of a step tried twice they are the attempt's that was answered. A fork
// made while a call waited runs the call, in a trace of its own that has
// no run of the step that asked: it is of the next run of that trace, the
// one that read its result. The ASOF join finds that run in step order,
// for each session of the trace.
const statsAsked = `CREATE TEMPORARY TABLE asked ENGINE = Memory AS WITH steps AS (
		SELECT otrace, ons, osession, ofirst, argMax(oid, (osteps > 0, ostart, oid)) AS aid
		FROM (SELECT o.RunId AS oid, max(o.TraceID) AS otrace, toInt64(ifNull(min(o.FirstStep), -1)) AS ofirst, max(o.Namespace) AS ons, max(o.SessionID) AS osession,
				min(o.Started) AS ostart, greatest(max(o.Steps), max(o.StepEnd) - ifNull(min(o.FirstStep), 0)) AS osteps, max(o.Turn) AS oturn, max(o.ParentRunID) AS oparent, max(o.CallerRunID) AS ocaller
				FROM weft_runs AS o WHERE o.RunId IN (SELECT p.RunId FROM weft_runs AS p WHERE p.TraceID IN (SELECT rtrace FROM sr WHERE rstep))
				GROUP BY o.RunId HAVING max(o.IsRun) = 1 AND osession != '' AND oturn > 0 AND oparent = '' AND ocaller = '')
		WHERE ofirst >= 0 GROUP BY otrace, ons, osession, ofirst)
	SELECT rid, rkey, rfailed, rcancelled, rb, rid AS askedId, '' AS askedTrace FROM sr
	UNION ALL SELECT DISTINCT w.rid, w.rkey, w.rfailed, w.rcancelled, w.rb, a.cRun, a.cTrace FROM (
		SELECT c.cRun AS cRun, c.cTrace AS cTrace, s.aid AS aid
		FROM (SELECT cTrace, cRun, cStep, n.ons AS cns, n.osession AS csession
			FROM (SELECT DISTINCT TraceId AS cTrace, RunId AS cRun, ifNull(toInt64OrNull(SpanAttributes['weft.step.index']), -1) AS cStep
				FROM otel_traces WHERE TraceId IN (SELECT rtrace FROM sr WHERE rstep) AND RunId != '' AND (` + statsOp + `) = 'execute_tool' AND cStep >= 0
				AND RunId NOT IN (SELECT n.RunId FROM weft_runs AS n WHERE n.IsRun = 1)) AS c
			INNER JOIN (SELECT DISTINCT otrace, ons, osession FROM steps) AS n ON n.otrace = c.cTrace) AS c
		ASOF INNER JOIN steps AS s ON s.otrace = c.cTrace AND s.ons = c.cns AND s.osession = c.csession AND s.ofirst >= c.cStep) AS a
	INNER JOIN (SELECT * FROM sr WHERE rstep) AS w ON w.rid = a.aid`

// statsOp is a span's operation: gen_ai.operation.name, else its
// name's prefix — SQLite's spanStatsOp.
const statsOp = `multiIf(SpanAttributes['gen_ai.operation.name'] != '', SpanAttributes['gen_ai.operation.name'],
	startsWith(SpanName, 'invoke_agent'), 'invoke_agent', startsWith(SpanName, 'chat'), 'chat',
	startsWith(SpanName, 'execute_tool'), 'execute_tool', '')`

// statsChatInt is an integer attribute of a chat span, 0 on any other.
func statsChatInt(key string) string {
	return `if(sOp = 'chat', toInt64OrZero(SpanAttributes['` + key + `']), 0)`
}

// statsSpans is SQLite's span_stats derivation over otel_traces, for
// the spans under the ids that ids selects: one row per (trace, span) — a
// retried batch's duplicate read once — of each invoke_agent, chat and
// execute_tool span with a run id, never a call a resume denied (weft.tool.denied); a
// chat span's attempts its attempt children's highest
// weft.attempt.index (1 without; obsdb.AttemptIndex's rule: decimal
// digits, anything else no index), its provider and model those that
// answered it (SQLite's answeredBy). cond narrows the spans.
func statsSpans(ids, cond string) string {
	const index = `if(match(SpanAttributes['weft.attempt.index'], '^[0-9]+$'), toInt64OrZero(SpanAttributes['weft.attempt.index']), toInt64(0))`
	const got = `SpanAttributes['gen_ai.response.model'] != '' AND StatusCode NOT IN ('Error', 'STATUS_CODE_ERROR')`
	return `SELECT sTrace, sSpan, sRun, sOp, sName, if(sOp = 'chat' AND a.aProvider != '', a.aProvider, sAsked) AS sProvider,
		multiIf(sOp != 'chat', sRequested, sResponse != '', sResponse, a.aModel != '', a.aModel, sRequested) AS sModel, sStep, sDur, sTTFT,
		if(sOp = 'chat', greatest(toInt64(1), a.aMax), toInt64(1)) AS sAttempts, sFailed, sDenied,
		sIn, sOut, sCached, sCacheWrite, sReasoning
	FROM (SELECT TraceId AS sTrace, SpanId AS sSpan, RunId AS sRun, ` + statsOp + ` AS sOp,
		multiIf(sOp = 'invoke_agent', SpanAttributes['gen_ai.agent.name'], sOp = 'execute_tool', SpanAttributes['gen_ai.tool.name'],
			SpanAttributes['gen_ai.request.model']) AS sName,
		SpanAttributes['gen_ai.provider.name'] AS sAsked, SpanAttributes['gen_ai.request.model'] AS sRequested, SpanAttributes['gen_ai.response.model'] AS sResponse,
		ifNull(toInt64OrNull(SpanAttributes['weft.step.index']), toInt64(-1)) AS sStep,
		Duration / 1e6 AS sDur,
		if(sOp = 'chat', toFloat64OrNull(SpanAttributes['weft.ttft_ms']), NULL) AS sTTFT,
		StatusCode IN ('Error', 'STATUS_CODE_ERROR') AS sIsErr, SpanAttributes['error.type'] AS sEt,
		toInt64(sIsErr AND NOT (sOp = 'execute_tool' AND sEt IN ('DENIED', 'RETRY', 'context.Canceled', 'context.DeadlineExceeded'))) AS sFailed,
		multiIf(sOp = 'invoke_agent', greatest(toInt64OrZero(SpanAttributes['weft.run.denied']), toInt64(0)),
			sOp = 'execute_tool', toInt64(sIsErr AND sEt = 'DENIED'), toInt64(0)) AS sDenied,
		` + statsChatInt("gen_ai.usage.input_tokens") + ` AS sIn,
		` + statsChatInt("gen_ai.usage.output_tokens") + ` AS sOut,
		` + statsChatInt("gen_ai.usage.cache_read.input_tokens") + ` AS sCached,
		` + statsChatInt("gen_ai.usage.cache_creation.input_tokens") + ` AS sCacheWrite,
		` + statsChatInt("gen_ai.usage.reasoning.output_tokens") + ` AS sReasoning
		FROM otel_traces
		WHERE RunId != '' AND RunId IN (` + ids + `)
			AND sOp IN ('invoke_agent', 'chat', 'execute_tool')
			AND NOT (sOp = 'execute_tool' AND SpanAttributes['weft.tool.denied'] = 'true')
			AND NOT (sOp = 'execute_tool' AND SpanAttributes['weft.tool.pending'] = 'true')
			` + cond + `
		LIMIT 1 BY TraceId, SpanId) AS s
	LEFT JOIN (SELECT TraceId AS aTrace, ParentSpanId AS aParent, max(` + index + `) AS aMax,
			argMaxIf(SpanAttributes['gen_ai.provider.name'], ` + index + `, ` + got + `) AS aProvider, argMaxIf(SpanAttributes['gen_ai.response.model'], ` + index + `, ` + got + `) AS aModel
		FROM otel_traces WHERE SpanName = 'attempt' AND RunId IN (` + ids + `)
		GROUP BY TraceId, ParentSpanId) AS a ON a.aTrace = s.sTrace AND a.aParent = s.sSpan`
}

// statsBelow makes below, what by=agent's delegated figures are of
// (obsdb.StatsGroup): each group's (bKey) Subagent descendants — a run id
// with a '/', its ancestors the ids cut at every <step>/<call> pair, one
// of which asked holds — whose own agent is another, with the trace they
// count in ("" any). SQLite reads the same set as an id range below each
// run. The descendant is held to the query's scope, its own run row to
// the public id (pub) and every meta pair (RunQuery.Meta's rule over the
// collapsed row: a tag filter never sums an untagged child), and
// under a scope a descendant with an out-of-scope run between it and
// the group's run is left out with that run's subtree — the tree's
// rule, the run document's hidden children: the out-of-scope
// descendant rows under the group runs' roots — whenever they started:
// an intermediate started before the window still hides its subtree, as
// SQLite's unbounded read does, and another tenant's
// children on a shared database are never gathered — whose ids none of
// dAnc's intermediates (longer than the group's run) may be. Both reads
// are bounded to the group runs' root prefixes (a descendant's id starts
// with its root's, then '/'), never every child run of the database.
// Binds: statsBelowArgs.
func statsBelow(pub string, meta map[string]string, now time.Time, cut runsCut) string {
	const roots = `position(RunId, '/') > 0 AND splitByChar('/', RunId)[1] IN (SELECT splitByChar('/', askedId)[1] FROM asked)`
	in := "1 = 1"
	if pub != "" {
		in += " AND max(PublicID) = ?"
	}
	for range meta {
		in += " AND JSONHas(" + metaUnion + ", ?) AND JSONExtractString(" + metaUnion + ", ?) = ?"
	}
	between := ""
	if pub != "" || len(meta) > 0 {
		between = ` AND NOT hasAny(arrayFilter(a -> length(a) > length(d.dParent), d.dAnc),
		(SELECT groupArray(RunId) FROM (SELECT RunId FROM weft_runs WHERE ` + roots + ` GROUP BY RunId HAVING NOT (` + in + `))))`
	}
	return `CREATE TEMPORARY TABLE below ENGINE = Memory AS SELECT DISTINCT r.rkey AS bKey, d.RunId AS bRun, r.askedTrace AS bTrace, d.TraceID AS bRunTrace,
		d.dOpen AS bOpen, d.dEnded AS bEnded, d.InputTokens + d.OutputTokens AS bTokens, d.Derived AS bDerived
	FROM (SELECT *, ` + openSQL(now) + ` AS dOpen, ` + endedSQL + ` AS dEnded,
			arrayMap(i -> arrayStringConcat(arraySlice(splitByChar('/', RunId), 1, i), '/'), range(1, length(splitByChar('/', RunId)), 2)) AS dAnc, dParent
		FROM (SELECT RunId, max(Agent) AS Agent, max(TraceID) AS TraceID, max(Failed) AS Failed, max(FinishedOK) AS FinishedOK, max(RootEnded) AS RootEnded,
			max(LastSeen) AS LastSeen, max(Finished) AS Finished, max(Derived) AS Derived, max(InputTokens) AS InputTokens, max(OutputTokens) AS OutputTokens
			FROM weft_runs WHERE ` + roots + ` GROUP BY RunId HAVING max(IsRun) = 1 AND ` + in + `) ARRAY JOIN dAnc AS dParent) AS d
	INNER JOIN asked AS r ON d.dParent = r.askedId
	WHERE d.Agent != r.rkey` + cut.over("d.LastSeen") + between
}

// statsBelowArgs is statsBelow's binds: the scope — the public id when
// set, the meta pairs (key, key, value each, in key order) — and, under
// one, the scope again for the intermediates.
func statsBelowArgs(pub string, meta map[string]string) []any {
	var scope []any
	if pub != "" {
		scope = append(scope, pub)
	}
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		scope = append(scope, k, k, meta[k])
	}
	return slices.Concat(scope, scope)
}

// sinceStart binds a window's start.
const sinceStart = `AND Timestamp >= fromUnixTimestamp64Nano(?)`

// statsDelegated is each group's descendants' model calls, each once.
// Binds: the window's start.
func statsDelegated() string {
	return `SELECT DISTINCT b.bKey AS k, d.sTrace, d.sSpan, d.sRun, d.sProvider, d.sModel, d.sIn, d.sOut, d.sCached, d.sCacheWrite, d.sReasoning
	FROM (` + statsSpans(`SELECT bRun FROM below`, sinceStart) + `) AS d INNER JOIN below AS b ON b.bRun = d.sRun
	WHERE d.sOp = 'chat' AND (b.bTrace = '' OR b.bTrace = d.sTrace)`
}

// statsKeyCH is the group key's column and the span op a span-level
// query reads ("" for the run-level ones).
func statsKeyCH(by obsdb.StatsBy) (key, op string) {
	switch by {
	case obsdb.StatsByAgent, obsdb.StatsByErrorType, obsdb.StatsByTotal:
		return "rkey", ""
	case obsdb.StatsByModel:
		return "sModel", "chat"
	case obsdb.StatsByTool:
		return "sName", "execute_tool"
	default: // step
		return "toString(sStep)", "chat"
	}
}

// statsPercentiles wraps a (k, v) value query in obsdb.PercentileRank's
// nearest-rank percentiles per k: k, n, p50, p95 — the sorted values'
// elements at ⌈p·n/100⌉, SQLite's ROW_NUMBER rank exactly.
func statsPercentiles(values string) string {
	return `SELECT k, toInt64(count()),
		toFloat64(arrayElement(arraySort(groupArray(v)), intDiv(count() * 50 + 99, 100))),
		toFloat64(arrayElement(arraySort(groupArray(v)), intDiv(count() * 95 + 99, 100)))
	FROM (` + values + `) GROUP BY k`
}

// Stats answers obsdb.Aggregator.
func (d *DB) Stats(ctx context.Context, q obsdb.StatsQuery) (_ obsdb.StatsPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.StatsPage{}, err
	}
	defer d.closedErr(&err)
	buckets, width, err := obsdb.CheckStats(q)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	cut := d.runsCut(ctx) // one instant for every statement below
	names, err := d.linkNames(ctx, q.RunQuery, cut)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	// The sessions are folded beside the statements, on the pool: either
	// half is most of a large window's time.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var counted obsdb.StatsTurns
	folded := make(chan error, 1)
	go func() {
		src := d.sessions(ctx)
		var err error
		counted, err = turns.Stats(ctx, src, q, src.now)
		folded <- err
	}()
	// database/sql, for its Conn: the driver's own pool may answer the next
	// statement on a new connection, however few it is allowed.
	pool := ch.OpenDB(d.options)
	defer func() { _ = pool.Close() }() // the connection and its temporary tables with it
	conn, err := pool.Conn(ctx)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	defer func() { _ = conn.Close() }()
	now := time.Now()
	runs, rargs := statsRunsSQL(q, names, buckets, width, now, cut)
	if _, err := conn.ExecContext(ctx, runs, rargs...); err != nil {
		return obsdb.StatsPage{}, err
	}
	key, op := statsKeyCH(q.By)
	// The runs with the spans of their work: their own, for a tool also
	// the calls a session's step asked for.
	joined := `SELECT * FROM (` + statsSpans(`SELECT rid FROM sr`, sinceStart) + `) AS s INNER JOIN sr AS r ON s.sRun = r.rid`
	if q.By == obsdb.StatsByTool || q.By == obsdb.StatsByAgent {
		if _, err := conn.ExecContext(ctx, statsAsked); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	if op == "execute_tool" {
		joined = `SELECT * FROM (` + statsSpans(`SELECT askedId FROM asked`, sinceStart) + `) AS s INNER JOIN asked AS r ON s.sRun = r.askedId
			WHERE r.askedTrace = '' OR r.askedTrace = s.sTrace`
	}
	jargs := []any{q.Since.UnixNano()}

	var cells []obsdb.StatsCell
	var models []obsdb.StatsModelPart
	pcts := map[string]*obsdb.StatsPercentiles{}
	pct := func(k string) *obsdb.StatsPercentiles {
		if pcts[k] == nil {
			pcts[k] = &obsdb.StatsPercentiles{Key: k}
		}
		return pcts[k]
	}
	query := func(stmt string, args []any, scan func(*sql.Rows) error) error {
		rows, err := conn.QueryContext(ctx, stmt, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	cell := func(rows *sql.Rows, c *obsdb.StatsCell, rest ...any) error {
		var b int64
		if err := rows.Scan(append([]any{&c.Key, &b}, rest...)...); err != nil {
			return err
		}
		c.Bucket = int(b)
		return nil
	}
	if op == "" {
		if err := query(`SELECT `+key+`, rb, toInt64(count()), toInt64(sum(rfailed)), toInt64(sum(rcancelled)) FROM sr GROUP BY `+key+`, rb`, nil,
			func(rows *sql.Rows) error {
				var c obsdb.StatsCell
				if err := cell(rows, &c, &c.Runs, &c.Failed, &c.Cancelled); err != nil {
					return err
				}
				cells = append(cells, c)
				return nil
			}); err != nil {
			return obsdb.StatsPage{}, err
		}
		if err := query(`SELECT `+key+`, rb, toInt64(countIf(sOp = 'chat')), toInt64(countIf(sOp = 'chat' AND sFailed = 1)),
			toInt64(countIf(sOp = 'chat' AND sAttempts > 1)), toInt64(sum(sDenied))
			FROM (`+joined+`) GROUP BY `+key+`, rb`, jargs, func(rows *sql.Rows) error {
			var c obsdb.StatsCell
			if err := cell(rows, &c, &c.Calls, &c.FailedCalls, &c.Retried, &c.Denials); err != nil {
				return err
			}
			cells = append(cells, c)
			return nil
		}); err != nil {
			return obsdb.StatsPage{}, err
		}
	} else {
		if err := query(`SELECT `+key+`, rb, toInt64(uniqExact(rid)), toInt64(uniqExactIf(rid, rfailed = 1)), toInt64(uniqExactIf(rid, rcancelled = 1)),
			toInt64(count()), toInt64(sum(sFailed)), toInt64(countIf(sAttempts > 1)), toInt64(sum(sDenied))
			FROM (`+joined+`) WHERE sOp = ? GROUP BY `+key+`, rb`, append(append([]any{}, jargs...), op),
			func(rows *sql.Rows) error {
				var c obsdb.StatsCell
				if err := cell(rows, &c, &c.Runs, &c.Failed, &c.Cancelled, &c.Calls, &c.FailedCalls, &c.Retried, &c.Denials); err != nil {
					return err
				}
				cells = append(cells, c)
				return nil
			}); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	// The usage, by model: the calls', and a derived run's own.
	usage := func(stmt string, args []any) error {
		return query(stmt, args, func(rows *sql.Rows) error {
			var m obsdb.StatsModelPart
			var b int64
			u := &m.Usage
			if err := rows.Scan(&m.Key, &b, &m.Provider, &m.Model, &u.InputTokens, &u.OutputTokens,
				&u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
				return err
			}
			m.Bucket = int(b)
			models = append(models, m)
			return nil
		})
	}
	if q.By != obsdb.StatsByTool {
		if err := usage(`SELECT `+key+` AS k, rb, sProvider, sModel, toInt64(sum(sIn)), toInt64(sum(sOut)), toInt64(sum(sCached)),
			toInt64(sum(sCacheWrite)), toInt64(sum(sReasoning)) FROM (`+joined+`) WHERE sOp = 'chat' GROUP BY k, rb, sProvider, sModel`, jargs); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	if op == "" || q.By == obsdb.StatsByModel {
		if err := usage(`SELECT rkey AS k, rb, rprovider, rmodel, toInt64(sum(rIn)), toInt64(sum(rOut)),
			toInt64(sum(rCached)), toInt64(sum(rCacheWrite)), toInt64(sum(rReasoning)) FROM sr WHERE rderived = 1 GROUP BY k, rb, rprovider, rmodel`, nil); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	if op == "" || q.By == obsdb.StatsByModel {
		// The runs whose usage is not known (turns.Unknown).
		if err := query(`SELECT rkey, rb, toInt64(countIf(ropen)), toInt64(countIf(NOT ropen AND rended)), toInt64(countIf(rshort AND NOT rsub)), toInt64(countIf(rshort AND rsub))
			FROM (SELECT rkey, rb, ropen, rended, rsub, rid IN (`+shortSQL("sr", "rid", "rIn + rOut", "rderived", cut)+`) AND rfin IS NOT NULL AS rshort FROM sr)
			WHERE (ropen OR rended OR rshort) AND (? OR rkey != '') GROUP BY rkey, rb`, []any{op == ""}, func(rows *sql.Rows) error {
			var c obsdb.StatsCell
			var open, ended, calls, child int64
			if err := cell(rows, &c, &open, &ended, &calls, &child); err != nil {
				return err
			}
			cells = append(cells, turns.Unknown(q.By, c, open, ended, calls, child))
			return nil
		}); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	if q.By == obsdb.StatsByAgent {
		if _, err := conn.ExecContext(ctx, statsBelow(q.PublicID, q.Meta, now, cut), statsBelowArgs(q.PublicID, q.Meta)...); err != nil {
			return obsdb.StatsPage{}, err
		}
		if err := query(`SELECT bKey, toInt64(uniqExactIf(bRun, bOpen)), toInt64(uniqExactIf(bRun, NOT bOpen)) FROM below
			WHERE (bTrace = '' OR bTrace = bRunTrace) AND (bOpen OR bEnded OR bRun IN (`+shortSQL("below", "bRun", "bTokens", "bDerived", cut)+`)) GROUP BY bKey`, nil,
			func(rows *sql.Rows) error {
				var c obsdb.StatsCell
				if err := rows.Scan(&c.Key, &c.DelegatedUnknown.Open, &c.DelegatedUnknown.Unreported); err != nil {
					return err
				}
				cells = append(cells, c)
				return nil
			}); err != nil {
			return obsdb.StatsPage{}, err
		}
		if err := query(`SELECT k, sProvider, sModel, toInt64(sum(sIn)), toInt64(sum(sOut)), toInt64(sum(sCached)),
			toInt64(sum(sCacheWrite)), toInt64(sum(sReasoning)) FROM (`+statsDelegated()+`) GROUP BY k, sProvider, sModel`, jargs,
			func(rows *sql.Rows) error {
				m := obsdb.StatsModelPart{Delegated: true}
				u := &m.Usage
				if err := rows.Scan(&m.Key, &m.Provider, &m.Model, &u.InputTokens, &u.OutputTokens,
					&u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
					return err
				}
				models = append(models, m)
				return nil
			}); err != nil {
			return obsdb.StatsPage{}, err
		}
		if err := query(`SELECT k, toInt64(uniqExact(sRun)) FROM (`+statsDelegated()+`) GROUP BY k`, jargs, func(rows *sql.Rows) error {
			var c obsdb.StatsCell
			if err := rows.Scan(&c.Key, &c.DelegatedRuns); err != nil {
				return err
			}
			cells = append(cells, c)
			return nil
		}); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	scanPct := func(set func(*obsdb.StatsPercentiles, obsdb.Percentiles)) func(*sql.Rows) error {
		return func(rows *sql.Rows) error {
			var k string
			var p obsdb.Percentiles
			if err := rows.Scan(&k, &p.N, &p.P50, &p.P95); err != nil {
				return err
			}
			set(pct(k), p)
			return nil
		}
	}
	durations, dargs := `SELECT `+key+` AS k, (toUnixTimestamp64Nano(assumeNotNull(rfin)) - rstart) / 1e6 AS v
		FROM sr WHERE rfin IS NOT NULL`, []any(nil)
	if op != "" {
		durations = `SELECT ` + key + ` AS k, sDur AS v FROM (` + joined + `) WHERE sOp = ?`
		dargs = append(append([]any{}, jargs...), op)
	}
	if err := query(statsPercentiles(durations), dargs, scanPct(func(s *obsdb.StatsPercentiles, p obsdb.Percentiles) { s.Duration = p })); err != nil {
		return obsdb.StatsPage{}, err
	}
	if q.By != obsdb.StatsByTool {
		ttft := `SELECT ` + key + ` AS k, assumeNotNull(sTTFT) AS v FROM (` + joined + `) WHERE sOp = 'chat' AND sTTFT IS NOT NULL`
		if err := query(statsPercentiles(ttft), jargs, scanPct(func(s *obsdb.StatsPercentiles, p obsdb.Percentiles) { s.TTFT = p })); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	list := make([]obsdb.StatsPercentiles, 0, len(pcts))
	for _, p := range pcts {
		list = append(list, *p)
	}
	if err := <-folded; err != nil {
		return obsdb.StatsPage{}, err
	}
	return obsdb.BuildStats(q, cells, models, list, counted), nil
}

// ErrorCounts answers obsdb.Aggregator over Search's match.
func (d *DB) ErrorCounts(ctx context.Context, q obsdb.SearchQuery) (_ []obsdb.ErrorCount, _ bool, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, false, err
	}
	defer d.closedErr(&err)
	from, args, where, condArgs, err := d.searchFrom(ctx, q, time.Now(), d.runsCut(ctx))
	if err != nil {
		return nil, false, err
	}
	all := append(append(append([]any{}, args...), condArgs...), obsdb.MaxErrorTexts+1)
	rows, err := d.conn.Query(ctx, `SELECT Err, toInt64(count()) AS n FROM `+from+` WHERE `+where+` AND Err != ''
		GROUP BY Err ORDER BY n DESC, Err LIMIT ?`, all...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []obsdb.ErrorCount
	for rows.Next() {
		var c obsdb.ErrorCount
		if err := rows.Scan(&c.Err, &c.Count); err != nil {
			return nil, false, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	capped := len(out) > obsdb.MaxErrorTexts
	if capped {
		out = out[:obsdb.MaxErrorTexts]
	}
	return out, capped, nil
}
