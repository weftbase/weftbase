package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// Sessions and their turns. What they are is obsdb/internal/turns; here
// are the rows it reads.

func (d *DB) Sessions(ctx context.Context, q obsdb.SessionQuery) (_ obsdb.SessionPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.SessionPage{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.Sessions(ctx, s, q, s.now)
}

func (d *DB) Session(ctx context.Context, key obsdb.SessionKey) (_ obsdb.SessionRow, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.SessionRow{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.Session(ctx, s, key, s.now)
}

func (d *DB) Turns(ctx context.Context, q obsdb.TurnQuery) (_ obsdb.TurnPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TurnPage{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.Turns(ctx, s, q, s.now)
}

func (d *DB) Turn(ctx context.Context, session obsdb.SessionKey, turn string) (_ obsdb.TurnDetail, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TurnDetail{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.Turn(ctx, s, session, turn, s.now)
}

func (d *DB) OpenWaits(ctx context.Context, q obsdb.OpenWaitQuery) (_ obsdb.OpenWaitPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.OpenWaitPage{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.OpenWaits(ctx, s, q, s.now)
}

func (d *DB) Family(ctx context.Context, q obsdb.FamilyQuery) (_ obsdb.Family, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.Family{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions()
	return turns.ReadFamily(ctx, s, q, s.now)
}

// queryer is a pool or a transaction.
type queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// links is turns.LinkSource over a queryer, statuses read at now.
type links struct {
	q   queryer
	now time.Time
}

func (l links) Runs(ctx context.Context, ids []string) ([]obsdb.RunRow, error) {
	return narrowRuns(ctx, l.q, l.now, `run_id IN (SELECT value FROM json_each(?))`, jsonList(ids))
}

func (l links) TraceRuns(ctx context.Context, steps []turns.Steps) ([]obsdb.RunRow, error) {
	return narrowRuns(ctx, l.q, l.now, traceRunsWhere, jsonOf(steps))
}

// traceRunsWhere and traceCallsWhere are the rows of a JSON list of
// turns.Steps.
const (
	traceRunsWhere = `runs.rowid IN (SELECT r.rowid FROM json_each(?) AS w CROSS JOIN runs AS r
		ON r.trace_id = w.value->>'Trace' AND r.first_step >= w.value->>'From' AND r.first_step < w.value->>'To')`
	traceCallsWhere = `trace_id = w.value->>'Trace' AND step >= w.value->>'From' AND step < w.value->>'To' AND run_id <> ''`
)

// Calls and TraceCalls: a span under an id no run row holds is a call's
// — any other span makes its run's row (Write).
func (l links) Calls(ctx context.Context, ids []string) ([]turns.Call, error) {
	return l.calls(ctx, `run_id = w.value AND run_id <> ''`, jsonList(ids))
}

func (l links) TraceCalls(ctx context.Context, steps []turns.Steps) ([]turns.Call, error) {
	return l.calls(ctx, traceCallsWhere, jsonOf(steps))
}

func (l links) ProblemCalls(ctx context.Context, steps []turns.Steps) ([]turns.Call, error) {
	return l.calls(ctx, problemCallsWhere, jsonOf(steps))
}

// problemCallsWhere has the terms of the index spans_problem.
const problemCallsWhere = traceCallsWhere + ` AND (status_code = 2 OR instr(attrs, '"weft.tool.truncated_bytes"') > 0 OR instr(attrs, '"weft.tool.args_repaired"') > 0)`

// callsSQL is the calls of the spans where keeps for w, an element of the
// JSON list it binds.
func callsSQL(where string) string {
	return `SELECT run_id, COALESCE(json_extract(attrs, '$."gen_ai.tool.call.id"'), ''), trace_id, COALESCE(json_extract(attrs, '$."gen_ai.tool.name"'), ''), step, span_id, status_code = 2, COALESCE(json_extract(attrs, '$."error.type"'), ''),
		COALESCE(json_extract(attrs, '$."weft.tool.denied"'), '') IN (1, 'true'), COALESCE(json_extract(attrs, '$."weft.tool.truncated_bytes"'), ''),
		COALESCE(json_extract(attrs, '$."weft.tool.args_repaired"'), '') IN (1, 'true') FROM json_each(?) AS w CROSS JOIN spans ON ` + where + `
		AND step >= 0 AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.run_id = spans.run_id)`
}

func (l links) calls(ctx context.Context, where, list string) ([]turns.Call, error) {
	rs, err := l.q.QueryContext(ctx, callsSQL(where), list)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []turns.Call
	for rs.Next() {
		var id, call, trace, tool, span, errorType, truncated string
		var step int
		var failed, denied, repaired bool
		if err := rs.Scan(&id, &call, &trace, &tool, &step, &span, &failed, &errorType, &denied, &truncated, &repaired); err != nil {
			return nil, err
		}
		out = append(out, turns.CallOf(id, call, trace, tool, step, span, failed, errorType, denied, truncated, repaired))
	}
	return out, rs.Err()
}

const tokenSums = `SUM(input_tokens), SUM(output_tokens), SUM(cached_input_tokens), SUM(cache_write_tokens), SUM(reasoning_tokens)`

// answeredSQL leaves a summary's call out: it is on no step and in no
// run's usage.
const answeredSQL = `SELECT run_id, provider, model, ` + tokenSums + ` FROM span_stats INDEXED BY span_stats_run
	WHERE run_id IN (SELECT value FROM json_each(?1)) AND op = 'chat' AND step >= 0 GROUP BY 1, 2, 3`

const unspannedSQL = `SELECT run_id, '', model, ` + tokenSums + ` FROM (
	SELECT run_id, MAX(COALESCE(json_extract(attrs, '$."gen_ai.response.model"'), '')) AS model,
		MAX(json_extract(body, '$.usage.input_tokens')) AS input_tokens, MAX(json_extract(body, '$.usage.output_tokens')) AS output_tokens,
		MAX(COALESCE(json_extract(body, '$.usage.cached_input_tokens'), 0)) AS cached_input_tokens,
		MAX(COALESCE(json_extract(body, '$.usage.cache_write_tokens'), 0)) AS cache_write_tokens,
		MAX(COALESCE(json_extract(body, '$.usage.reasoning_tokens'), 0)) AS reasoning_tokens
	FROM records INDEXED BY records_step WHERE run_id IN (SELECT value FROM json_each(?1)) AND kind = 'event' AND step >= 0
		AND event_type = 'step_finish' AND json_valid(body) AND json_type(body, '$.usage.input_tokens') = 'integer' AND json_type(body, '$.usage.output_tokens') = 'integer'
		AND (run_id, step) NOT IN (SELECT run_id, step FROM span_stats INDEXED BY span_stats_run WHERE run_id IN (SELECT value FROM json_each(?1)) AND op = 'chat')
	GROUP BY run_id, step) GROUP BY 1, 3`

const heldSQL = `SELECT parent_run_id, '', '', ` + tokenSums + ` FROM runs INDEXED BY runs_started WHERE parent_run_id IN (SELECT value FROM json_each(?1))
	AND substr(run_id, 1, length(parent_run_id) + 1) = parent_run_id || '/' GROUP BY 1`

func (l links) Answered(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error) {
	return l.spent(ctx, answeredSQL, ids)
}

func (l links) Unspanned(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error) {
	return l.spent(ctx, unspannedSQL, ids)
}

func (l links) Held(ctx context.Context, ids []string) (map[string]core.Usage, error) {
	kids, err := l.spent(ctx, heldSQL, ids)
	out := make(map[string]core.Usage, len(kids))
	for id, parts := range kids {
		out[id] = parts[0].Usage
	}
	return out, err
}

func (l links) spent(ctx context.Context, q string, ids []string) (map[string][]obsdb.ModelUsage, error) {
	rs, err := l.q.QueryContext(ctx, q, jsonList(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := map[string][]obsdb.ModelUsage{}
	for rs.Next() {
		var id string
		var m obsdb.ModelUsage
		u := &m.Usage
		if err := rs.Scan(&id, &m.Provider, &m.Model, &u.InputTokens, &u.OutputTokens, &u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
			return nil, err
		}
		out[id] = append(out[id], m)
	}
	return out, rs.Err()
}

func (d *DB) namesOf(ctx context.Context, run string) (turns.Names, error) {
	return turns.NamesOf(ctx, links{d.reads, time.Now()}, run)
}

// callSpans are the spans of the calls the run asked for.
func (d *DB) callSpans(ctx context.Context, runID string) ([]obsdb.Span, error) {
	n, err := d.namesOf(ctx, runID)
	if err != nil || len(n.Calls) == 0 {
		return nil, err
	}
	rs, err := d.reads.QueryContext(ctx, `SELECT `+spanColumns+` FROM spans `+callSpansOf, jsonList(n.Calls), n.Trace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.Span
	return out, scanSpans(rs, nil, func(s obsdb.Span) { out = append(out, s) })
}

// callSpansOf reads by run id: a trace may hold far more.
const callSpansOf = `INDEXED BY spans_run WHERE run_id IN (SELECT value FROM json_each(?)) AND run_id <> '' AND trace_id = ?`

// narrowRuns are the run rows a WHERE keeps with what links and turns
// are read from alone, their links as recorded.
func narrowRuns(ctx context.Context, q queryer, now time.Time, where string, args ...any) ([]obsdb.RunRow, error) {
	rs, err := q.QueryContext(ctx, `SELECT `+narrowColumns+` FROM runs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	for rs.Next() {
		var r obsdb.RunRow
		var started, seen int64
		var begun int
		var ended sql.NullInt64
		var finished, failed bool
		var problems string
		var meta []byte
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.CallerRunID, &r.ResumedFrom, &r.TraceID, &r.Agent,
			&r.Namespace, &r.SessionID, &r.PublicID, &r.Turn, &r.FirstStep, &r.AnsweredSteps, &begun, &r.Pending,
			&r.StoppedBy, &r.ErrorType, &started, &seen, &ended, &finished, &failed, &r.Provider, &r.Model, &r.Derived,
			&r.Usage.InputTokens, &r.Usage.OutputTokens, &r.Usage.CachedInputTokens,
			&r.Usage.CacheWriteTokens, &r.Usage.ReasoningTokens, &r.CalledSubagent, &r.ManifestHash, &r.InstructionsHash, &problems, &meta); err != nil {
			return nil, err
		}
		if len(meta) > 2 { // more than {}
			if err := json.Unmarshal(meta, &r.Meta); err != nil {
				return nil, fmt.Errorf("sqlite: run %s: meta column: %w", r.ID, err)
			}
		}
		r.Steps = turns.CountSteps(r.AnsweredSteps, begun, r.FirstStep)
		r.Problems = problemsOf(problems)
		r.Started, r.LastSeen = time.Unix(0, started).UTC(), time.Unix(0, seen).UTC()
		if ended.Valid {
			t := time.Unix(0, ended.Int64).UTC()
			r.Finished = &t
		}
		r.Status = obsdb.DeriveStatus(failed, finished, r.LastSeen, now)
		out = append(out, r)
	}
	return out, rs.Err()
}

const narrowColumns = `run_id, parent_run_id, caller_run_id, resumed_from, trace_id, agent,
	namespace, session_id, public_id, turn, first_step, steps, step_begun, pending, stopped_by, error_type,
	started_ns, last_seen_ns, finished_ns, finished_ok OR root_ended, failed, provider, model, derived,
	input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens, called_subagent,
	manifest_hash, instructions_hash, problems, meta`

// sessions is turns.Source over the database, statuses read at now.
type sessions struct {
	links
	d *DB
}

func (d *DB) sessions() sessions { return sessions{links{d.reads, time.Now()}, d} }

func (s sessions) SessionKeys(ctx context.Context, q obsdb.SessionQuery) ([]obsdb.SessionSeen, error) {
	sql, args := sessionKeysSQL(q)
	rs, err := s.d.reads.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.SessionSeen
	for rs.Next() {
		var k obsdb.SessionSeen
		var seen int64
		if err := rs.Scan(&k.Namespace, &k.ID, &seen); err != nil {
			return nil, err
		}
		k.LastSeen = time.Unix(0, seen).UTC()
		out = append(out, k)
	}
	return out, rs.Err()
}

func (s sessions) OutputRuns(ctx context.Context, ids []string) ([]string, error) {
	rs, err := s.d.reads.QueryContext(ctx, `SELECT DISTINCT run_id FROM spans WHERE run_id IN (SELECT value FROM json_each(?)) AND run_id <> ''
		AND json_extract(attrs, '$."weft.output.type"') <> ''`, jsonList(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []string
	for rs.Next() {
		var id string
		if err := rs.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rs.Err()
}

// sessionKeysSQL groups the sessions' own runs by session: one row per
// session the query's row filters keep, with when it was last seen
// (runs_sessions covers it).
func sessionKeysSQL(q obsdb.SessionQuery) (sql string, args []any) {
	where := `session_id <> '' AND parent_run_id = '' AND caller_run_id = ''`
	add := func(cond string, a ...any) { where, args = where+` AND `+cond, append(args, a...) }
	if q.PublicID != "" {
		add(`public_id = ? AND public_id <> ''`, q.PublicID)
	}
	for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
		add(`EXISTS (SELECT 1 FROM json_each(runs.meta) AS m WHERE m.key = ? AND m.value = ?)`, k, q.Meta[k])
	}
	if len(q.Parents) > 0 {
		by, a := startedBy(q.Parents)
		add(by, a...)
	}
	if len(q.Keys) > 0 {
		in, a := keysIn("namespace, session_id", q.Keys)
		add(in, a...)
	}
	if q.Namespace != nil {
		add(`namespace = ?`, *q.Namespace)
	}
	if q.IDPrefix != "" { // RunQuery.IDPrefix's byte range
		if hi, ok := prefixEnd(q.IDPrefix); ok {
			add(`session_id >= ? AND session_id < ?`, q.IDPrefix, hi)
		} else {
			add(`session_id >= ? AND substr(CAST(session_id AS BLOB), 1, ?) = CAST(? AS BLOB)`, q.IDPrefix, len(q.IDPrefix), q.IDPrefix)
		}
	}
	if q.Compacted {
		markers := `SELECT namespace, session_id FROM session_events WHERE kind = 'compaction'`
		if q.PublicID == "" {
			add(`(namespace, session_id) IN (` + markers + `)`)
		} else {
			add(`(namespace, session_id) IN (`+markers+` AND public_id = ?)`, q.PublicID)
		}
	}
	having := `1 = 1`
	if q.Agent != "" {
		having, args = having+` AND MAX(agent) = ?`, append(args, q.Agent)
	}
	switch q.Lineage {
	case "":
	case obsdb.LineageChild:
		having += ` AND MAX(` + sessionParent + `) <> ''`
	case obsdb.LineageFork:
		having += ` AND MAX(json_extract(meta, '$."` + obsdb.SessionForkedFromKey + `"')) <> ''`
	default:
		having += ` AND 0`
	}
	table := `runs`
	if q.PublicID == "" && len(q.Parents) == 0 && len(q.Keys) == 0 {
		table = `runs INDEXED BY runs_sessions` // in session order: no sort groups every run
	}
	return `SELECT namespace, session_id, MAX(last_seen_ns) AS seen FROM ` + table + ` WHERE ` + where +
		` GROUP BY namespace, session_id HAVING ` + having, args
}

// sessionParent is a run's weft.session.parent, the expression
// runs_session_parent indexes.
const sessionParent = `json_extract(meta, '$."weft.session.parent"')`

// startedBy is a run of a session one of keys started. The join is what
// makes SQLite look the expression up in runs_session_parent.
func startedBy(keys []obsdb.SessionKey) (string, []any) {
	args := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		args = append(args, k.Namespace, k.ID)
	}
	return `runs.rowid IN (WITH k(ns, id) AS (VALUES (?, ?)` + strings.Repeat(", (?, ?)", len(keys)-1) + `)
		SELECT c.rowid FROM k CROSS JOIN runs AS c ON c.namespace = k.ns
			AND json_extract(c.meta, '$."weft.session.parent"') = k.id AND c.session_id <> '')`, args
}

func (s sessions) Facts(ctx context.Context, keys []obsdb.SessionKey) (f turns.Facts, err error) {
	of, args := keysIn("namespace, session_id", keys)
	if f.Runs, err = narrowRuns(ctx, s.d.reads, s.now, of+` AND session_id <> ''`, args...); err != nil {
		return f, err
	}
	var linked []string
	for _, r := range f.Runs {
		for _, id := range []string{r.ParentRunID, r.CallerRunID} {
			if id != "" {
				linked = append(linked, id)
			}
		}
	}
	var g errgroup.Group
	g.Go(func() error { return turns.Spend(ctx, s, rowPtrs(f.Runs)) })
	g.Go(func() (err error) {
		if len(linked) > 0 {
			f.Calls, err = s.Calls(ctx, linked)
		}
		return err
	})
	g.Go(func() (err error) {
		started, startedArgs := startedBy(keys)
		if f.Subagents, err = narrowRuns(ctx, s.d.reads, s.now, started, startedArgs...); err != nil {
			return err
		}
		return turns.Spend(ctx, s, rowPtrs(f.Subagents))
	})
	g.Go(func() (err error) { f.Events, err = s.Events(ctx, keys, turns.EventKinds); return err })
	if err = g.Wait(); err != nil {
		return f, err
	}
	if parents := turns.Parents(f.Runs); len(parents) > 0 {
		f.ParentCalls, err = s.Events(ctx, parents, turns.SubagentCalls)
	}
	return f, err
}

// Events are the sessions' events of the kinds; of the receipts those
// that may drop a message.
func (s sessions) Events(ctx context.Context, keys []obsdb.SessionKey, kinds []string) ([]obsdb.SessionEvent, error) {
	of, args := keysIn("namespace, session_id", keys)
	in, kindArgs := eventKindIn(kinds)
	return querySessionEvents(ctx, s.d.reads, of+` AND `+in+`
		AND (event_name <> 'weft.thread.receipt' OR instr(body, '"dropped"') > 0)`, append(args, kindArgs...)...)
}

func (s sessions) SessionsWith(ctx context.Context, kinds []string) ([]obsdb.SessionKey, error) {
	in, args := eventKindIn(kinds)
	return s.sessionsIn(ctx, `SELECT DISTINCT namespace, session_id FROM session_events WHERE `+in, args...)
}

func (s sessions) SessionsAsking(ctx context.Context, now time.Time) ([]obsdb.SessionKey, error) {
	return s.sessionsIn(ctx, askingSQL, now.Unix())
}

const askingSQL = `SELECT DISTINCT namespace, session_id FROM session_events INDEXED BY session_events_asking
	WHERE asking_until > 0 AND asking_until > ?`

func (s sessions) sessionsIn(ctx context.Context, q string, args ...any) ([]obsdb.SessionKey, error) {
	rs, err := s.d.reads.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.SessionKey
	for rs.Next() {
		var k obsdb.SessionKey
		if err := rs.Scan(&k.Namespace, &k.ID); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rs.Err()
}

func (s sessions) Prompts(ctx context.Context, runs []string) (map[string]string, error) {
	rs, err := s.d.reads.QueryContext(ctx, `SELECT run_id, prompt FROM run_search
		WHERE run_id IN (SELECT value FROM json_each(?))`, jsonList(runs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := map[string]string{}
	for rs.Next() {
		var id, prompt string
		if err := rs.Scan(&id, &prompt); err != nil {
			return nil, err
		}
		out[id] = prompt
	}
	return out, rs.Err()
}

func (s sessions) Transcripts(ctx context.Context, runs, inputs []string) (map[string][]obsdb.TranscriptBatch, error) {
	return s.d.Transcripts(ctx, runs, inputs)
}

func (s sessions) Started(ctx context.Context, ids []string) ([]obsdb.RunRow, error) {
	list := jsonList(ids)
	return narrowRuns(ctx, s.d.reads, s.now, startedWhere, list, list, list)
}

const startedWhere = `runs.rowid IN (
	SELECT r.rowid FROM json_each(?) AS w CROSS JOIN runs AS r ON r.parent_run_id = w.value
	UNION ALL SELECT r.rowid FROM json_each(?) AS w CROSS JOIN runs AS r ON r.caller_run_id = w.value AND r.caller_run_id <> ''
	UNION ALL SELECT r.rowid FROM json_each(?) AS w CROSS JOIN runs AS r ON r.resumed_from = w.value AND r.resumed_from <> '')`

func (s sessions) Rows(ctx context.Context, ids []string) ([]obsdb.RunRow, error) {
	return s.d.runRowsQuery(ctx, `run_id IN (SELECT value FROM json_each(?))`, []any{jsonList(ids)}, s.now)
}

func (d *DB) StepRecords(ctx context.Context, steps []obsdb.RunSteps) (_ map[string]obsdb.StepRecords, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return turns.StepRecords(ctx, d.sessions(), steps)
}

func (d *DB) IssueRecords(ctx context.Context, runs []string) (_ map[string]obsdb.StepRecords, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return turns.IssueRecords(ctx, d.sessions(), runs)
}

const steeredSQL = `SELECT run_id, pos, time_ns, body, attrs FROM records INDEXED BY records_steered
	WHERE run_id IN (SELECT value FROM json_each(?)) AND kind = 'event' AND event_type = 'steered' ORDER BY run_id, pos`

func (d *DB) Steered(ctx context.Context, runs []string) (_ map[string][]obsdb.PosEvent, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return d.eventsBy(ctx, steeredSQL, jsonList(runs))
}

// The reads of StepRecords, each of a JSON list of obsdb.RunSteps, every
// one on the index of its steps (0002).
const (
	stepSpansSQL = `SELECT ` + spanColumns + ` FROM json_each(?) AS w CROSS JOIN spans INDEXED BY spans_run
		ON run_id = w.value->>'Run' AND run_id <> '' AND step >= w.value->>'From' AND step < w.value->>'To'`
	stepMessagesSQL = `SELECT run_id, pos, step, body, attrs FROM json_each(?) AS w CROSS JOIN records INDEXED BY records_step
		ON run_id = w.value->>'Run' AND kind = 'messages' AND step >= w.value->>'From' AND step < w.value->>'To' AND step >= 0 AND pos >= 0
		WHERE COALESCE(json_extract(attrs, '$."weft.messages.input"'), 0) NOT IN (1, 'true') ORDER BY run_id, pos`
	// ORDER BY step is records_step's own order: one row is read.
	stepEventsSQL = `WITH w AS MATERIALIZED (SELECT value->>'Run' AS run, value->>'From' < 0 AS whole,
			(SELECT r.pos FROM records AS r WHERE r.run_id = value->>'Run' AND r.kind = 'event' AND r.step >= value->>'From' AND r.step < value->>'To'
				AND r.step >= 0 AND r.event_type = 'step_start' ORDER BY r.step LIMIT 1) AS lo,
			(SELECT r.pos FROM records AS r WHERE r.run_id = value->>'Run' AND r.kind = 'event' AND r.step >= value->>'To'
				AND r.step >= 0 AND r.event_type = 'step_start' ORDER BY r.step LIMIT 1) AS hi FROM json_each(?))
		SELECT run_id, pos, time_ns, body, attrs FROM w CROSS JOIN records INDEXED BY records_key
		ON run_id = w.run AND kind = 'event' AND pos >= iif(w.whole, 0, w.lo) AND pos <= COALESCE(w.hi, 9223372036854775807)
		ORDER BY run_id, pos`
)

func (s sessions) StepSpans(ctx context.Context, steps []obsdb.RunSteps) (out []obsdb.Span, err error) {
	rs, err := s.d.reads.QueryContext(ctx, stepSpansSQL, jsonOf(steps))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	return out, scanSpans(rs, nil, func(sp obsdb.Span) { out = append(out, sp) })
}

func (s sessions) CallSpans(ctx context.Context, calls []turns.Call) (out []obsdb.Span, err error) {
	ids := map[string][]string{}
	for _, c := range calls {
		ids[c.TraceID] = append(ids[c.TraceID], c.ID)
	}
	for trace, ids := range ids {
		rs, err := s.d.reads.QueryContext(ctx, `SELECT `+spanColumns+` FROM spans `+callSpansOf, jsonList(ids), trace)
		if err != nil {
			return nil, err
		}
		err = scanSpans(rs, nil, func(sp obsdb.Span) { out = append(out, sp) })
		_ = rs.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s sessions) StockSpans(ctx context.Context, run string) ([]obsdb.Span, error) {
	return s.d.RunSpans(ctx, run)
}

func (s sessions) StepMessages(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.TranscriptBatch, error) {
	return s.d.transcripts(ctx, stepMessagesSQL, jsonOf(steps))
}

func (s sessions) StepEvents(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.PosEvent, error) {
	return s.d.eventsBy(ctx, stepEventsSQL, jsonOf(steps))
}

// issueSpansSQL has the terms of the index spans_issue, failedResultsSQL
// those of records_failed.
const (
	issueSpanOf = `json_each(?) AS w CROSS JOIN spans AS i INDEXED BY spans_issue ON i.run_id = w.value AND i.run_id <> '' AND (i.status_code = 2
		OR instr(i.attrs, '"weft.tool.denied"') > 0 OR instr(i.attrs, '"weft.tool.truncated_bytes"') > 0 OR instr(i.attrs, '"weft.tool.args_repaired"') > 0
		OR instr(i.attrs, '"weft.attempt.layer":"fallback"') > 0 OR instr(i.attrs, '"weft.tap.panics"') > 0)`
	issueSpansSQL = `SELECT ` + spanColumns + ` FROM (SELECT i.trace_id AS of_trace, i.span_id AS of_span FROM ` + issueSpanOf + `
		UNION SELECT a.trace_id, a.span_id FROM ` + issueSpanOf + ` CROSS JOIN spans AS a INDEXED BY spans_attempt
			ON a.trace_id = i.trace_id AND a.parent_span_id = i.parent_span_id AND a.name = 'attempt' WHERE i.name = 'attempt')
		CROSS JOIN spans INDEXED BY spans_key ON trace_id = of_trace AND span_id = of_span`
	failedResultsSQL = `SELECT run_id, pos, time_ns, body, attrs FROM records INDEXED BY records_failed WHERE run_id IN (SELECT value FROM json_each(?))
		AND kind = 'event' AND event_type = 'tool_finish' AND instr(body, '"is_error":true') > 0 ORDER BY run_id, pos`
)

func (s sessions) IssueSpans(ctx context.Context, runs []string) (out []obsdb.Span, err error) {
	rs, err := s.d.reads.QueryContext(ctx, issueSpansSQL, jsonList(runs), jsonList(runs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	return out, scanSpans(rs, nil, func(sp obsdb.Span) { out = append(out, sp) })
}

func (s sessions) FailedResults(ctx context.Context, runs []string) (map[string][]obsdb.PosEvent, error) {
	return s.d.eventsBy(ctx, failedResultsSQL, jsonList(runs))
}

func (d *DB) eventsBy(ctx context.Context, q string, arg string) (map[string][]obsdb.PosEvent, error) {
	rs, err := d.reads.QueryContext(ctx, q, arg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := map[string][]obsdb.PosEvent{}
	return out, scanEvents(rs, func(run string, e obsdb.PosEvent) { out[run] = append(out[run], e) })
}

// jsonOf is a list of ranges as the one bind json_each reads.
func jsonOf[T turns.Steps | obsdb.RunSteps](ranges []T) string {
	b, _ := json.Marshal(ranges) // names and numbers always encode
	return string(b)
}

// jsonList is ids as the one bind json_each reads, however many there
// are.
func jsonList(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(ids) // strings always encode
	return string(b)
}

// marks is n comma-separated binds.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// anys is ids as bind arguments.
func anys(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
