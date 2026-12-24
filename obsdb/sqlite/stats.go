package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// The aggregates (obsdb.Aggregator) over the
// span_stats rollup (migration 0023): Stats joins the runs a query
// keeps — runWhere, the /v1/runs filters, the window on started_ns —
// to their rollup rows and lets SQLite group them; ErrorCounts groups
// the search match's error texts. The record contract's numbers are
// computed in SQL once, at ingest (spanStatsInsert), never parsed out
// of an attribute JSON at read.

var _ obsdb.Aggregator = (*DB)(nil)

// spanStatsOp is a span's operation in SQL: its gen_ai.operation.name
// when set, else its name's prefix (a weft span always sets the
// attribute; the prefix is ClickHouse's fallback too).
const spanStatsOp = `COALESCE(NULLIF(json_extract(attrs, '$."gen_ai.operation.name"'), ''),
	CASE WHEN substr(name, 1, 12) = 'invoke_agent' THEN 'invoke_agent'
	WHEN substr(name, 1, 4) = 'chat' THEN 'chat'
	WHEN substr(name, 1, 12) = 'execute_tool' THEN 'execute_tool' ELSE '' END)`

// chatInt is an integer attribute of a chat span, 0 on any other.
func chatInt(key string) string {
	return `CASE WHEN op = 'chat' THEN COALESCE(CAST(json_extract(attrs, '$."` + key + `"') AS INTEGER), 0) ELSE 0 END`
}

// attemptIndexSQL is an attempt span's weft.attempt.index the one way
// every reader reads it (obsdb.AttemptIndex): a JSON integer, or a
// string of decimal digits — the spelling a collector's stringified
// attributes carry, which ClickHouse reads — else NULL (no index). The
// subquery reads it through spans_attempt (0023), named: without
// ANALYZE the planner scans the whole trace for every chat span.
const attemptIndexSQL = `CASE json_type(a.attrs, '$."weft.attempt.index"')
	WHEN 'integer' THEN json_extract(a.attrs, '$."weft.attempt.index"')
	WHEN 'text' THEN CASE WHEN json_extract(a.attrs, '$."weft.attempt.index"') GLOB '[0-9]*'
		AND json_extract(a.attrs, '$."weft.attempt.index"') NOT GLOB '*[^0-9]*'
		THEN CAST(json_extract(a.attrs, '$."weft.attempt.index"') AS INTEGER) END END`

// answeredBy are a chat span's provider and model as columns of its row
// of x: those that answered it (the model its span names; the provider,
// which it does not, of its last attempt that got an answer), else those
// it asked. attempt is a column of that attempt.
var answeredBy = func() string {
	attempt := func(key string) string {
		return `(SELECT NULLIF(json_extract(a.attrs, '$."` + key + `"'), '') FROM spans AS a INDEXED BY spans_attempt
			WHERE a.trace_id = x.trace_id AND a.parent_span_id = x.span_id AND a.name = 'attempt' AND a.status_code <> 2
				AND json_extract(a.attrs, '$."gen_ai.response.model"') <> '' ORDER BY ` + attemptIndexSQL + ` DESC LIMIT 1)`
	}
	return `COALESCE(` + attempt("gen_ai.provider.name") + `, json_extract(x.attrs, '$."gen_ai.provider.name"'), '') AS provider,
		COALESCE(NULLIF(json_extract(x.attrs, '$."gen_ai.response.model"'), ''), ` + attempt("gen_ai.response.model") + `, json_extract(x.attrs, '$."gen_ai.request.model"'), '') AS model`
}()

// spanStatsInsert derives span_stats rows from the spans the filter
// keeps (a condition over spans' own columns, binds after it): the one
// derivation the writer runs, the row in the span's tenancy. The rules
// are span_stats' comment in 0001_init.sql; ClickHouse's
// statsSpans restates them over otel_traces, and the conformance suite
// pins both agree.
func spanStatsInsert(filter string) string {
	return `INSERT OR IGNORE INTO span_stats (project_id, env, tenant_id, trace_id, span_id, run_id, op, name, provider, model, step,
		start_ns, dur_ms, ttft_ms, attempts, failed, error_type, denied,
		input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens)
	SELECT project_id, env, tenant_id, trace_id, span_id, run_id, op,
		COALESCE(CASE op WHEN 'invoke_agent' THEN json_extract(attrs, '$."gen_ai.agent.name"')
			WHEN 'execute_tool' THEN json_extract(attrs, '$."gen_ai.tool.name"')
			ELSE json_extract(attrs, '$."gen_ai.request.model"') END, ''),
		` + answeredBy + `,
		step, start_ns, MAX(end_ns - start_ns, 0) / 1e6,
		CASE WHEN op = 'chat' THEN CAST(json_extract(attrs, '$."weft.ttft_ms"') AS REAL) END,
		CASE WHEN op = 'chat' THEN MAX(1, COALESCE((SELECT MAX(` + attemptIndexSQL + `)
			FROM spans AS a INDEXED BY spans_attempt
			WHERE a.trace_id = x.trace_id AND a.parent_span_id = x.span_id AND a.name = 'attempt'), 1)) ELSE 1 END,
		CASE WHEN status_code = 2 AND NOT (op = 'execute_tool' AND et IN ('DENIED', 'RETRY', 'context.Canceled', 'context.DeadlineExceeded'))
			THEN 1 ELSE 0 END,
		et,
		CASE op WHEN 'invoke_agent' THEN MAX(COALESCE(CAST(json_extract(attrs, '$."weft.run.denied"') AS INTEGER), 0), 0)
			WHEN 'execute_tool' THEN (status_code = 2 AND et = 'DENIED') ELSE 0 END,
		` + chatInt("gen_ai.usage.input_tokens") + `,
		` + chatInt("gen_ai.usage.output_tokens") + `,
		` + chatInt("gen_ai.usage.cache_read.input_tokens") + `,
		` + chatInt("gen_ai.usage.cache_creation.input_tokens") + `,
		` + chatInt("gen_ai.usage.reasoning.output_tokens") + `
	FROM (SELECT project_id, env, tenant_id, trace_id, span_id, run_id, name, step, start_ns, end_ns, status_code, attrs,
		` + spanStatsOp + ` AS op, COALESCE(json_extract(attrs, '$."error.type"'), '') AS et
		FROM spans WHERE ` + filter + `) AS x
	WHERE run_id <> '' AND op IN ('invoke_agent', 'chat', 'execute_tool')
		AND NOT (op = 'execute_tool' AND COALESCE(json_extract(attrs, '$."weft.tool.denied"'), 0) IN (1, 'true'))
		AND NOT (op = 'execute_tool' AND COALESCE(json_extract(attrs, '$."weft.tool.pending"'), 0) IN (1, 'true'))`
}

// spanStatWriter is the writer's half, one per Write: the rollup row
// of each span just stored (a no-op for a span the rollup skips) and —
// for an attempt span — its chat span's attempts raised to the
// attempt's index and who answered it, when the chat span's row is already
// there (stored first, its subqueries could not see this attempt). The statements are
// prepared once per Write, on first use: the INSERT … SELECT is long,
// and parsing it per span was most of a span's cost
// (BenchmarkSpanStatsIngest pins it).
type spanStatWriter struct {
	tx                        *sql.Tx
	insert, attempt, answered *sql.Stmt
}

// spanStatsWarn is the once-per-process WARN of a span_stats write
// that failed (writeSaved); a var so a test can reset it.
var spanStatsWarn sync.Once

// writeSaved is write inside a SAVEPOINT: on its failure the rollup's
// half is rolled back and the span — stored before it in the same
// transaction — is kept. The rollup is a derived index (rebuildable
// from spans), so a failure there must not lose the OTLP batch; it
// logs one WARN per process through slog's default logger. Only a
// failure of the savepoint itself is returned.
func (w *spanStatWriter) writeSaved(ctx context.Context, s obsdb.Span) error {
	if _, err := w.tx.ExecContext(ctx, `SAVEPOINT span_stats`); err != nil {
		return err
	}
	if err := w.write(ctx, s); err != nil {
		if _, rerr := w.tx.ExecContext(ctx, `ROLLBACK TO span_stats`); rerr != nil {
			return rerr
		}
		spanStatsWarn.Do(func() {
			slog.Default().WarnContext(ctx, "obsdb/sqlite: span_stats rollup write failed; the span is stored, the stats skip it (further failures are not logged)",
				"trace_id", s.TraceID, "span_id", s.SpanID, "error", err)
		})
	}
	_, err := w.tx.ExecContext(ctx, `RELEASE span_stats`)
	return err
}

func (w *spanStatWriter) write(ctx context.Context, s obsdb.Span) error {
	if w.insert == nil {
		st, err := w.tx.PrepareContext(ctx, spanStatsInsert(`trace_id = ? AND span_id = ?`))
		if err != nil {
			return err
		}
		w.insert = st
	}
	if _, err := w.insert.ExecContext(ctx, s.TraceID, s.SpanID); err != nil {
		return err
	}
	if s.Name != "attempt" || s.ParentSpanID == "" {
		return nil
	}
	if op, _ := s.Attrs["gen_ai.operation.name"].(string); op != "" {
		return nil
	}
	if attrString(s.Attrs, "gen_ai.response.model") != "" {
		if w.answered == nil {
			st, err := w.tx.PrepareContext(ctx, `UPDATE span_stats SET (provider, model) = (SELECT `+answeredBy+` FROM spans AS x
				WHERE x.trace_id = span_stats.trace_id AND x.span_id = span_stats.span_id) WHERE trace_id = ? AND span_id = ? AND op = 'chat'`)
			if err != nil {
				return err
			}
			w.answered = st
		}
		if _, err := w.answered.ExecContext(ctx, s.TraceID, s.ParentSpanID); err != nil {
			return err
		}
	}
	idx, ok := obsdb.AttemptIndex(s.Attrs)
	if !ok || idx <= 1 {
		return nil
	}
	if w.attempt == nil {
		st, err := w.tx.PrepareContext(ctx, `UPDATE span_stats SET attempts = MAX(attempts, ?)
			WHERE trace_id = ? AND span_id = ? AND op = 'chat'`)
		if err != nil {
			return err
		}
		w.attempt = st
	}
	_, err := w.attempt.ExecContext(ctx, idx, s.TraceID, s.ParentSpanID)
	return err
}

// close releases the prepared statements (before the commit).
func (w *spanStatWriter) close() {
	for _, st := range []*sql.Stmt{w.insert, w.attempt, w.answered} {
		if st != nil {
			_ = st.Close()
		}
	}
}

// statsRuns makes r, the runs q keeps (runWhere), started in the window,
// each with its bucket b; error_type keeps the failed runs alone. Stats
// reads it, and asked, work and below, many times: temporary tables of its one
// transaction, gone when that is rolled back.
func (d *DB) statsRuns(ctx context.Context, q obsdb.StatsQuery, buckets int, width time.Duration, now time.Time) (string, []any, error) {
	rq := q.RunQuery
	rq.Before, rq.BeforeID = time.Time{}, ""
	where, wargs, err := d.runFilter(ctx, rq, now)
	if err != nil {
		return "", nil, err
	}
	extra := ""
	if q.By == obsdb.StatsByErrorType || q.Status == obsdb.StatusFailed {
		extra = " AND failed = 1 AND error_type <> '" + obsdb.ErrorTypeCancelled + "'"
	}
	if q.Status == obsdb.StatusSucceeded {
		extra = " AND NOT (" + openPark + ")"
	}
	args := []any{buckets - 1, q.Since.UnixNano(), int64(width)}
	args = append(args, wargs...)
	args = append(args, q.Since.UnixNano(), q.Until.UnixNano())
	return `CREATE TEMP TABLE r AS SELECT run_id, agent, error_type, started_ns, finished_ns, trace_id, first_step, namespace, session_id,
		session_id <> '' AND turn > 0 AND trace_id <> '' AND first_step >= 0 AND parent_run_id = '' AND caller_run_id = '' AS is_step, steps > 0 AS answered,
		failed = 1 AND error_type <> '` + obsdb.ErrorTypeCancelled + `' AS failed, failed = 1 AND error_type = '` + obsdb.ErrorTypeCancelled + `' AS cancelled,
		derived, provider, model, input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens,
		called_subagent, ` + openSQL("runs", now) + ` AS open,
		MIN(?, (started_ns - ?) / ?) AS b FROM runs
		WHERE ` + where + ` AND started_ns >= ? AND started_ns < ?` + extra, args, nil
}

// statsAsked makes asked, the ids the Subagent children and the calls of
// r's runs name: the run's own and, for a session's step, those of the
// calls that are its, each good in the run's trace alone. A fork made
// while a call waited runs the call, in a trace of its own that has no run
// of the step that asked: it is of the next run of that trace, the one
// that read its result. So a run has the calls of the steps after the run
// before it: own is each step's run of the traces (of a step tried twice
// the attempt that was answered), after the step before it, in one pass in
// step order.
const statsAsked = `CREATE TEMP TABLE asked AS WITH own AS MATERIALIZED (
		SELECT run_id, LAG(first_step, 1, -1) OVER (PARTITION BY trace_id, namespace, session_id ORDER BY first_step) AS after FROM (
			SELECT o.run_id, o.trace_id, o.namespace, o.session_id, o.first_step, ROW_NUMBER() OVER (PARTITION BY o.trace_id, o.namespace, o.session_id, o.first_step
				ORDER BY o.steps > 0 DESC, o.started_ns DESC, o.run_id DESC) AS nth
			FROM (SELECT DISTINCT trace_id FROM r WHERE is_step) AS t CROSS JOIN runs AS o INDEXED BY runs_trace ON o.trace_id = t.trace_id AND o.first_step >= 0
			WHERE o.session_id <> '' AND o.turn > 0 AND o.parent_run_id = '' AND o.caller_run_id = '')
		WHERE nth = 1)
	SELECT run_id, agent, b, failed, cancelled, run_id AS id, '' AS trace_id FROM r
	UNION ALL SELECT DISTINCT r.run_id, r.agent, r.b, r.failed, r.cancelled, c.run_id, r.trace_id
	FROM r CROSS JOIN own ON own.run_id = r.run_id CROSS JOIN spans AS c INDEXED BY spans_step ON c.trace_id = r.trace_id AND c.step > own.after AND c.step <= r.first_step AND c.step >= 0
	WHERE r.is_step AND c.run_id <> '' AND NOT EXISTS (SELECT 1 FROM runs AS o WHERE o.run_id = c.run_id)`

// openSQL is whether the run row a may still report its usage
// (obsdb.StatusRunning).
func openSQL(a string, now time.Time) string {
	return fmt.Sprintf(`(%[1]s.failed = 0 AND %[1]s.finished_ok = 0 AND %[1]s.root_ended = 0 AND %[1]s.last_seen_ns >= %[2]d)`, a, now.Add(-obsdb.InterruptedAfter).UnixNano())
}

// unknownSQL is what else the row a says of a usage not known whole
// (obsdb.UnknownRuns): it ended without one, or reported more than its
// stored calls and children come to (turns.Spend), none of which still
// may. calls is the SQL of what its calls come to; the children are looked
// for only where the calls fall short.
func unknownSQL(a, calls string) (ended, short string) {
	const (
		used = `%[1]s.input_tokens + %[1]s.output_tokens`
		held = `FROM runs AS k INDEXED BY runs_started WHERE k.parent_run_id = %[1]s.run_id AND substr(k.run_id, 1, length(k.parent_run_id) + 1) = k.parent_run_id || '/'`
	)
	return fmt.Sprintf(`(%[1]s.finished_ns IS NULL OR %[1]s.derived AND `+used+` = 0)`, a),
		fmt.Sprintf(`(%[1]s.finished_ns IS NOT NULL AND NOT %[1]s.derived AND `+used+` > `+calls+`
			AND `+used+` > `+calls+` + (SELECT COALESCE(SUM(k.input_tokens + k.output_tokens), 0) `+held+`)
			AND NOT EXISTS (SELECT 1 `+held+` AND k.finished_ns IS NULL))`, a)
}

// statsKey is the group key's SQL and the span op a span-level query
// reads ("" for the run-level ones).
func statsKey(by obsdb.StatsBy) (key, op string) {
	switch by {
	case obsdb.StatsByAgent:
		return "r.agent", ""
	case obsdb.StatsByErrorType:
		return "r.error_type", ""
	case obsdb.StatsByTotal:
		return "''", ""
	case obsdb.StatsByModel:
		return "s.model", "chat"
	case obsdb.StatsByTool:
		return "s.name", "execute_tool"
	default: // step
		return "CAST(s.step AS TEXT)", "chat"
	}
}

// statsWorkSQL makes work, the spans of the runs' work, each with its
// run's group key k and bucket: their own, for a tool also the calls a
// session's step asked for. The runs drive (CROSS JOIN): the planner knows
// nothing of a temporary table, and would read every span of the store.
func statsWorkSQL(by obsdb.StatsBy) string {
	key, op := statsKey(by)
	from := `r CROSS JOIN span_stats AS s INDEXED BY span_stats_run ON s.run_id = r.run_id WHERE s.start_ns >= ?`
	if by == obsdb.StatsByTool {
		from = `asked AS r CROSS JOIN span_stats AS s INDEXED BY span_stats_run ON s.run_id = r.id AND (r.trace_id = '' OR s.trace_id = r.trace_id) WHERE s.start_ns >= ?`
	}
	if op != "" {
		from += ` AND s.op = '` + op + `'`
	}
	return `CREATE TEMP TABLE work AS SELECT ` + key + ` AS k, r.b, r.run_id, r.failed AS run_failed, r.cancelled AS run_cancelled,
		s.op, s.step, s.provider, s.model, s.dur_ms, s.ttft_ms, s.attempts, s.failed, s.denied,
		s.input_tokens, s.output_tokens, s.cached_input_tokens, s.cache_write_tokens, s.reasoning_tokens FROM ` + from
}

// statsBelowSQL makes below, by=agent's delegated calls over asked (Stats'
// comment above its use); scope is the public id and tag filters' condition, if any.
func statsBelowSQL(scope string) string {
	return `CREATE TEMP TABLE below AS SELECT DISTINCT r.agent AS k, s.trace_id, s.span_id, s.run_id, s.provider, s.model,
			s.input_tokens, s.output_tokens, s.cached_input_tokens, s.cache_write_tokens, s.reasoning_tokens
			FROM asked AS r CROSS JOIN span_stats AS s INDEXED BY span_stats_run ON s.run_id > r.id || '/' AND s.run_id < r.id || '0'
			JOIN runs AS c ON c.run_id = s.run_id
			WHERE s.op = 'chat' AND s.start_ns >= ? AND c.agent <> r.agent AND (r.trace_id = '' OR s.trace_id = r.trace_id)` + scope
}

// percentileSQL wraps a (k, v) value query in obsdb.PercentileRank's
// nearest-rank percentiles per k: k, n, p50, p95.
func percentileSQL(values string) string {
	return `SELECT k, n, MAX(CASE WHEN rn = (n * 50 + 99) / 100 THEN v END), MAX(CASE WHEN rn = (n * 95 + 99) / 100 THEN v END)
	FROM (SELECT k, v, ROW_NUMBER() OVER (PARTITION BY k ORDER BY v) AS rn, COUNT(*) OVER (PARTITION BY k) AS n
		FROM (` + values + `)) GROUP BY k, n`
}

// Stats answers obsdb.Aggregator over span_stats.
func (d *DB) Stats(ctx context.Context, q obsdb.StatsQuery) (_ obsdb.StatsPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.StatsPage{}, err
	}
	defer d.closedErr(&err)
	buckets, width, err := obsdb.CheckStats(q)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	now := time.Now()
	runs, rargs, err := d.statsRuns(ctx, q, buckets, width, now)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	tx, err := d.reads.BeginTx(ctx, nil)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, runs, rargs...); err != nil {
		return obsdb.StatsPage{}, err
	}
	if q.By == obsdb.StatsByAgent || q.By == obsdb.StatsByTool {
		if _, err := tx.ExecContext(ctx, statsAsked); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	since := q.Since.UnixNano()
	if _, err := tx.ExecContext(ctx, statsWorkSQL(q.By), since); err != nil {
		return obsdb.StatsPage{}, err
	}
	key, op := statsKey(q.By)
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
		rows, err := tx.QueryContext(ctx, stmt, args...)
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
		return rows.Scan(append([]any{&c.Key, &c.Bucket}, rest...)...)
	}
	if op == "" {
		// The runs side: the runs, the failed and the cancelled among them.
		if err := query(`SELECT `+key+`, r.b, COUNT(*), SUM(r.failed), SUM(r.cancelled) FROM r GROUP BY 1, 2`, nil, func(rows *sql.Rows) error {
			var c obsdb.StatsCell
			if err := cell(rows, &c, &c.Runs, &c.Failed, &c.Cancelled); err != nil {
				return err
			}
			cells = append(cells, c)
			return nil
		}); err != nil {
			return obsdb.StatsPage{}, err
		}
		// The spans side: the runs' model calls, retries, denials.
		if err := query(`SELECT k, b, SUM(op = 'chat'), SUM(op = 'chat' AND failed = 1),
			SUM(op = 'chat' AND attempts > 1), SUM(denied) FROM work GROUP BY 1, 2`, nil, func(rows *sql.Rows) error {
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
		if err := query(`SELECT k, b, COUNT(DISTINCT run_id), COUNT(DISTINCT CASE WHEN run_failed THEN run_id END),
			COUNT(DISTINCT CASE WHEN run_cancelled THEN run_id END), COUNT(*), SUM(failed), SUM(attempts > 1), SUM(denied)
			FROM work GROUP BY 1, 2`, nil, func(rows *sql.Rows) error {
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
	usage := func(stmt string) error {
		return query(stmt, nil, func(rows *sql.Rows) error {
			var m obsdb.StatsModelPart
			u := &m.Usage
			if err := rows.Scan(&m.Key, &m.Bucket, &m.Provider, &m.Model, &u.InputTokens, &u.OutputTokens,
				&u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
				return err
			}
			models = append(models, m)
			return nil
		})
	}
	const tokens = `SUM(input_tokens), SUM(output_tokens), SUM(cached_input_tokens), SUM(cache_write_tokens), SUM(reasoning_tokens)`
	if q.By != obsdb.StatsByTool {
		if err := usage(`SELECT k, b, provider, model, ` + tokens + ` FROM work WHERE op = 'chat' GROUP BY 1, 2, 3, 4`); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	if op == "" || q.By == obsdb.StatsByModel {
		ended, short := unknownSQL("r", "COALESCE(u.n, 0)")
		of, named := strings.Replace(key, "s.", "r.", 1), ""
		if op != "" {
			named = ` WHERE r.model <> ''`
		}
		if err := query(`SELECT k, b, SUM(open), SUM(NOT open AND ended), SUM(short AND NOT called_subagent), SUM(short AND called_subagent) FROM (
			SELECT `+of+` AS k, r.b, r.open, r.called_subagent, `+ended+` AS ended, `+short+` AS short
			FROM r LEFT JOIN (SELECT run_id, SUM(input_tokens + output_tokens) AS n FROM work WHERE op = 'chat' AND step >= 0 GROUP BY 1) AS u ON u.run_id = r.run_id`+named+`)
			GROUP BY 1, 2 HAVING SUM(open OR ended OR short) > 0`, nil, func(rows *sql.Rows) error {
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
		if err := usage(`SELECT ` + of + `, r.b, r.provider, r.model, ` + tokens + `
			FROM r WHERE r.derived = 1 GROUP BY 1, 2, 3, 4`); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	// Delegated (by=agent): the model calls below the group's runs in
	// their Subagent trees — ids <run>/<step>/<call>, at any depth: the
	// range (run || '/', run || '0') — whose run is another agent's,
	// each call once per agent (DISTINCT), below a session's step under
	// the ids of its calls (asked). CROSS JOIN keeps r driving
	// and INDEXED BY span_stats_run makes each run's range one index
	// seek: left to itself the planner drove from span_stats_op and
	// re-scanned r per chat span (15.5 s at 4,000 runs;
	// TestStatsDelegatedScale guards it).
	if q.By == obsdb.StatsByAgent {
		// The descendant c is held to the query's scope as a listed run
		// is: its public id, and every meta pair on its own row
		// (RunQuery.Meta's json_each rule) — a tag filter never sums an
		// untagged child.
		scope, sargs := "", []any{}
		if q.PublicID != "" {
			scope, sargs = " AND c.public_id = ?", append(sargs, q.PublicID)
		}
		for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
			scope += " AND EXISTS (SELECT 1 FROM json_each(c.meta) AS cj WHERE cj.key = ? AND cj.value = ?)"
			sargs = append(sargs, k, q.Meta[k])
		}
		if q.PublicID != "" || len(q.Meta) > 0 {
			// The tree's rule (obsdb's scopeTree, the run document's
			// hidden children): a descendant under an
			// out-of-scope run between it and the group's run is hidden
			// with that run's whole subtree, so it is no part of the
			// delegated bill either. a is such an intermediate, below the
			// run h; their pairs are read once, not for each descendant.
			in := "1 = 1"
			var iargs []any
			if q.PublicID != "" {
				in += " AND a.public_id = ?"
				iargs = append(iargs, q.PublicID)
			}
			for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
				in += " AND EXISTS (SELECT 1 FROM json_each(a.meta) AS aj WHERE aj.key = ? AND aj.value = ?)"
				iargs = append(iargs, k, q.Meta[k])
			}
			scope += ` AND (r.id, c.run_id) NOT IN (SELECT h.id, d.run_id FROM asked AS h
				CROSS JOIN runs AS a INDEXED BY runs_id ON a.run_id > h.id || '/' AND a.run_id < h.id || '0' AND NOT (` + in + `)
				CROSS JOIN runs AS d INDEXED BY runs_id ON d.run_id > a.run_id || '/' AND d.run_id < a.run_id || '0')`
			sargs = append(sargs, iargs...)
		}
		ended, short := unknownSQL("c", `(SELECT COALESCE(SUM(u.input_tokens + u.output_tokens), 0) FROM span_stats AS u INDEXED BY span_stats_run WHERE u.run_id = c.run_id AND u.op = 'chat' AND u.step >= 0)`)
		open := openSQL("c", now)
		if err := query(`SELECT k, COUNT(DISTINCT CASE WHEN open THEN id END), COUNT(DISTINCT CASE WHEN NOT open THEN id END) FROM (
			SELECT r.agent AS k, c.run_id AS id, `+open+` AS open FROM asked AS r CROSS JOIN runs AS c INDEXED BY runs_id ON c.run_id > r.id || '/' AND c.run_id < r.id || '0'
			WHERE c.agent <> r.agent AND (r.trace_id = '' OR c.trace_id = r.trace_id) AND (`+open+` OR `+ended+` OR `+short+`)`+scope+`) GROUP BY 1`, sargs, func(rows *sql.Rows) error {
			var c obsdb.StatsCell
			if err := rows.Scan(&c.Key, &c.DelegatedUnknown.Open, &c.DelegatedUnknown.Unreported); err != nil {
				return err
			}
			cells = append(cells, c)
			return nil
		}); err != nil {
			return obsdb.StatsPage{}, err
		}
		if _, err := tx.ExecContext(ctx, statsBelowSQL(scope), append([]any{since}, sargs...)...); err != nil {
			return obsdb.StatsPage{}, err
		}
		if err := query(`SELECT k, provider, model, SUM(input_tokens), SUM(output_tokens),
			SUM(cached_input_tokens), SUM(cache_write_tokens), SUM(reasoning_tokens)
			FROM below GROUP BY 1, 2, 3`, nil, func(rows *sql.Rows) error {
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
		if err := query(`SELECT k, COUNT(DISTINCT run_id) FROM below GROUP BY 1`, nil, func(rows *sql.Rows) error {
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
	// Durations: the runs' for a run-level group, the calls' otherwise.
	durations := `SELECT k, dur_ms AS v FROM work`
	if op == "" {
		durations = `SELECT ` + key + ` AS k, (r.finished_ns - r.started_ns) / 1e6 AS v FROM r WHERE r.finished_ns IS NOT NULL`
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
	if err := query(percentileSQL(durations), nil, scanPct(func(s *obsdb.StatsPercentiles, p obsdb.Percentiles) { s.Duration = p })); err != nil {
		return obsdb.StatsPage{}, err
	}
	if q.By != obsdb.StatsByTool {
		if err := query(percentileSQL(`SELECT k, ttft_ms AS v FROM work WHERE ttft_ms IS NOT NULL`), nil, scanPct(func(s *obsdb.StatsPercentiles, p obsdb.Percentiles) { s.TTFT = p })); err != nil {
			return obsdb.StatsPage{}, err
		}
	}
	list := make([]obsdb.StatsPercentiles, 0, len(pcts))
	for _, p := range pcts {
		list = append(list, *p)
	}
	if err := tx.Rollback(); err != nil { // its connection back: the sessions' reads need one
		return obsdb.StatsPage{}, err
	}
	src := d.sessions()
	counted, err := turns.Stats(ctx, src, q, src.now)
	if err != nil {
		return obsdb.StatsPage{}, err
	}
	return obsdb.BuildStats(q, cells, models, list, counted), nil
}

// ErrorCounts answers obsdb.Aggregator over the search match.
func (d *DB) ErrorCounts(ctx context.Context, q obsdb.SearchQuery) (_ []obsdb.ErrorCount, _ bool, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, false, err
	}
	defer d.closedErr(&err)
	full, args, err := d.searchWhere(ctx, q, time.Now())
	if err != nil {
		return nil, false, err
	}
	rows, err := d.reads.QueryContext(ctx, `SELECT err, COUNT(*) FROM runs WHERE `+full+` AND err <> ''
		GROUP BY err ORDER BY COUNT(*) DESC, err LIMIT ?`, append(args, obsdb.MaxErrorTexts+1)...)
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

// errsCond is RunQuery.Errs' condition: err IN the set, or nothing for
// an empty one.
func errsCond(errs []string) (string, []any) {
	if len(errs) == 0 {
		return "0 = 1", nil
	}
	args := make([]any, len(errs))
	for i, e := range errs {
		args[i] = e
	}
	return "err IN (" + strings.TrimSuffix(strings.Repeat("?,", len(errs)), ",") + ")", args
}
