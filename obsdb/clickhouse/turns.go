package clickhouse

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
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

func (d *DB) OpenWaits(ctx context.Context, q obsdb.OpenWaitQuery) (_ obsdb.OpenWaitPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.OpenWaitPage{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions(ctx)
	return turns.OpenWaits(ctx, s, q, s.now)
}

func (d *DB) Family(ctx context.Context, q obsdb.FamilyQuery) (_ obsdb.Family, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.Family{}, err
	}
	defer d.closedErr(&err)
	s := d.sessions(ctx)
	return turns.ReadFamily(ctx, s, q, s.now)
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

func (l links) TraceRuns(ctx context.Context, steps []turns.Steps) (out []obsdb.RunRow, err error) {
	for traces, from, to := spanned(steps); len(traces) > 0; {
		n := idChunk(traces)
		args := anys(traces[:n])
		rows, err := l.d.narrowRuns(ctx, l.now, l.cut, runIDsBy("TraceID", n), args,
			"TraceID IN ("+placeholders(n)+") AND FirstStep >= ? AND FirstStep < ?", append(args, from, to))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if holds(steps, r.TraceID, r.FirstStep) {
				out = append(out, r)
			}
		}
		traces = traces[n:]
	}
	return out, nil
}

// spanned are the traces of steps, ordered by trace, and the range all of
// the steps are in: one statement reads the traces, holds keeps the
// steps.
func spanned(steps []turns.Steps) (traces []string, from, to int) {
	for i, s := range steps {
		if i == 0 || s.Trace != steps[i-1].Trace {
			traces = append(traces, s.Trace)
		}
		if i == 0 {
			from = s.From
		}
		from, to = min(from, s.From), max(to, s.To)
	}
	return traces, from, to
}

func holds(steps []turns.Steps, trace string, step int) bool {
	i, _ := slices.BinarySearchFunc(steps, step, func(s turns.Steps, step int) int {
		if c := strings.Compare(s.Trace, trace); c != 0 {
			return c
		}
		return cmp.Compare(s.To, step+1)
	})
	return i < len(steps) && steps[i].Has(trace, step)
}

// Calls and TraceCalls read the call spans by otel_traces' RunId or
// TraceId, both bloom-indexed. A span under an id that is no run
// (weft_runs' IsRun) is a call's.
func (l links) Calls(ctx context.Context, ids []string) (out []turns.Call, err error) {
	for len(ids) > 0 {
		n := idChunk(ids)
		found, err := l.callsOf(ctx, callsSQL("RunId", n, ""), append(anys(ids[:n]), 0, math.MaxInt32))
		if err != nil {
			return nil, err
		}
		out, ids = append(out, found...), ids[n:]
	}
	return out, nil
}

func (l links) TraceCalls(ctx context.Context, steps []turns.Steps) ([]turns.Call, error) {
	return l.traceCalls(ctx, steps, "")
}

func (l links) ProblemCalls(ctx context.Context, steps []turns.Steps) ([]turns.Call, error) {
	return l.traceCalls(ctx, steps, ` AND (StatusCode IN ('Error', 'STATUS_CODE_ERROR') OR mapContains(SpanAttributes, 'weft.tool.truncated_bytes') OR mapContains(SpanAttributes, 'weft.tool.args_repaired'))`)
}

func (l links) traceCalls(ctx context.Context, steps []turns.Steps, cond string) (out []turns.Call, err error) {
	for traces, from, to := spanned(steps); len(traces) > 0; {
		n := idChunk(traces)
		found, err := l.callsOf(ctx, callsSQL("TraceId", n, cond), append(anys(traces[:n]), from, to))
		if err != nil {
			return nil, err
		}
		for _, c := range found {
			if holds(steps, c.TraceID, c.Step) {
				out = append(out, c)
			}
		}
		traces = traces[n:]
	}
	return out, nil
}

// stepOf is a span's step, NULL for none.
const stepOf = "toInt32OrNull(SpanAttributes['weft.step.index'])"

// callsSQL is the calls of the spans whose column is one of n values and
// whose step is in a range, and that cond (" AND …", or empty) keeps; it
// takes these binds twice.
func callsSQL(column string, n int, cond string) string {
	in := column + " IN (" + placeholders(n) + ") AND RunId != '' AND " + stepOf + " >= ? AND " + stepOf + " < ?" + cond
	return `SELECT RunId, SpanAttributes['gen_ai.tool.call.id'], TraceId, SpanAttributes['gen_ai.tool.name'], assumeNotNull(` + stepOf + `) AS Step, SpanId,
		StatusCode IN ('Error', 'STATUS_CODE_ERROR'), SpanAttributes['error.type'], SpanAttributes['weft.tool.denied'] = 'true',
		SpanAttributes['weft.tool.truncated_bytes'], SpanAttributes['weft.tool.args_repaired'] = 'true' FROM otel_traces
		WHERE ` + in + `
		AND RunId NOT IN (SELECT r.RunId FROM weft_runs AS r WHERE r.IsRun = 1 AND r.RunId IN (SELECT RunId FROM otel_traces WHERE ` + in + `))`
}

func (l links) callsOf(ctx context.Context, sql string, args []any) ([]turns.Call, error) {
	rs, err := l.d.conn.Query(ctx, sql, slices.Concat(args, args)...)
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

// spentSQL is what the calls and children of the runs a subquery, used
// three times, selects come to. A summary's call is on no step and in no
// run's usage.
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
	return `SELECT max(k.ParentRunID) AS kParent, max(k.InputTokens) AS kIn, max(k.OutputTokens) AS kOut, max(k.CachedInputTokens) AS kCached, max(k.CacheWriteTokens) AS kWrite, max(k.ReasoningTokens) AS kReasoning, max(k.Finished) AS kFin
		FROM weft_runs AS k WHERE k.RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE r.ParentRunID IN (` + ids + `))
		GROUP BY k.RunId HAVING kParent IN (` + ids + `) AND startsWith(k.RunId, concat(kParent, '/'))` + cut.over("max(k.LastSeen)")
}

func (l links) Answered(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error) {
	return l.spent(ctx, ids, func(in string) string {
		return `SELECT sRun, sProvider, sModel, sum(sIn), sum(sOut), sum(sCached), sum(sCacheWrite), sum(sReasoning)
			FROM (` + statsSpans(in, ``) + `) WHERE sOp = 'chat' AND sStep >= 0 GROUP BY sRun, sProvider, sModel`
	})
}

func (l links) Unspanned(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error) {
	use := func(key string) string { return `max(JSONExtractInt(Body, 'usage', '` + key + `'))` }
	return l.spent(ctx, ids, func(in string) string {
		return `SELECT RunId, '', rModel, sum(rIn), sum(rOut), sum(rCached), sum(rWrite), sum(rReasoning) FROM (
			SELECT RunId, max(Model) AS rModel, ` + use("input_tokens") + ` AS rIn, ` + use("output_tokens") + ` AS rOut, ` + use("cached_input_tokens") + ` AS rCached,
				` + use("cache_write_tokens") + ` AS rWrite, ` + use("reasoning_tokens") + ` AS rReasoning
			FROM weft_records WHERE RunId IN (` + in + `) AND Kind = 'event' AND EventType = 'step_finish' AND Step >= 0
				AND (RunId, Step) NOT IN (SELECT RunId, assumeNotNull(` + stepOf + `) FROM otel_traces WHERE RunId IN (` + in + `) AND ` + stepOf + ` >= 0 AND ` + statsOp + ` = 'chat')
			GROUP BY RunId, Step) GROUP BY RunId, rModel`
	})
}

func (l links) Held(ctx context.Context, ids []string) (map[string]core.Usage, error) {
	kids, err := l.spent(ctx, ids, func(in string) string {
		return `SELECT kParent, '', '', sum(kIn), sum(kOut), sum(kCached), sum(kWrite), sum(kReasoning) FROM (` + heldSQL(in, l.cut) + `) GROUP BY kParent`
	})
	out := make(map[string]core.Usage, len(kids))
	for id, parts := range kids {
		out[id] = parts[0].Usage
	}
	return out, err
}

// spent reads the rows of q, which names the ids twice.
func (l links) spent(ctx context.Context, ids []string, q func(in string) string) (map[string][]obsdb.ModelUsage, error) {
	out := map[string][]obsdb.ModelUsage{}
	for len(ids) > 0 {
		n := idChunk(ids)
		rs, err := l.d.conn.Query(ctx, q(placeholders(n)), slices.Repeat(anys(ids[:n]), 2)...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id string
			var m obsdb.ModelUsage
			u := &m.Usage
			if err := rs.Scan(&id, &m.Provider, &m.Model, &u.InputTokens, &u.OutputTokens, &u.CachedInputTokens, &u.CacheWriteTokens, &u.ReasoningTokens); err != nil {
				_ = rs.Close()
				return nil, err
			}
			out[id] = append(out[id], m)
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
	max(Turn) AS Turn, min(FirstStep) AS FirstStep, ` + runSteps + ` AS Steps, max(StepBegun) AS StepBegun, max(Pending) AS Pending,
	max(StoppedBy) AS StoppedBy, max(ErrorType) AS ErrorType, min(Started) AS Started, max(LastSeen) AS LastSeen,
	max(Finished) AS Finished, max(greatest(FinishedOK, RootEnded)) AS Ended, max(Failed) AS Failed,
	max(Provider) AS Provider, max(Model) AS Model, max(Derived) AS Derived,
	max(InputTokens) AS InputTokens, max(OutputTokens) AS OutputTokens, max(CachedInputTokens) AS CachedInputTokens,
	max(CacheWriteTokens) AS CacheWriteTokens, max(ReasoningTokens) AS ReasoningTokens, max(CalledSubagent) AS CalledSubagent,
	max(ManifestHash) AS ManifestHash, max(InstructionsHash) AS InstructionsHash,
	groupUniqArrayArray(Problems) AS Problems, max(SessionParent) AS SessionParent, ` + metaUnion + ` AS RunMeta`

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
		var turn, steps, begun, pending int32
		var first *int32
		var ended, failed bool
		var problems []string
		var meta string
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.CallerRunID, &r.ResumedFrom, &r.TraceID, &r.Agent,
			&r.Namespace, &r.SessionID, &r.PublicID, &turn, &first, &steps, &begun, &pending,
			&r.StoppedBy, &r.ErrorType, &r.Started, &r.LastSeen, &r.Finished, &ended, &failed, &r.Provider, &r.Model, &r.Derived,
			&r.Usage.InputTokens, &r.Usage.OutputTokens, &r.Usage.CachedInputTokens,
			&r.Usage.CacheWriteTokens, &r.Usage.ReasoningTokens, &r.CalledSubagent, &r.ManifestHash, &r.InstructionsHash, &problems, &meta); err != nil {
			return nil, err
		}
		if r.Meta, err = metaOf(meta); err != nil {
			return nil, fmt.Errorf("clickhouse: run %s: %w", r.ID, err)
		}
		r.Problems = obsdb.CountProblems(problems)
		r.Turn, r.FirstStep, r.AnsweredSteps, r.Pending = int(turn), stepOrNone(first), int(steps), int(pending)
		r.Steps = turns.CountSteps(r.AnsweredSteps, int(begun), r.FirstStep)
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
	var g errgroup.Group
	g.Go(func() (err error) {
		if f.Runs, err = s.runsOf(ctx, "SessionID", keys); err != nil {
			return err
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
			return err
		}
		return turns.Spend(ctx, s, rowPtrs(f.Runs))
	})
	g.Go(func() (err error) {
		if f.Subagents, err = s.runsOf(ctx, "SessionParent", keys); err != nil {
			return err
		}
		return turns.Spend(ctx, s, rowPtrs(f.Subagents))
	})
	g.Go(func() (err error) { f.Events, err = s.Events(ctx, keys, turns.EventKinds); return err })
	if err := g.Wait(); err != nil {
		return f, err
	}
	if parents := turns.Parents(f.Runs); len(parents) > 0 {
		f.ParentCalls, err = s.Events(ctx, parents, turns.SubagentCalls)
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
	return s.sessionsIn(ctx, `SELECT DISTINCT Namespace, SessionId FROM weft_session_events WHERE `+eventKindIn, kinds)
}

// SessionsAsking scans the approvals' records, narrowly: a closed one
// costs its row and no more. A request is closed as turns.approvals says.
func (s sessions) SessionsAsking(ctx context.Context, now time.Time) ([]obsdb.SessionKey, error) {
	return s.sessionsIn(ctx, `WITH a AS (
		SELECT Namespace, SessionId, TurnKey, `+eventKind+` AS Event, Time, JSONExtractString(Body, 'wait_id') AS Wait, JSONExtractString(Body, 'call_id') AS Call,
			if(JSONExtractString(Body, 'entry') = '', toString(Time), JSONExtractString(Body, 'entry')) AS Entry,
			if(JSONExtractString(Body, 'refused') = '', JSONExtractString(Body, 'outcome'), '') AS Outcome,
			JSONExtractString(Body, 'revision_of') != '' AS Revises, JSONExtractInt(Body, 'quorum') AS Quorum,
			parseDateTime64BestEffortOrNull(JSONExtractString(Body, 'expiry'), 9, 'UTC') AS Expiry
		FROM weft_session_events WHERE `+eventKindIn+`
	)
	SELECT DISTINCT Namespace, SessionId FROM (
		SELECT Namespace, SessionId, TurnKey, Wait, anyIf(Call, Event = 'approval.request') AS Call,
			minIf(Time, Event = 'approval.request') AS Asked
		FROM a WHERE Event != 'grant.use'
		GROUP BY Namespace, SessionId, TurnKey, Wait
		HAVING countIf(Event = 'approval.request') > 0
			AND countIf(Outcome IN ('deny', 'edit', 'resolve', 'resolve_error', 'expired', 'canceled')) = 0
			AND uniqExactIf(Entry, Outcome = 'approve') + max(Revises) < greatest(max(Quorum), 1)
			AND ifNull(max(Expiry) > ? OR toYear(max(Expiry)) < 1971, 1)
	) AS r
	LEFT JOIN (
		SELECT Namespace, SessionId, TurnKey, Call, max(Time) AS Used FROM a
		WHERE Event = 'grant.use' GROUP BY Namespace, SessionId, TurnKey, Call
	) AS g USING (Namespace, SessionId, TurnKey, Call)
	WHERE g.Used < r.Asked`, turns.ApprovalKinds, now)
}

func (s sessions) sessionsIn(ctx context.Context, q string, args ...any) ([]obsdb.SessionKey, error) {
	rs, err := s.d.conn.Query(ctx, q, args...)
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

func (s sessions) Started(ctx context.Context, ids []string) (out []obsdb.RunRow, err error) {
	for len(ids) > 0 {
		n := idChunk(ids)
		of := anys(ids[:n])
		rows, err := s.d.narrowRuns(ctx, s.now, s.cut, "("+runIDsBy("ParentRunID", n)+" OR "+runIDsBy("CallerRunID", n)+" OR "+runIDsBy("ResumedFrom", n)+")",
			slices.Concat(of, of, of), "1 = 1", nil)
		if err != nil {
			return nil, err
		}
		out, ids = append(out, rows...), ids[n:]
	}
	return out, nil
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

func (d *DB) StepRecords(ctx context.Context, steps []obsdb.RunSteps) (_ map[string]obsdb.StepRecords, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return turns.StepRecords(ctx, d.sessions(ctx), steps)
}

func (d *DB) IssueRecords(ctx context.Context, runs []string) (_ map[string]obsdb.StepRecords, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return turns.IssueRecords(ctx, d.sessions(ctx), runs)
}

func (s sessions) IssueSpans(ctx context.Context, runs []string) (out []obsdb.Span, err error) {
	const failed = `StatusCode IN ('Error', 'STATUS_CODE_ERROR')`
	for len(runs) > 0 {
		n := idChunk(runs)
		spans, err := s.d.querySpans(ctx, "SELECT "+spanColumns+` FROM otel_traces WHERE RunId IN (?) AND (`+failed+`
			OR hasAny(mapKeys(SpanAttributes), ['weft.tool.denied', 'weft.tool.truncated_bytes', 'weft.tool.args_repaired', 'weft.tap.panics'])
			OR SpanAttributes['weft.attempt.layer'] = 'fallback'
			OR SpanName = 'attempt' AND ParentSpanId IN (SELECT ParentSpanId FROM otel_traces WHERE RunId IN (?) AND SpanName = 'attempt' AND `+failed+`))`+spanDedup, runs[:n], runs[:n])
		if err != nil {
			return nil, err
		}
		out, runs = append(out, spans...), runs[n:]
	}
	return out, nil
}

func (s sessions) FailedResults(ctx context.Context, runs []string) (map[string][]obsdb.PosEvent, error) {
	return s.d.eventsBy(ctx, `EventType = 'tool_finish' AND position(Body, '"is_error":true') > 0`, runs)
}

// ranges are the runs of steps with where each one's range starts and
// ends, as binds of one statement (idChunk); rest are those left.
func ranges(steps []obsdb.RunSteps) (ids []string, from, to []int64, rest []obsdb.RunSteps) {
	for _, s := range steps {
		ids = append(ids, s.Run)
	}
	n := idChunk(ids)
	for _, s := range steps[:n] {
		from, to = append(from, int64(s.From)), append(to, int64(s.To))
	}
	return ids[:n], from, to, steps[n:]
}

// inRange is whether column of a row of run RunId is in the run's range:
// the binds are the runs, where each starts, the runs, where each ends.
func inRange(column string) string {
	return column + " >= " + ofRun + " AND " + column + " < " + ofRun
}

// ofRun is the value the second bind has for run RunId of the first.
const ofRun = "transform(RunId, ?, CAST(?, 'Array(Int64)'), toInt64(0))"

func (s sessions) StepSpans(ctx context.Context, steps []obsdb.RunSteps) (out []obsdb.Span, err error) {
	for len(steps) > 0 {
		ids, from, to, rest := ranges(steps)
		spans, err := s.d.querySpans(ctx, "SELECT "+spanColumns+" FROM otel_traces WHERE RunId IN (?) AND "+inRange("ifNull("+stepOf+", -1)")+spanDedup, ids, ids, from, ids, to)
		if err != nil {
			return nil, err
		}
		out, steps = append(out, spans...), rest
	}
	return out, nil
}

func (s sessions) CallSpans(ctx context.Context, calls []turns.Call) (out []obsdb.Span, err error) {
	ids := map[string][]string{}
	for _, c := range calls {
		ids[c.TraceID] = append(ids[c.TraceID], c.ID)
	}
	for trace, ids := range ids {
		for len(ids) > 0 {
			n := idChunk(ids)
			spans, err := s.d.querySpans(ctx, callSpans(n)+spanDedup, slices.Concat([]any{trace}, anys(ids[:n]))...)
			if err != nil {
				return nil, err
			}
			out, ids = append(out, spans...), ids[n:]
		}
	}
	return out, nil
}

func (s sessions) StockSpans(ctx context.Context, run string) ([]obsdb.Span, error) {
	return s.d.RunSpans(ctx, run)
}

func (s sessions) StepMessages(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.TranscriptBatch, error) {
	out := map[string][]obsdb.TranscriptBatch{}
	for len(steps) > 0 {
		ids, from, to, rest := ranges(steps)
		if err := s.d.messages(ctx, "RunId IN (?) AND Input != 1 AND "+inRange("Step"), []any{ids, ids, from, ids, to}, nil, out); err != nil {
			return nil, err
		}
		steps = rest
	}
	for run := range out {
		out[run] = obsdb.DedupBatches(out[run])
	}
	return out, nil
}

func (s sessions) StepEvents(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.PosEvent, error) {
	out := map[string][]obsdb.PosEvent{}
	for len(steps) > 0 {
		ids, from, to, rest := ranges(steps)
		if err := s.stepEvents(ctx, ids, from, to, out); err != nil {
			return nil, err
		}
		steps = rest
	}
	return out, nil
}

func (s sessions) stepEvents(ctx context.Context, ids []string, from, to []int64, out map[string][]obsdb.PosEvent) error {
	// Where the ranges start and end, by position.
	rs, err := s.d.conn.Query(ctx, `SELECT RunId, minIf(Pos, Step >= `+ofRun+` AND Step < `+ofRun+`), countIf(Step >= `+ofRun+` AND Step < `+ofRun+`),
		minIf(Pos, Step >= `+ofRun+`), countIf(Step >= `+ofRun+`)
		FROM weft_records WHERE RunId IN (?) AND Kind = 'event' AND EventType = 'step_start' AND Step >= 0 GROUP BY RunId`,
		ids, from, ids, to, ids, from, ids, to, ids, to, ids, to, ids)
	if err != nil {
		return err
	}
	type bounds struct{ lo, hi int64 }
	at := map[string]bounds{}
	for i, id := range ids {
		at[id] = bounds{math.MaxInt64, math.MaxInt64}
		if from[i] < 0 {
			at[id] = bounds{0, math.MaxInt64}
		}
	}
	for rs.Next() {
		var id string
		var lo, hi int64
		var starts, ends uint64
		if err := rs.Scan(&id, &lo, &starts, &hi, &ends); err != nil {
			_ = rs.Close()
			return err
		}
		b := at[id]
		if starts > 0 {
			b.lo = min(b.lo, lo)
		}
		if ends > 0 {
			b.hi = hi
		}
		at[id] = b
	}
	_ = rs.Close()
	if err := rs.Err(); err != nil {
		return err
	}
	los, his := make([]int64, len(ids)), make([]int64, len(ids))
	for i, id := range ids {
		los[i], his[i] = at[id].lo, at[id].hi
	}
	if rs, err = s.d.conn.Query(ctx, `SELECT RunId, Pos, Time, Body, Content, TruncatedBytes, Model FROM weft_records FINAL
		WHERE RunId IN (?) AND Kind = 'event' AND Pos >= `+ofRun+` AND Pos <= `+ofRun+` ORDER BY RunId, Pos`, ids, ids, los, ids, his); err != nil {
		return err
	}
	return scanEvents(rs, out)
}

func (d *DB) Steered(ctx context.Context, runs []string) (_ map[string][]obsdb.PosEvent, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return d.eventsBy(ctx, "EventType = 'steered'", runs)
}

// eventsBy are the runs' events that where keeps, by run.
func (d *DB) eventsBy(ctx context.Context, where string, runs []string) (map[string][]obsdb.PosEvent, error) {
	out := map[string][]obsdb.PosEvent{}
	for len(runs) > 0 {
		n := idChunk(runs)
		rs, err := d.conn.Query(ctx, `SELECT RunId, Pos, Time, Body, Content, TruncatedBytes, Model FROM weft_records FINAL
			WHERE RunId IN (?) AND Kind = 'event' AND `+where+` ORDER BY RunId, Pos`, runs[:n])
		if err != nil {
			return nil, err
		}
		if err := scanEvents(rs, out); err != nil {
			return nil, err
		}
		runs = runs[n:]
	}
	return out, nil
}

// scanEvents reads events by run, and closes rs.
func scanEvents(rs driver.Rows, out map[string][]obsdb.PosEvent) error {
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var id string
		var ev obsdb.PosEvent
		if err := rs.Scan(&id, &ev.Pos, &ev.Time, &ev.Event, &ev.Content, &ev.TruncatedBytes, &ev.Model); err != nil {
			return err
		}
		ev.Time = timeOf(ev.Time)
		out[id] = append(out[id], ev)
	}
	return rs.Err()
}
