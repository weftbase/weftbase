package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// Deletion and retention on ClickHouse: lightweight
// DELETE FROM … WHERE (GA since ClickHouse 23.3, below the schema's own
// 25.6 floor — README.md; the tables are all
// MergeTree-family, none carries a projection) on obsdb's tables only —
// otel_traces, otel_logs, weft_records, weft_deltas, weft_session_events,
// weft_runs. Deleted
// rows are masked at once (every read, FINAL included, skips them) and
// leave the parts at the next merge; Vacuum forces that merge. The
// tables' TTLs (TTL, DefaultContentTTL, DefaultMetaTTL) stay as they
// are: the server's retention is additive.

// deleteChunk bounds one IN list.
const deleteChunk = 400

// deletion is what one deleteRows deletes: the runs and calls ids, for
// the sessions owners (obsdb.SplitRuns), with a session's key every row
// that names it, and parts of runs that stay.
type deletion struct {
	ids    []string
	owners []obsdb.SessionKey
	key    obsdb.SessionKey
	parts  []obsdb.RunPart
}

// DeleteRun removes a run and its subagent children (obsdb.DB): the
// children first, for the run's calls are what a retry finds them by. With
// a session's last run goes the rest of the session.
func (d *DB) DeleteRun(ctx context.Context, id string) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	if err := d.runExists(ctx, id); err != nil {
		return err
	}
	// Whose it is: the sessions its rows name, or their traces do.
	parts, err := d.partsOf(ctx, []string{id})
	if err != nil {
		return err
	}
	keys, err := d.queryTuples(ctx, 2, `SELECT DISTINCT Namespace, SessionID FROM weft_runs WHERE RunId = ? AND SessionID != ''`, id)
	if err != nil {
		return err
	}
	var traces []string
	for _, p := range parts {
		if p.Session.IsZero() {
			traces = append(traces, p.TraceID)
		} else {
			keys = append(keys, []string{p.Session.Namespace, p.Session.ID})
		}
	}
	if err := inChunks(dedup(traces), func(ph string, args []any) error {
		got, err := d.queryTuples(ctx, 2, `SELECT DISTINCT Namespace, SessionId FROM otel_traces WHERE SessionId != '' AND TraceId IN (`+ph+`)`, args...)
		keys = append(keys, got...)
		return err
	}); err != nil {
		return err
	}
	var owners []obsdb.SessionKey
	for _, k := range keys {
		if o := (obsdb.SessionKey{Namespace: k[0], ID: k[1]}); !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	// What its calls started names the call.
	names, err := d.namesOf(ctx, id, runsCut{})
	if err != nil {
		return err
	}
	del := deletion{ids: append([]string{id}, names.Calls...), owners: owners}
	tree, err := d.closure(ctx, del.ids)
	if err != nil {
		return err
	}
	// The last run of a session takes the rest of it along: the rest
	// first, for the run's row is what a retry starts from.
	for _, k := range owners {
		rest, err := d.sessionDeletion(ctx, k)
		if err != nil {
			return err
		}
		runs, err := d.closure(ctx, rest.ids)
		if err != nil {
			return err
		}
		runs = slices.DeleteFunc(runs, func(r string) bool { return slices.Contains(tree, r) })
		left := false
		if err := inChunks(runs, func(ph string, args []any) error {
			got, err := d.queryIDs(ctx, `SELECT RunId FROM weft_runs WHERE IsRun = 1 AND RunId IN (`+ph+`) LIMIT 1`, args...)
			left = left || len(got) > 0
			return err
		}); err != nil {
			return err
		}
		if left {
			continue
		}
		rest.ids = slices.DeleteFunc(rest.ids, func(r string) bool { return r == id })
		if err := d.deleteTree(ctx, rest); err != nil {
			return err
		}
	}
	return d.deleteTree(ctx, del)
}

// DeleteSession removes everything stored of a session (obsdb.DB; the
// SQLite backend's rule): its runs and their children, and every row
// that names it, run row or not.
func (d *DB) DeleteSession(ctx context.Context, key obsdb.SessionKey) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	if key.IsZero() {
		return fmt.Errorf("%w: session %q", obsdb.ErrNotFound, key.ID)
	}
	var runs, spans, logs, events uint64
	if err := d.conn.QueryRow(ctx, `SELECT (SELECT count() FROM weft_runs WHERE Namespace = ? AND SessionID = ?),
		(SELECT count() FROM otel_traces WHERE `+spansOf+`), (SELECT count() FROM otel_logs WHERE `+logsOf+`),
		(SELECT count() FROM weft_session_events WHERE Namespace = ? AND SessionId = ?)`,
		key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID).Scan(&runs, &spans, &logs, &events); err != nil {
		return err
	}
	if runs+spans+logs+events == 0 {
		return fmt.Errorf("%w: session %s", obsdb.ErrNotFound, key)
	}
	del, err := d.sessionDeletion(ctx, key)
	if err != nil {
		return err
	}
	return d.deleteTree(ctx, del)
}

// sessionDeletion is a session whole: every run and call its rows name
// (the row of a run two sessions share names one of them).
func (d *DB) sessionDeletion(ctx context.Context, key obsdb.SessionKey) (deletion, error) {
	ids, err := d.queryIDs(ctx, `SELECT DISTINCT RunId FROM (
			SELECT RunId FROM weft_runs WHERE Namespace = ? AND SessionID = ?
			UNION ALL SELECT RunId FROM otel_traces WHERE `+spansOf+` AND RunId != ''
			UNION ALL SELECT LogAttributes['weft.run.id'] AS RunId FROM otel_logs WHERE `+logsOf+`
				AND LogAttributes['weft.run.id'] != '' AND LogAttributes['weft.record'] NOT IN ('thread', 'compaction'))`,
		key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID)
	return deletion{ids: ids, owners: []obsdb.SessionKey{key}, key: key}, err
}

// deleteTree deletes the runs' descendants, then del.
func (d *DB) deleteTree(ctx context.Context, del deletion) error {
	all, err := d.closure(ctx, del.ids)
	if err != nil {
		return err
	}
	if _, err := d.deleteRows(ctx, deletion{ids: all[len(dedup(del.ids)):], owners: del.owners}); err != nil {
		return err
	}
	_, err = d.deleteRows(ctx, del)
	return err
}

// partsOf is the stored parts of the run ids.
func (d *DB) partsOf(ctx context.Context, ids []string) (out []obsdb.RunPart, err error) {
	err = inChunks(ids, func(ph string, args []any) error {
		got, err := d.queryTuples(ctx, 4, `SELECT DISTINCT RunId, TraceId, if(SessionId = '', '', Namespace), SessionId FROM otel_traces WHERE RunId IN (`+ph+`)
			UNION DISTINCT SELECT DISTINCT LogAttributes['weft.run.id'], TraceId, if(LogAttributes['weft.session.id'] = '', '', LogAttributes['weft.session.namespace']), LogAttributes['weft.session.id']
			FROM otel_logs WHERE LogAttributes['weft.run.id'] IN (`+ph+`)`, append(args, args...)...)
		for _, r := range got {
			out = append(out, obsdb.RunPart{RunID: r[0], TraceID: r[1], Session: obsdb.SessionKey{Namespace: r[2], ID: r[3]}})
		}
		return err
	})
	return out, err
}

// spansOf and logsOf are otel_traces' and otel_logs' rows of one
// session; two binds each, its key.
const (
	spansOf = `Namespace = ? AND SessionId = ?`
	logsOf  = `LogAttributes['weft.session.namespace'] = ? AND LogAttributes['weft.session.id'] = ?`
)

// Sweep deletes the runs not running whose LastSeen is before the
// cutoff, each with its whole group, or none of it (turns.Sweepable:
// obsdb.DB). The groups are read once; the deletion goes in passes of
// obsdb.SweepBatch of them, so a large backlog is a bounded round of
// mutations at a time rather than one storm. Then what no run row stands
// for goes by its own time: the calls' spans (sweepParts), the sessions'
// records (sweepSessions), and what names neither (sweepUnowned).
func (d *DB) Sweep(ctx context.Context, before time.Time, over func(context.Context, []string) ([]string, error)) (n int, err error) {
	if err := d.checkOpen(); err != nil {
		return 0, err
	}
	defer d.closedErr(&err)
	groups, err := d.sweepable(ctx, before, over)
	if err != nil {
		return 0, err
	}
	// Before the first delete: a sweep broken off has deleted some. What is
	// still to come is not swept, whatever the cutoff.
	if err := d.conn.Exec(ctx, `INSERT INTO weft_swept (Before) SELECT fromUnixTimestamp64Nano(?)`,
		min(before.UnixNano(), time.Now().UnixNano())); err != nil {
		return 0, err
	}
	for pass := range slices.Chunk(groups, caps.SweepBatch) {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		ids := slices.Concat(pass...)
		extra, err := d.deleteRows(ctx, deletion{ids: ids})
		if err != nil {
			return n, err
		}
		n += len(ids) + extra
	}
	extra, err := d.sweepParts(ctx, before)
	if err != nil {
		return n + extra, err
	}
	if err := d.sweepSessions(ctx, before); err != nil {
		return n + extra, err
	}
	return n + extra, d.sweepUnowned(ctx, before)
}

// sharedRuns are the runs whose rows two traces share, each trace with
// when the run was last heard of in it.
const sharedRuns = `SELECT RunId, TraceId, max(toUnixTimestamp64Nano(Timestamp)) AS Seen FROM otel_traces
	WHERE RunId IN (SELECT RunId FROM otel_traces WHERE RunId != '' GROUP BY RunId HAVING uniqExact(TraceId) > 1) GROUP BY RunId, TraceId`

// elsewhere are the runs last heard of, since a cutoff (two binds), in
// another trace than the one their row names.
const elsewhere = `SELECT e.RunId FROM (` + sharedRuns + `) AS e JOIN (SELECT RunId, max(TraceID) AS T FROM weft_runs GROUP BY RunId) AS w ON w.RunId = e.RunId
	GROUP BY e.RunId HAVING maxIf(e.Seen, e.TraceId != w.T) >= ? AND maxIf(e.Seen, e.TraceId = w.T) < ?`

// sweepable reads the groups of runs a sweep takes (turns.Sweepable).
func (d *DB) sweepable(ctx context.Context, before time.Time, over func(context.Context, []string) ([]string, error)) ([][]string, error) {
	const (
		runs = `(SELECT RunId, max(ParentRunID) AS P, max(CallerRunID) AS C, max(ResumedFrom) AS R, max(TraceID) AS T, max(Namespace) AS N, max(SessionID) AS S,
			max(LastSeen) AS L, max(Pending) AS W, max(greatest(FinishedOK, RootEnded, Failed)) AS E FROM weft_runs GROUP BY RunId HAVING max(IsRun) = 1)`
		isOld = `(toUnixTimestamp64Nano(L) < ? AND (E = 1 OR toUnixTimestamp64Nano(L) < ?))`
	)
	args := []any{before.UnixNano(), time.Now().Add(-obsdb.InterruptedAfter).UnixNano()}
	away, err := d.queryIDs(ctx, elsewhere, before.UnixNano(), before.UnixNano())
	if err != nil {
		return nil, err
	}
	read := func(where string, args ...any) (out []turns.SweepRun, err error) {
		rs, err := d.conn.Query(ctx, `SELECT RunId, P, C, R, T, N, S, W > 0 FROM `+runs+` WHERE `+where+` ORDER BY L, RunId`, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var r turns.SweepRun
			if err := rs.Scan(&r.ID, &r.Parent, &r.Caller, &r.ResumedFrom, &r.Trace, &r.Session.Namespace, &r.Session.ID, &r.Parked); err != nil {
				return nil, err
			}
			if slices.Contains(away, r.ID) {
				r.Trace = ""
			}
			out = append(out, r)
		}
		return out, rs.Err()
	}
	old, err := read(isOld, args...)
	if err != nil || len(old) == 0 {
		return nil, err
	}
	of := func(cols string) string {
		return `(SELECT arrayJoin([` + cols + `]) AS x FROM ` + runs + ` WHERE ` + isOld + ` AND x != '')`
	}
	young, err := read(`NOT `+isOld+` AND (T IN `+of("T")+` OR RunId IN `+of("P, C, R")+` 
		OR P IN `+of("RunId")+` OR C IN `+of("RunId")+` OR R IN `+of("RunId")+`)`, slices.Concat(args, args, args, args, args, args)...)
	if err != nil {
		return nil, err
	}
	src := d.sessions(ctx)
	if err := turns.Unpark(ctx, old, over); err != nil {
		return nil, err
	}
	waiting, err := turns.Waiting(ctx, src, old, src.now)
	if err != nil {
		return nil, err
	}
	return turns.Sweepable(old, young, waiting), nil
}

// sweepParts deletes the parts of run ids (one id in one trace) all of
// whose spans started before the cutoff that no run row stands for: no
// row holds the id (weft_runs' IsRun) — the calls a later wake of a
// session answered, and what landed after its run was deleted — or the
// row is another session's too (as their traces name them), forked from
// it, whose rows are newer (the SQLite backend's rule); a turn's calls stay
// while a run of it does. The non-weft spans and app log lines under them
// go too. It returns how many derived runs went with
// them.
func (d *DB) sweepParts(ctx context.Context, before time.Time) (n int, err error) {
	cut := before.UnixNano()
	stale, err := d.queryTuples(ctx, 2, `SELECT RunId, TraceId FROM otel_traces WHERE RunId != ''
		GROUP BY RunId, TraceId HAVING max(toUnixTimestamp64Nano(Timestamp)) < ?
		AND (RunId, TraceId) NOT IN (SELECT o.RunId, r.T FROM (SELECT DISTINCT RunId, TraceId FROM otel_traces WHERE RunId != '') AS o
			JOIN (SELECT RunId, max(TraceID) AS T FROM weft_runs WHERE RunId NOT IN (`+elsewhere+`) GROUP BY RunId HAVING max(IsRun) = 1 AND max(SessionID) != '') AS r ON r.T = o.TraceId
			WHERE r.RunId != o.RunId)
		AND (RunId NOT IN (SELECT RunId FROM weft_runs WHERE IsRun = 1)
			OR TraceId IN (SELECT TraceId FROM otel_traces WHERE SessionId != '')
				AND RunId IN (WITH shared AS (SELECT RunId FROM otel_traces WHERE RunId != '' GROUP BY RunId HAVING uniqExact(TraceId) > 1)
				SELECT r.RunId FROM (SELECT RunId, TraceId, max(toUnixTimestamp64Nano(Timestamp)) AS Seen FROM otel_traces WHERE RunId IN shared GROUP BY RunId, TraceId) AS r
				JOIN (SELECT TraceId, min((Namespace, SessionId)) AS Session FROM otel_traces WHERE SessionId != ''
					AND TraceId IN (SELECT TraceId FROM otel_traces WHERE RunId IN shared) GROUP BY TraceId) AS t ON t.TraceId = r.TraceId
				GROUP BY r.RunId HAVING uniqExact(t.Session) > 1 AND max(r.Seen) >= ?))
		AND (RunId, TraceId) NOT IN (SELECT LogAttributes['weft.run.id'], TraceId FROM otel_logs
			WHERE LogAttributes['weft.record'] IN ('delta', 'heartbeat') AND toUnixTimestamp64Nano(Timestamp) >= ?)
		ORDER BY RunId, TraceId`, cut, cut, cut, cut, cut)
	if err != nil {
		return 0, err
	}
	for start := 0; start < len(stale); start += caps.SweepBatch {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		var ids []string
		is := map[obsdb.RunPart]bool{}
		for _, s := range stale[start:min(start+caps.SweepBatch, len(stale))] {
			ids = append(ids, s[0])
			is[obsdb.RunPart{RunID: s[0], TraceID: s[1]}] = true
		}
		parts, err := d.partsOf(ctx, dedup(ids))
		if err != nil {
			return n, err
		}
		parts = slices.DeleteFunc(parts, func(p obsdb.RunPart) bool { return !is[obsdb.RunPart{RunID: p.RunID, TraceID: p.TraceID}] })
		extra, err := d.deleteRows(ctx, deletion{parts: parts})
		n += extra
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// sweepSessions deletes the sessions' thread records and compaction
// markers whose turn retention took — older than the cutoff, as all of
// their turn, and with no run of it left (one trace names both), or, under no turn, no
// run of their session — with the turn's app log lines and non-weft
// spans: its trace is the turn's alone. No run delete names them. The
// turns are read first, then deleted in chunks, so a sweep with none
// mutates nothing.
func (d *DB) sweepSessions(ctx context.Context, before time.Time) error {
	cut := before.UnixNano()
	const runsLeft = `(SELECT Namespace, SessionID, TraceID FROM weft_runs WHERE IsRun = 1 AND SessionID != '')`
	keys, err := d.queryTuples(ctx, 3, `SELECT Namespace, SessionId, TurnKey FROM weft_session_events
		GROUP BY Namespace, SessionId, TurnKey HAVING max(toUnixTimestamp64Nano(Time)) < ?
		AND if(TurnKey = '', (Namespace, SessionId) NOT IN (SELECT Namespace, SessionID FROM `+runsLeft+`),
			(Namespace, SessionId, TurnKey) NOT IN `+runsLeft+`)`, cut)
	if err != nil {
		return err
	}
	sctx := ch.Context(ctx, ch.WithSettings(ch.Settings{"mutations_sync": 2}))
	for start := 0; start < len(keys); start += deleteChunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := keys[start:min(start+deleteChunk, len(keys))]
		args := []any{cut}
		var traces []any
		for _, k := range chunk {
			args = append(args, k[0], k[1], k[2])
			if k[2] != "" {
				traces = append(traces, k[2])
			}
		}
		in := strings.TrimSuffix(strings.Repeat("(?,?,?),", len(chunk)), ",")
		// The records in otel_logs are found through the index table,
		// which goes last: a sweep cut short finds them again.
		type stmt struct {
			sql  string
			args []any
		}
		stmts := []stmt{{`DELETE FROM otel_logs WHERE toUnixTimestamp64Nano(Timestamp) < ? AND LogAttributes['weft.record'] IN ('thread', 'compaction')
			AND (LogAttributes['weft.session.namespace'], LogAttributes['weft.session.id'], ` + logTurnKey + `) IN (` + in + `)`, args}}
		if len(traces) > 0 {
			t := append([]any{cut}, traces...)
			stmts = append(stmts, stmt{`DELETE FROM otel_logs WHERE toUnixTimestamp64Nano(Timestamp) < ? AND LogAttributes['weft.run.id'] = '' AND TraceId IN (` + placeholders(len(traces)) + `)`, t},
				stmt{`DELETE FROM otel_traces WHERE toUnixTimestamp64Nano(Timestamp) < ? AND RunId = '' AND TraceId IN (` + placeholders(len(traces)) + `)`, t})
		}
		stmts = append(stmts, stmt{`DELETE FROM weft_session_events WHERE toUnixTimestamp64Nano(Time) < ? AND (Namespace, SessionId, TurnKey) IN (` + in + `)`, args})
		for _, st := range stmts {
			if err := d.conn.Exec(sctx, st.sql, st.args...); err != nil {
				return fmt.Errorf("clickhouse: sweep session records: %w", err)
			}
		}
	}
	return nil
}

// noRunOf is a row of a trace no stored run stands for (the SQLite
// backend's rule): no run or call is in the trace, no session event is
// of its turn, and the session (n, s) the row names, if any, has neither
// left.
const noRunOf = `(TraceId = '' OR TraceId NOT IN (SELECT TraceID FROM weft_runs) AND TraceId NOT IN (SELECT TraceId FROM otel_traces WHERE RunId != '')
		AND TraceId NOT IN (SELECT TurnKey FROM weft_session_events))
	AND (%[2]s = '' OR (%[1]s, %[2]s) NOT IN (SELECT Namespace, SessionID FROM weft_runs WHERE IsRun = 1)
		AND (%[1]s, %[2]s) NOT IN (SELECT Namespace, SessionId FROM weft_session_events))`

// sweepUnowned deletes what no stored run or session stands for, each
// row by its own time: the spans and log lines that name no run, and the
// thread records of a run that name no session. A sweep with none
// mutates nothing.
func (d *DB) sweepUnowned(ctx context.Context, before time.Time) error {
	const ns, session, run = `LogAttributes['weft.session.namespace']`, `LogAttributes['weft.session.id']`, `LogAttributes['weft.run.id']`
	thread := `LogAttributes['weft.record'] IN ('thread', 'compaction')`
	sctx := ch.Context(ctx, ch.WithSettings(ch.Settings{"mutations_sync": 2}))
	for _, q := range [][2]string{
		{"otel_traces", `RunId = '' AND ` + fmt.Sprintf(noRunOf, "Namespace", "SessionId")},
		{"otel_logs", run + ` = '' AND NOT (` + thread + ` AND ` + session + ` != '') AND ` + fmt.Sprintf(noRunOf, ns, session)},
		{"otel_logs", run + ` != '' AND ` + session + ` = '' AND ` + thread + ` AND ` + run + ` NOT IN (SELECT RunId FROM weft_runs WHERE IsRun = 1)`},
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		from := q[0] + ` WHERE toUnixTimestamp64Nano(Timestamp) < ? AND ` + q[1]
		var n uint64
		if err := d.conn.QueryRow(ctx, `SELECT count() FROM `+from, before.UnixNano()).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if err := d.conn.Exec(sctx, `DELETE FROM `+from, before.UnixNano()); err != nil {
			return fmt.Errorf("clickhouse: sweep %s: %w", q[0], err)
		}
	}
	return nil
}

// logTurnKey is weft_session_events' TurnKey over an otel_logs row (the
// view's expression).
const logTurnKey = `if(LogAttributes['weft.run.id'] = '', '', lower(hex(substring(SHA256(concat('weft.turn', char(0),
	LogAttributes['weft.session.namespace'], char(0), LogAttributes['weft.session.id'], char(0), LogAttributes['weft.run.id'])), 1, 16))))`

// queryTuples reads rows of n string columns.
func (d *DB) queryTuples(ctx context.Context, n int, q string, args ...any) ([][]string, error) {
	rs, err := d.conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out [][]string
	for rs.Next() {
		row, dest := make([]string, n), make([]any, n)
		for i := range row {
			dest[i] = &row[i]
		}
		if err := rs.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rs.Err()
}

// vacuumTables are the tables deletions mutate, in the order Vacuum
// merges them.
var vacuumTables = []string{"weft_runs", "weft_records", "weft_deltas", "weft_session_events", "otel_logs", "otel_traces"}

// Vacuum runs OPTIMIZE TABLE … FINAL on the tables deletions mutate
// (obsdb.DB): every part is merged, which is what drops rows a
// lightweight DELETE masked. Heavy on a large database — the sweep
// never calls it; `weftbase vacuum` does, on the operator's word.
func (d *DB) Vacuum(ctx context.Context) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	for _, t := range vacuumTables {
		if err := d.conn.Exec(ctx, "OPTIMIZE TABLE "+t+" FINAL"); err != nil {
			return fmt.Errorf("clickhouse: vacuum %s: %w", t, err)
		}
	}
	return nil
}

// closure is roots and every run whose ParentRunID chain reaches one of
// them, roots first and parents before children. A child is also found by
// its spans, in a trace of the roots': a deletion cut short may have left
// its run row to be made again (rebuildRuns).
func (d *DB) closure(ctx context.Context, roots []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, id := range roots {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	kids := map[string][]string{}
	if err := inChunks(out, func(ph string, args []any) error {
		got, err := d.queryTuples(ctx, 2, `SELECT DISTINCT SpanAttributes['weft.parent.run.id'] AS p, RunId FROM otel_traces
				WHERE p != '' AND RunId != '' AND TraceId IN (SELECT TraceId FROM otel_traces WHERE RunId IN (`+ph+`))`, args...)
		for _, k := range got {
			kids[k[0]] = append(kids[k[0]], k[1])
		}
		return err
	}); err != nil {
		return nil, err
	}
	frontier := out
	for len(frontier) > 0 {
		var next []string
		see := func(ids []string) {
			for _, k := range ids {
				if !seen[k] {
					seen[k] = true
					next = append(next, k)
				}
			}
		}
		for _, id := range frontier {
			see(kids[id])
		}
		err := inChunks(frontier, func(ph string, args []any) error {
			got, err := d.queryIDs(ctx, `SELECT RunId FROM weft_runs GROUP BY RunId HAVING max(IsRun) = 1 AND max(ParentRunID) IN (`+ph+`)`, args...)
			see(got)
			return err
		})
		if err != nil {
			return nil, err
		}
		out, frontier = append(out, next...), next
	}
	return out, nil
}

// deleteRows removes the runs' and calls' rows, each statement a
// synchronous lightweight DELETE mutation (clickhouse README): a large
// sweep is many mutations. There is no transaction, so the order is what
// makes a deletion cut short one a retry completes: a row goes only once
// nothing found by it is left.
//
//   - Of a run id a session that stays shares (obsdb.SplitRuns) the
//     owners' part goes; the row of what is left is made first
//     (rebuildRuns), while the part still says it is to go.
//   - The derived runs' rows whose root spans the deletion takes
//     (obsdb.StockRunsOf; extra is how many) before those spans.
//   - The app log lines and the non-weft spans, children first
//     (obsdb.DeletedSpans), before the weft spans above them.
//   - The records, then the calls' rows, then the weft spans, which the
//     calls are found by, then the runs' rows, descendants first.
//   - With a session's key the rows that name the session, and
//     everything of its turns' own traces no run owns, by the turns
//     weft_session_events names: that one last.
func (d *DB) deleteRows(ctx context.Context, del deletion) (extra int, err error) {
	key := del.key
	if len(del.ids) == 0 && len(del.parts) == 0 && key.IsZero() {
		return 0, nil
	}
	ctx = ch.Context(ctx, ch.WithSettings(ch.Settings{"mutations_sync": 2}))
	parts, err := d.partsOf(ctx, del.ids)
	if err != nil {
		return 0, err
	}
	traces := obsdb.StockTraces(del.ids) // derived runs: their spans carry no run id
	named := map[string][]obsdb.SessionKey{}
	name := func(trace string, k obsdb.SessionKey) {
		if trace != "" && !k.IsZero() && !slices.Contains(named[trace], k) {
			named[trace] = append(named[trace], k)
		}
	}
	for _, p := range parts {
		traces = append(traces, p.TraceID)
		name(p.TraceID, p.Session)
	}
	for _, p := range del.parts {
		traces = append(traces, p.TraceID)
	}
	var turnKeys []string // the session's turns' own traces
	if !key.IsZero() {
		got, err := d.queryIDs(ctx, `SELECT DISTINCT TraceId FROM otel_traces WHERE `+spansOf, key.Namespace, key.ID)
		if err != nil {
			return 0, err
		}
		traces = append(traces, got...)
		if turnKeys, err = d.queryIDs(ctx, `SELECT DISTINCT TurnKey FROM weft_session_events WHERE Namespace = ? AND SessionId = ? AND TurnKey != ''`, key.Namespace, key.ID); err != nil {
			return 0, err
		}
		traces = append(traces, turnKeys...)
	}
	turn := make(map[string]bool, len(turnKeys))
	for _, t := range turnKeys {
		turn[t] = true
		name(t, key)
	}
	var links []obsdb.SpanLink
	var sessions []obsdb.SessionKey // of links
	if err := inChunks(dedup(traces), func(ph string, args []any) error {
		got, err := d.queryTuples(ctx, 6, `SELECT DISTINCT TraceId, SpanId, ParentSpanId, RunId, if(SessionId = '', '', Namespace), SessionId FROM otel_traces WHERE TraceId IN (`+ph+`)`, args...)
		for _, r := range got {
			k := obsdb.SessionKey{Namespace: r[4], ID: r[5]}
			links = append(links, obsdb.SpanLink{TraceID: r[0], SpanID: r[1], ParentSpanID: r[2], RunID: r[3]})
			sessions = append(sessions, k)
			name(r[0], k)
		}
		return err
	}); err != nil {
		return 0, err
	}
	whole, own := obsdb.SplitRuns(del.ids, parts, named, del.owners)
	own = append(own, del.parts...)
	deleted := make(map[string]bool, len(whole))
	for _, id := range whole {
		deleted[id] = true
	}
	isOwn := make(map[obsdb.RunPart]bool, len(own))
	for _, p := range own {
		isOwn[p] = true
	}
	for i := range links {
		l := &links[i]
		l.Own = isOwn[obsdb.RunPart{RunID: l.RunID, TraceID: l.TraceID, Session: sessions[i]}] ||
			!key.IsZero() && (sessions[i] == key || l.RunID == "" && turn[l.TraceID])
	}
	keys := obsdb.DeletedSpans(links, deleted)
	derivedIDs := obsdb.StockRunsOf(links, keys, deleted)
	if err := inChunks(derivedIDs, func(ph string, args []any) error {
		got, err := d.queryIDs(ctx, `SELECT DISTINCT RunId FROM weft_runs WHERE RunId IN (`+ph+`)`, args...)
		extra += len(got)
		return err
	}); err != nil {
		return 0, err
	}
	if err := d.rebuildRuns(ctx, own); err != nil {
		return 0, err
	}
	if extra > 0 {
		if err := d.deleteByID(ctx, derivedIDs, `DELETE FROM weft_runs WHERE RunId IN (%s)`); err != nil {
			return 0, err
		}
	}
	for _, c := range planSpanDeletes(links, keys) {
		if len(c.logs) > 0 {
			args, tuples := keyTuples(c.logs)
			if err := d.conn.Exec(ctx, `DELETE FROM otel_logs WHERE LogAttributes['weft.run.id'] = '' AND NOT (LogAttributes['weft.record'] IN ('thread', 'compaction') AND LogAttributes['weft.session.id'] != '') AND (TraceId, SpanId) IN (`+tuples+`)`, args...); err != nil {
				return 0, fmt.Errorf("clickhouse: delete app logs: %w", err)
			}
		}
		if len(c.spans) > 0 {
			args, tuples := keyTuples(c.spans)
			if err := d.conn.Exec(ctx, `DELETE FROM otel_traces WHERE (TraceId, SpanId) IN (`+tuples+`)`, args...); err != nil {
				return 0, fmt.Errorf("clickhouse: delete spans: %w", err)
			}
		}
	}
	if err := inChunks(turnKeys, func(ph string, args []any) error {
		return d.conn.Exec(ctx, `DELETE FROM otel_logs WHERE LogAttributes['weft.run.id'] = '' AND TraceId IN (`+ph+`)`, args...)
	}); err != nil {
		return 0, fmt.Errorf("clickhouse: delete session logs: %w", err)
	}
	for part := range slices.Chunk(own, partChunk) { // otel_logs and otel_traces last: they say what the part is
		args, tuples := partTuples(part)
		for _, stmt := range []string{
			`DELETE FROM weft_records WHERE (RunId, TraceId, Namespace, SessionId) IN (`,
			`DELETE FROM weft_deltas WHERE (RunId, TraceId, Namespace, SessionId) IN (`,
			`DELETE FROM otel_logs WHERE LogAttributes['weft.record'] NOT IN ('thread', 'compaction') AND ` + logPart + ` IN (`,
			`DELETE FROM otel_traces WHERE ` + spanPart + ` IN (`,
		} {
			if err := d.conn.Exec(ctx, stmt+tuples+`)`, args...); err != nil {
				return 0, fmt.Errorf("clickhouse: delete a session's part of a run: %w", err)
			}
		}
	}
	slices.Reverse(whole)
	if err := d.deleteByID(ctx, whole,
		`DELETE FROM otel_logs WHERE LogAttributes['weft.run.id'] IN (%s)`,
		`DELETE FROM weft_records WHERE RunId IN (%s)`,
		`DELETE FROM weft_deltas WHERE RunId IN (%s)`,
		`DELETE FROM weft_session_events WHERE RunId IN (%s) AND RunId != ''`,
		`DELETE FROM weft_runs WHERE IsRun = 0 AND RunId IN (%s)`,
		`DELETE FROM otel_traces WHERE RunId IN (%s)`,
		`DELETE FROM weft_runs WHERE RunId IN (%s)`,
	); err != nil {
		return 0, err
	}
	if !key.IsZero() {
		for _, stmt := range []string{
			`DELETE FROM weft_records WHERE Namespace = ? AND SessionId = ?`,
			`DELETE FROM otel_logs WHERE ` + logsOf,
			`DELETE FROM otel_traces WHERE ` + spansOf,
			`DELETE FROM weft_session_events WHERE Namespace = ? AND SessionId = ?`,
		} {
			if err := d.conn.Exec(ctx, stmt, key.Namespace, key.ID); err != nil {
				return 0, fmt.Errorf("clickhouse: delete session: %w", err)
			}
		}
	}
	return extra, nil
}

// deleteByID runs each statement over all of ids.
func (d *DB) deleteByID(ctx context.Context, ids []string, stmts ...string) error {
	for _, stmt := range stmts {
		if err := inChunks(ids, func(ph string, args []any) error {
			return d.conn.Exec(ctx, fmt.Sprintf(stmt, ph), args...)
		}); err != nil {
			return fmt.Errorf("clickhouse: delete runs: %w", err)
		}
	}
	return nil
}

// spanPart and logPart are the part (obsdb.RunPart) a row of otel_traces
// and otel_logs is of; partChunk bounds one IN list of them (partTuples:
// a run id is up to 1 KiB, obsdb.MaxIDBytes).
const (
	spanPart = `(SpanAttributes['weft.run.id'], TraceId, if(SpanAttributes['weft.session.id'] = '', '', SpanAttributes['weft.session.namespace']), SpanAttributes['weft.session.id'])`
	logPart  = `(LogAttributes['weft.run.id'], TraceId, if(LogAttributes['weft.session.id'] = '', '', LogAttributes['weft.session.namespace']), LogAttributes['weft.session.id'])`

	partChunk = 50
)

func partTuples(parts []obsdb.RunPart) ([]any, string) {
	args := make([]any, 0, 4*len(parts))
	for _, p := range parts {
		args = append(args, p.RunID, p.TraceID, p.Session.Namespace, p.Session.ID)
	}
	return args, strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(parts)), ",")
}

// rebuildRuns makes the rows of the runs again as if the parts gone had
// never been written: the merged row goes, and the views' own queries
// read what is left. A record past the content TTL is read no more; what
// it said of the run the spans say too (weft's record contract §6).
func (d *DB) rebuildRuns(ctx context.Context, gone []obsdb.RunPart) error {
	if len(gone) == 0 {
		return nil
	}
	type view struct{ name, part, sel, cols string }
	views := []view{{name: "weft_runs_traces_mv", part: spanPart}, {name: "weft_runs_logs_mv", part: logPart},
		{name: "weft_runs_steps_mv", part: `(RunId, TraceId, Namespace, SessionId)`}}
	for i := range views {
		v := &views[i]
		if err := d.conn.QueryRow(ctx, `SELECT as_select, (SELECT arrayStringConcat(groupArray(name), ', ') FROM (SELECT name FROM system.columns
			WHERE database = currentDatabase() AND table = ? ORDER BY position)) FROM system.tables WHERE database = currentDatabase() AND name = ?`,
			v.name, v.name).Scan(&v.sel, &v.cols); err != nil {
			return fmt.Errorf("clickhouse: read view %s: %w", v.name, err)
		}
	}
	slices.SortFunc(gone, func(a, b obsdb.RunPart) int { return strings.Compare(a.RunID, b.RunID) })
	for len(gone) > 0 {
		n := min(partChunk, len(gone))
		for n < len(gone) && gone[n].RunID == gone[n-1].RunID { // a run's parts together
			n++
		}
		var ids []string
		for _, p := range gone[:n] {
			ids = append(ids, p.RunID)
		}
		ids = dedup(ids)
		args, tuples := partTuples(gone[:n])
		gone = gone[n:]
		if err := d.deleteByID(ctx, ids, `DELETE FROM weft_runs WHERE RunId IN (%s)`); err != nil {
			return err
		}
		for _, v := range views { // each ends in its WHERE
			if err := d.conn.Exec(ctx, `INSERT INTO weft_runs (`+v.cols+`) `+v.sel+` AND tupleElement(`+v.part+`, 1) IN (`+placeholders(len(ids))+`)
				AND `+v.part+` NOT IN (`+tuples+`)`, append(anys(ids), args...)...); err != nil {
				return fmt.Errorf("clickhouse: rebuild runs: %w", err)
			}
		}
	}
	return nil
}

// spanChunk is one round of the key loop: the app log lines under
// logs, and the spans in spans.
type spanChunk struct{ logs, spans []obsdb.SpanKey }

// planSpanDeletes chunks DeletedSpans' keys for the key loop. Every key
// has its app log lines deleted there, but a key that is a run's own
// span (a link carrying a RunID) is left out of the chunk's spans: the
// RunId IN … statement after the loop removes those last. A crash
// midway then leaves the run's own spans, so a retry's trace lookup
// still finds the non-weft spans below them.
func planSpanDeletes(links []obsdb.SpanLink, keys []obsdb.SpanKey) []spanChunk {
	own := map[obsdb.SpanKey]bool{}
	for _, l := range links {
		if l.RunID != "" {
			own[obsdb.SpanKey{TraceID: l.TraceID, SpanID: l.SpanID}] = true
		}
	}
	var out []spanChunk
	for start := 0; start < len(keys); start += deleteChunk / 2 {
		c := spanChunk{logs: keys[start:min(start+deleteChunk/2, len(keys))]}
		for _, k := range c.logs {
			if !own[k] {
				c.spans = append(c.spans, k)
			}
		}
		out = append(out, c)
	}
	return out
}

// keyTuples is keys as (TraceId, SpanId) IN args and placeholders.
func keyTuples(keys []obsdb.SpanKey) ([]any, string) {
	args := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		args = append(args, k.TraceID, k.SpanID)
	}
	return args, strings.TrimSuffix(strings.Repeat("(?,?),", len(keys)), ",")
}

func (d *DB) queryIDs(ctx context.Context, q string, args ...any) ([]string, error) {
	rs, err := d.conn.Query(ctx, q, args...)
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

// inChunks calls fn for each deleteChunk-sized slice of ids with its
// placeholder list and args.
func inChunks(ids []string, fn func(placeholders string, args []any) error) error {
	for len(ids) > 0 {
		n := min(deleteChunk, idChunk(ids))
		chunk := ids[:n]
		ids = ids[n:]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if err := fn(strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ","), args); err != nil {
			return err
		}
	}
	return nil
}

func dedup(ids []string) []string {
	seen := map[string]bool{}
	out := ids[:0:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
