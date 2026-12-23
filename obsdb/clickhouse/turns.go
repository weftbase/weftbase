package clickhouse

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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
	s := d.sessions(ctx)
	return turns.Sessions(ctx, s, q, s.now)
}

func (d *DB) Session(ctx context.Context, key obsdb.SessionKey) (_ obsdb.SessionRow, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.SessionRow{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions(ctx)
	return turns.Session(ctx, s, key, s.now)
}

func (d *DB) Turns(ctx context.Context, q obsdb.TurnQuery) (_ obsdb.TurnPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TurnPage{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions(ctx)
	return turns.Turns(ctx, s, q, s.now)
}

func (d *DB) Turn(ctx context.Context, session obsdb.SessionKey, turn string) (_ obsdb.TurnDetail, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TurnDetail{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions(ctx)
	return turns.Turn(ctx, s, session, turn, s.now)
}

// sessions is turns.Source for one call: statuses read at now, the runs
// cut keeps.
func (d *DB) sessions(ctx context.Context) sessions {
	return sessions{links{d, time.Now(), d.runsCut(ctx)}}
}

type sessions struct{ links }

// links is turns.LinkSource for one call.
type links struct {
	d   *DB
	now time.Time
	cut runsCut
}

func (l links) Runs(ctx context.Context, ids []string) (out []obsdb.RunRow, err error) {
	for len(ids) > 0 {
		n := idChunk(ids)
		rows, err := l.d.narrowRuns(ctx, l.now, l.cut, "RunId IN ("+placeholders(n)+")", anys(ids[:n]), "1 = 1", nil)
		if err != nil {
			return nil, err
		}
		out, ids = append(out, rows...), ids[n:]
	}
	return out, nil
}

func (l links) TraceRuns(ctx context.Context, traces []string) (out []obsdb.RunRow, err error) {
	for len(traces) > 0 {
		n := idChunk(traces)
		in, args := "("+placeholders(n)+")", anys(traces[:n])
		rows, err := l.d.narrowRuns(ctx, l.now, l.cut, runIDsBy("TraceID", n), args, "TraceID IN "+in, args)
		if err != nil {
			return nil, err
		}
		out, traces = append(out, rows...), traces[n:]
	}
	return out, nil
}

func (l links) Calls(ctx context.Context, ids []string) ([]turns.Call, error) {
	return l.calls(ctx, "RunId", ids)
}

func (l links) TraceCalls(ctx context.Context, traces []string) ([]turns.Call, error) {
	return l.calls(ctx, "TraceId", traces)
}

// calls reads the call spans whose column (otel_traces' RunId or
// TraceId, both bloom-indexed) is one of values. A span under an id that
// is no run (weft_runs' IsRun) is a call's.
func (l links) calls(ctx context.Context, column string, values []string) ([]turns.Call, error) {
	var out []turns.Call
	for len(values) > 0 {
		n := idChunk(values)
		found, err := l.callsOf(ctx, callsSQL(column, n), anys(values[:n]))
		if err != nil {
			return nil, err
		}
		out, values = append(out, found...), values[n:]
	}
	return out, nil
}

func callsSQL(column string, n int) string {
	in := column + " IN (" + placeholders(n) + ") AND RunId != ''"
	return `SELECT RunId, SpanAttributes['gen_ai.tool.call.id'], TraceId, SpanAttributes['gen_ai.tool.name'], assumeNotNull(toInt32OrNull(SpanAttributes['weft.step.index'])) AS Step, SpanId,
		StatusCode IN ('Error', 'STATUS_CODE_ERROR'), SpanAttributes['error.type'], SpanAttributes['weft.tool.denied'] = 'true',
		SpanAttributes['weft.tool.truncated_bytes'], SpanAttributes['weft.tool.args_repaired'] = 'true' FROM otel_traces
		WHERE ` + in + ` AND toInt32OrNull(SpanAttributes['weft.step.index']) >= 0
		AND RunId NOT IN (SELECT r.RunId FROM weft_runs AS r WHERE r.IsRun = 1 AND r.RunId IN (SELECT RunId FROM otel_traces WHERE ` + in + `))`
}

func (l links) callsOf(ctx context.Context, sql string, args []any) ([]turns.Call, error) {
	rs, err := l.d.conn.Query(ctx, sql, append(args, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []turns.Call
	for rs.Next() {
		var id, call, trace, tool, span, errorType, truncated string
		var step int32
		var failed, denied, repaired bool
		if err := rs.Scan(&id, &call, &trace, &tool, &step, &span, &failed, &errorType, &denied, &truncated, &repaired); err != nil {
			return nil, err
		}
		out = append(out, turns.CallOf(id, call, trace, tool, int(step), span, failed, errorType, denied, truncated, repaired))
	}
	return out, rs.Err()
}

// spentSQL is links.Spent for the ids a subquery or list, used three
// times, selects. A summary's call is on no step and in no run's usage.
func spentSQL(ids string, cut runsCut) string {
	use := func(key string) string { return `toInt64OrZero(SpanAttributes['gen_ai.usage.` + key + `'])` }
	return `SELECT uId, sum(uIn) AS tIn, sum(uOut) AS tOut, sum(uCached), sum(uWrite), sum(uReasoning) FROM (
		SELECT RunId AS uId, ` + use("input_tokens") + ` AS uIn, ` + use("output_tokens") + ` AS uOut, ` + use("cache_read.input_tokens") + ` AS uCached,
			` + use("cache_creation.input_tokens") + ` AS uWrite, ` + use("reasoning.output_tokens") + ` AS uReasoning FROM otel_traces
			WHERE RunId IN (` + ids + `) AND ` + statsOp + ` = 'chat' AND toInt32OrNull(SpanAttributes['weft.step.index']) >= 0 LIMIT 1 BY TraceId, SpanId
		UNION ALL SELECT * EXCEPT kFin FROM (` + heldSQL(ids, cut) + `)) GROUP BY uId`
}

// heldSQL are the stored Subagent children the runs ids selects hold
// (obsdb.OwnUsage): each one's parent, usage and end.
func heldSQL(ids string, cut runsCut) string {
	return `SELECT max(k.ParentRunID) AS kParent, max(k.InputTokens), max(k.OutputTokens), max(k.CachedInputTokens), max(k.CacheWriteTokens), max(k.ReasoningTokens), max(k.Finished) AS kFin
		FROM weft_runs AS k WHERE k.RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE r.ParentRunID IN (` + ids + `))
		GROUP BY k.RunId HAVING kParent IN (` + ids + `) AND startsWith(k.RunId, concat(kParent, '/'))` + cut.over("max(k.LastSeen)")
}

func (l links) Spent(ctx context.Context, ids []string) (map[string]core.Usage, error) {
	out := map[string]core.Usage{}
	for len(ids) > 0 {
		n := idChunk(ids)
		in := anys(ids[:n])
		rs, err := l.d.conn.Query(ctx, spentSQL(placeholders(n), l.cut), slices.Concat(in, in, in)...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id string
			var u core.Usage
			if err := rs.Scan(&id, &u.InputTokens, &u.OutputTokens, &u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
				_ = rs.Close()
				return nil, err
			}
			out[id] = u
		}
		_ = rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

func (d *DB) namesOf(ctx context.Context, run string, cut runsCut) (turns.Names, error) {
	return turns.NamesOf(ctx, links{d, time.Now(), cut}, run)
}

// linkNames is what a link to a run query's ParentRunID and CallerRunID
// may name.
type linkNames struct{ parent, caller turns.Names }

func (d *DB) linkNames(ctx context.Context, q obsdb.RunQuery, cut runsCut) (n linkNames, err error) {
	if n.parent, err = d.namesOf(ctx, q.ParentRunID, cut); err != nil {
		return n, err
	}
	n.caller, err = d.namesOf(ctx, q.CallerRunID, cut)
	return n, err
}

// narrowColumns is what links and turns are read from alone, their links
// as recorded.
const narrowColumns = `RunId, max(ParentRunID) AS ParentRunID, max(CallerRunID) AS CallerRunID, max(ResumedFrom) AS ResumedFrom,
	max(TraceID) AS TraceID, max(Agent) AS Agent, max(Namespace) AS Namespace, max(SessionID) AS SessionID, max(PublicID) AS PublicID,
	max(Turn) AS Turn, min(FirstStep) AS FirstStep, max(Steps) AS Steps, max(Pending) AS Pending,
	max(StoppedBy) AS StoppedBy, max(ErrorType) AS ErrorType, min(Started) AS Started, max(LastSeen) AS LastSeen,
	max(Finished) AS Finished, max(greatest(FinishedOK, RootEnded)) AS Ended, max(Failed) AS Failed,
	max(Provider) AS Provider, max(Model) AS Model, max(Derived) AS Derived,
	max(InputTokens) AS InputTokens, max(OutputTokens) AS OutputTokens, max(CachedInputTokens) AS CachedInputTokens,
	max(CacheWriteTokens) AS CacheWriteTokens, max(ReasoningTokens) AS ReasoningTokens, max(CalledSubagent) AS CalledSubagent,
	max(SessionParent) AS SessionParent, ` + metaUnion + ` AS RunMeta`

// runIDsBy narrows a read of weft_runs to the runs one of whose rows has
// one of n values in column.
func runIDsBy(column string, n int) string {
	return "RunId IN (" + runsWith(column, n) + ")"
}

func runsWith(column string, n int) string {
	return "SELECT r.RunId FROM weft_runs AS r WHERE r." + column + " IN (" + placeholders(n) + ")"
}

func narrowSQL(cut runsCut, narrow, cond string) string {
	return `SELECT * EXCEPT SessionParent FROM (SELECT ` + narrowColumns + ` FROM weft_runs WHERE ` + narrow +
		` GROUP BY RunId HAVING max(IsRun) = 1) WHERE ` + cond + cut.where()
}

// narrowRuns are the runs narrow selects rows of (weft_runs' own
// columns) and cond keeps collapsed.
func (d *DB) narrowRuns(ctx context.Context, now time.Time, cut runsCut, narrow string, narrowArgs []any, cond string, args []any) ([]obsdb.RunRow, error) {
	rs, err := d.conn.Query(ctx, narrowSQL(cut, narrow, cond), slices.Concat(narrowArgs, args)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	for rs.Next() {
		var r obsdb.RunRow
		var turn, steps, pending int32
		var first *int32
		var ended, failed bool
		var meta string
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.CallerRunID, &r.ResumedFrom, &r.TraceID, &r.Agent,
			&r.Namespace, &r.SessionID, &r.PublicID, &turn, &first, &steps, &pending,
			&r.StoppedBy, &r.ErrorType, &r.Started, &r.LastSeen, &r.Finished, &ended, &failed, &r.Provider, &r.Model, &r.Derived,
			&r.Usage.InputTokens, &r.Usage.OutputTokens, &r.Usage.CachedInputTokens,
			&r.Usage.CacheWriteTokens, &r.Usage.ReasoningTokens, &r.CalledSubagent, &meta); err != nil {
			return nil, err
		}
		if r.Meta, err = metaOf(meta); err != nil {
			return nil, fmt.Errorf("clickhouse: run %s: %w", r.ID, err)
		}
		r.Turn, r.FirstStep, r.Steps, r.Pending = int(turn), stepOrNone(first), int(steps), int(pending)
		r.Started, r.LastSeen = r.Started.UTC(), r.LastSeen.UTC()
		if r.Finished != nil {
			*r.Finished = r.Finished.UTC()
		}
		r.Status = obsdb.DeriveStatus(failed, ended, r.LastSeen, now)
		out = append(out, r)
	}
	return out, rs.Err()
}

func (s sessions) SessionKeys(ctx context.Context, q obsdb.SessionQuery) ([]obsdb.SessionSeen, error) {
	sql, args := sessionKeysSQL(q, s.cut)
	rs, err := s.d.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.SessionSeen
	for rs.Next() {
		var k obsdb.SessionSeen
		if err := rs.Scan(&k.Namespace, &k.ID, &k.LastSeen); err != nil {
			return nil, err
		}
		k.LastSeen = k.LastSeen.UTC()
		out = append(out, k)
	}
	return out, rs.Err()
}

func (s sessions) OutputRuns(ctx context.Context, ids []string) (out []string, err error) {
	for len(ids) > 0 {
		n := idChunk(ids)
		rs, err := s.d.conn.Query(ctx, `SELECT DISTINCT RunId FROM otel_traces WHERE RunId IN (`+placeholders(n)+`)
			AND SpanAttributes['weft.output.type'] != ''`, anys(ids[:n])...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id string
			if err := rs.Scan(&id); err != nil {
				_ = rs.Close()
				return nil, err
			}
			out = append(out, id)
		}
		_ = rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// sessionKeysSQL groups the sessions' own runs by session: one row per
// session the query's row filters keep, with when it was last seen. The
// runs collapse first — a run is several rows until a merge, and only
// the collapsed one says whose it is — and each filter that names a
// value also narrows the collapse to the runs one of whose rows has it.
func sessionKeysSQL(q obsdb.SessionQuery, cut runsCut) (string, []any) {
	var narrow []string
	var narrowArgs, args []any
	cond := ownTurnCH + ` AND SessionID != ''`
	add := func(n string, na []any, c string, ca []any) {
		if n != "" {
			narrow, narrowArgs = append(narrow, `RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE `+n+`)`), append(narrowArgs, na...)
		}
		cond, args = cond+` AND `+c, append(args, ca...)
	}
	if q.PublicID != "" {
		add(`r.PublicID = ?`, []any{q.PublicID}, `PublicID = ?`, []any{q.PublicID})
	}
	like, likeArgs := metaNarrow(rowMetaJSON("r."), q.Meta)
	if like != "" {
		add(like, anys(likeArgs), `1 = 1`, nil)
	}
	for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
		add("", nil, `JSONHas(RunMeta, ?) AND JSONExtractString(RunMeta, ?) = ?`, []any{k, k, q.Meta[k]})
	}
	of := func(column string, keys []obsdb.SessionKey) {
		ids := make([]any, len(keys))
		for i, k := range keys {
			ids[i] = k.ID
		}
		in, a := keysIn("Namespace, "+column, keys)
		add(`r.`+column+` IN (`+placeholders(len(ids))+`)`, ids, in, a)
	}
	if len(q.Parents) > 0 {
		of("SessionParent", q.Parents)
	}
	if len(q.Keys) > 0 {
		of("SessionID", q.Keys)
	}
	if q.Namespace != nil {
		add("", nil, `Namespace = ?`, []any{*q.Namespace})
	}
	if q.IDPrefix != "" { // bytes, no wildcard, no case folding
		add(`startsWith(r.SessionID, ?)`, []any{q.IDPrefix}, `startsWith(SessionID, ?)`, []any{q.IDPrefix})
	}
	if q.Compacted {
		markers := `SELECT e.Namespace, e.SessionId FROM weft_session_events AS e WHERE e.Kind = 'compaction'`
		if q.PublicID == "" {
			add("", nil, `(Namespace, SessionID) IN (`+markers+`)`, nil)
		} else {
			add("", nil, `(Namespace, SessionID) IN (`+markers+` AND e.PublicId = ?)`, []any{q.PublicID})
		}
	}
	having := `1 = 1`
	if q.Agent != "" {
		having, args = having+` AND max(Agent) = ?`, append(args, q.Agent)
	}
	switch q.Lineage {
	case "":
	case obsdb.LineageChild:
		having += ` AND max(SessionParent) != ''`
	case obsdb.LineageFork:
		having += ` AND max(JSONExtractString(RunMeta, '` + obsdb.SessionForkedFromKey + `')) != ''`
	default:
		having += ` AND 0`
	}
	columns := `max(ParentRunID) AS ParentRunID, max(CallerRunID) AS CallerRunID, max(Namespace) AS Namespace, max(SessionID) AS SessionID,
		max(PublicID) AS PublicID, max(Agent) AS Agent, max(SessionParent) AS SessionParent, max(LastSeen) AS LastSeen`
	if len(q.Meta) > 0 || q.Lineage == obsdb.LineageFork {
		columns += `, ` + metaUnion + ` AS RunMeta`
	}
	return `SELECT Namespace, SessionID, max(LastSeen) AS Seen FROM (SELECT RunId, ` + columns + ` FROM weft_runs
		WHERE ` + strings.Join(or1(narrow), " AND ") + ` GROUP BY RunId HAVING max(IsRun) = 1)
		WHERE ` + cond + cut.where() + ` GROUP BY Namespace, SessionID HAVING ` + having, slices.Concat(narrowArgs, args)
}

// ownTurnCH is the own-turn rule over a collapsed run row (the SQLite
// backend's): linked to no run, no parent and no caller. A Subagent
// child or a Generate inside a handler inherits the session id through
// ctx metadata and is neither.
const ownTurnCH = `(ParentRunID = '' AND CallerRunID = '')`

func (s sessions) Facts(ctx context.Context, keys []obsdb.SessionKey) (f turns.Facts, err error) {
	if f.Runs, err = s.runsOf(ctx, "SessionID", keys); err != nil {
		return f, err
	}
	if err = turns.Lost(ctx, s, rowPtrs(f.Runs)); err != nil {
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
	if f.Calls, err = s.Calls(ctx, dedup(linked)); err != nil {
		return f, err
	}
	if f.Helpers, err = s.runsOf(ctx, "SessionParent", keys); err != nil {
		return f, err
	}
	if err = turns.Lost(ctx, s, rowPtrs(f.Helpers)); err != nil {
		return f, err
	}
	if f.Events, err = s.Events(ctx, keys, turns.EventKinds); err != nil {
		return f, err
	}
	if parents := turns.Parents(f.Runs); len(parents) > 0 {
		f.ParentCalls, err = s.Events(ctx, parents, turns.HelperCalls)
	}
	return f, err
}

// runsOf are the session runs whose column — SessionID or SessionParent,
// both bloom-indexed — with their namespace is one of keys.
func (s sessions) runsOf(ctx context.Context, column string, keys []obsdb.SessionKey) ([]obsdb.RunRow, error) {
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.ID
	}
	in, args := keysIn("Namespace, "+column, keys)
	return s.d.narrowRuns(ctx, s.now, s.cut, runIDsBy(column, len(ids)), anys(ids),
		in+` AND SessionID != ''`, args)
}

// Events are the sessions' events of the kinds; of the receipts those
// that may drop a message.
func (s sessions) Events(ctx context.Context, keys []obsdb.SessionKey, kinds []string) ([]obsdb.SessionEvent, error) {
	in, args := keysIn("Namespace, SessionId", keys)
	return s.d.queryEvents(ctx, in+` AND `+eventKindIn+` AND (EventName != 'weft.thread.receipt' OR position(Body, '"dropped"') > 0)`,
		append(args, kinds)...)
}

func (s sessions) SessionsWith(ctx context.Context, kinds []string) ([]obsdb.SessionKey, error) {
	rs, err := s.d.conn.Query(ctx, `SELECT DISTINCT Namespace, SessionId FROM weft_session_events WHERE `+eventKindIn, kinds)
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
	out := map[string]string{}
	for len(runs) > 0 {
		n := idChunk(runs)
		rs, err := s.d.conn.Query(ctx, "SELECT RunId, "+promptExpr+" FROM ("+searchWindowed(" AND RunId IN ("+placeholders(n)+")")+") GROUP BY RunId", anys(runs[:n])...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id, prompt string
			if err := rs.Scan(&id, &prompt); err != nil {
				_ = rs.Close()
				return nil, err
			}
			out[id] = prompt
		}
		_ = rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
		runs = runs[n:]
	}
	return out, nil
}

func (s sessions) Transcripts(ctx context.Context, runs, inputs []string) (map[string][]obsdb.TranscriptBatch, error) {
	return s.d.Transcripts(ctx, runs, inputs)
}

func (s sessions) Rows(ctx context.Context, ids []string) (out []obsdb.RunRow, err error) {
	for len(ids) > 0 {
		n := idChunk(ids)
		rows, err := s.d.queryRunRows(ctx, s.now, "SELECT "+runFinalColumns+" FROM weft_runs FINAL WHERE RunId IN ("+placeholders(n)+") AND IsRun = 1"+s.cut.where(), anys(ids[:n])...)
		if err != nil {
			return nil, err
		}
		out, ids = append(out, rows...), ids[n:]
	}
	return out, s.d.fillCounts(ctx, rowPtrs(out), s.cut)
}
