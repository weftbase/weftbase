package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// Deletion and retention: every statement below names
// one of obsdb's own tables — runs, records, spans, other_logs,
// run_search, run_tools, runs_fts, session_events — and nothing else. A file that also
// holds thread's sessions (sessions, entries, session_locks,
// thread_migrations) keeps them byte-identical: obsdb never writes the
// app's conversation store.

// deleteChunk bounds one IN list: far under SQLite's bind-variable
// limit, so a sweep of many runs is many statements, never one too big.
const deleteChunk = 400

// deletion is what one transaction deletes: the runs and calls ids, for
// the sessions owners (obsdb.SplitRuns), with a session's key every row
// that names it, and parts of runs that stay.
type deletion struct {
	ids    []string
	owners []obsdb.SessionKey
	key    obsdb.SessionKey
	parts  []obsdb.RunPart
}

// DeleteRun removes a run and its subagent children, and with a session's
// last run the rest of the session (obsdb.DB).
func (d *DB) DeleteRun(ctx context.Context, id string) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	del, err := runDeletion(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := deleteRows(ctx, tx, del); err != nil {
		return err
	}
	for _, k := range del.owners {
		rest, err := sessionDeletion(ctx, tx, k)
		if err != nil {
			return err
		}
		left := false
		if err := inChunks(rest.ids, func(ph string, args []any) error {
			got, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE run_id IN (`+ph+`) LIMIT 1`, args...)
			left = left || len(got) > 0
			return err
		}); err != nil {
			return err
		}
		if left {
			continue
		}
		if _, err := deleteRows(ctx, tx, rest); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func runDeletion(ctx context.Context, tx *sql.Tx, id string) (del deletion, err error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE run_id = ?`, id).Scan(&n); err != nil {
		return del, err
	}
	if n == 0 {
		return del, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, id)
	}
	// Whose it is: the sessions its rows name, or their traces do.
	rs, err := tx.QueryContext(ctx, `WITH part AS (`+partsOf(`= ?1`)+`)
		SELECT DISTINCT namespace, session_id FROM part WHERE session_id <> ''
		UNION SELECT s.namespace, s.session_id FROM spans AS s JOIN part ON s.trace_id = part.trace_id
		WHERE part.session_id = '' AND s.session_id <> ''`, id)
	if err != nil {
		return del, err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var k obsdb.SessionKey
		if err := rs.Scan(&k.Namespace, &k.ID); err != nil {
			return del, err
		}
		del.owners = append(del.owners, k)
	}
	if err := rs.Err(); err != nil {
		return del, err
	}
	// What its calls started names the call.
	calls, err := turns.Asked(ctx, links{tx, time.Now()}, []string{id})
	if err != nil {
		return del, err
	}
	roots := []string{id}
	for _, c := range calls {
		roots = append(roots, c.ID)
	}
	del.ids, err = closure(ctx, tx, roots)
	return del, err
}

// DeleteSession removes everything stored of a session (obsdb.DB): its
// runs and their children, and every row that names it, run row or not.
func (d *DB) DeleteSession(ctx context.Context, key obsdb.SessionKey) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	if key.IsZero() {
		return fmt.Errorf("%w: session %q", obsdb.ErrNotFound, key.ID)
	}
	_, err = d.deleteTx(ctx, func(tx *sql.Tx) (deletion, error) {
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM spans WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM records WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM session_events WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM other_logs WHERE `+ofSession+`)`,
			key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID).Scan(&found); err != nil {
			return deletion{}, err
		}
		if !found {
			return deletion{}, fmt.Errorf("%w: session %s", obsdb.ErrNotFound, key)
		}
		return sessionDeletion(ctx, tx, key)
	})
	return err
}

// sessionDeletion is a session whole: every run and call its rows name
// (the row of a run two sessions share names one of them) and their
// children.
func sessionDeletion(ctx context.Context, tx *sql.Tx, key obsdb.SessionKey) (deletion, error) {
	del := deletion{owners: []obsdb.SessionKey{key}, key: key}
	roots, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE `+ofSession+`
		UNION SELECT run_id FROM spans WHERE `+ofSession+` AND run_id <> ''
		UNION SELECT run_id FROM records WHERE `+ofSession+` AND kind NOT IN ('thread', 'compaction')`,
		key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID)
	if err != nil {
		return del, err
	}
	del.ids, err = closure(ctx, tx, roots)
	return del, err
}

// partsOf reads the parts (obsdb.RunPart) of the run ids an SQL
// condition names; the condition stands in it twice.
func partsOf(ids string) string {
	return `SELECT run_id, trace_id, namespace, session_id FROM spans WHERE run_id ` + ids + ` AND run_id <> ''
		UNION SELECT run_id, trace_id, namespace, session_id FROM records WHERE run_id ` + ids
}

// ofSession is a table's rows of one session; two binds, its key.
const ofSession = `namespace = ? AND session_id = ? AND session_id <> ''`

// Sweep deletes the runs not running whose last_seen is before the
// cutoff, each with its whole group, or none of it (turns.Sweepable:
// obsdb.DB). The groups are read first; each pass is one writer
// transaction over at most obsdb.SweepBatch of them, so a write waits on
// one pass, never on the whole sweep. The passes done, what no run row
// stands for goes by its own time: the calls' spans (sweepParts), then the
// sessions' records (sweepSessions), then what names neither
// (sweepUnowned).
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
	if _, err := d.writer.ExecContext(ctx, `INSERT INTO swept (one, before_ns) VALUES (1, ?)
		ON CONFLICT (one) DO UPDATE SET before_ns = max(before_ns, excluded.before_ns)`,
		min(unixNS(before), time.Now().UnixNano())); err != nil {
		return 0, err
	}
	for pass := range slices.Chunk(groups, caps.SweepBatch) {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if n > 0 && sweepPassHook != nil {
			sweepPassHook()
		}
		deleted, err := d.sweepPass(ctx, before, pass)
		if err != nil {
			return n, err
		}
		n += deleted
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

// KeptSince is the latest cutoff a Sweep had.
func (d *DB) KeptSince(ctx context.Context) (_ time.Time, err error) {
	if err := d.checkOpen(); err != nil {
		return time.Time{}, err
	}
	defer d.closedErr(&err)
	var ns int64
	err = d.reads.QueryRowContext(ctx, `SELECT before_ns FROM swept`).Scan(&ns)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, ns).UTC(), nil
}

// sweepPassHook, when set (tests), runs between two Sweep passes, with
// no transaction open.
var sweepPassHook func()

// inItsTrace is a run whose row's trace is where it was last heard of, as
// far as a time (the format's argument) tells: the row of a run id that
// two sessions share names one trace of the two.
const inItsTrace = `(NOT EXISTS (SELECT 1 FROM spans AS o WHERE o.run_id = runs.run_id AND o.run_id <> '' AND o.start_ns >= %[1]s AND o.trace_id <> runs.trace_id)
	OR EXISTS (SELECT 1 FROM spans AS o WHERE o.run_id = runs.run_id AND o.run_id <> '' AND o.start_ns >= %[1]s AND o.trace_id = runs.trace_id))`

// sweepable reads the groups of runs a sweep takes (turns.Sweepable).
func (d *DB) sweepable(ctx context.Context, before time.Time, over func(context.Context, []string) ([]string, error)) ([][]string, error) {
	const old = `last_seen_ns < ?1 AND (failed = 1 OR finished_ok = 1 OR root_ended = 1 OR last_seen_ns < ?2)`
	args := []any{unixNS(before), time.Now().Add(-obsdb.InterruptedAfter).UnixNano()}
	read := func(where string) (out []turns.SweepRun, err error) {
		rs, err := d.reads.QueryContext(ctx, `WITH old AS MATERIALIZED (SELECT run_id, parent_run_id, caller_run_id, resumed_from, trace_id FROM runs WHERE `+old+`)
			SELECT run_id, parent_run_id, caller_run_id, resumed_from, CASE WHEN `+fmt.Sprintf(inItsTrace, "?1")+` THEN trace_id ELSE '' END, namespace, session_id, pending > 0 FROM runs WHERE `+where+` ORDER BY last_seen_ns, run_id`, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var r turns.SweepRun
			if err := rs.Scan(&r.ID, &r.Parent, &r.Caller, &r.ResumedFrom, &r.Trace, &r.Session.Namespace, &r.Session.ID, &r.Parked); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rs.Err()
	}
	runs, err := read(old)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	young, err := read(`NOT (` + old + `) AND (trace_id IN (SELECT trace_id FROM old WHERE trace_id <> '')
		OR run_id IN (SELECT parent_run_id FROM old UNION SELECT caller_run_id FROM old UNION SELECT resumed_from FROM old)
		OR parent_run_id IN (SELECT run_id FROM old) OR caller_run_id IN (SELECT run_id FROM old) OR resumed_from IN (SELECT run_id FROM old))`)
	if err != nil {
		return nil, err
	}
	src := d.sessions()
	if err := turns.Unpark(ctx, runs, over); err != nil {
		return nil, err
	}
	waiting, err := turns.Waiting(ctx, src, runs, src.now)
	if err != nil {
		return nil, err
	}
	return turns.Sweepable(runs, young, waiting), nil
}

// sweepPass deletes the groups in one writer transaction, but for one
// that a write has touched since they were read. It returns how many runs
// went.
func (d *DB) sweepPass(ctx context.Context, before time.Time, groups [][]string) (deleted int, err error) {
	extra, err := d.deleteTx(ctx, func(tx *sql.Tx) (del deletion, err error) {
		woke := map[string]bool{}
		if err := inChunks(slices.Concat(groups...), func(ph string, args []any) error {
			ids, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE run_id IN (`+ph+`) AND last_seen_ns >= ?`, append(args, unixNS(before))...)
			for _, id := range ids {
				woke[id] = true
			}
			return err
		}); err != nil {
			return del, err
		}
		for _, g := range groups {
			if !slices.ContainsFunc(g, func(id string) bool { return woke[id] }) {
				del.ids = append(del.ids, g...)
			}
		}
		deleted = len(del.ids)
		return del, nil
	})
	if err != nil {
		return 0, err
	}
	return deleted + extra, nil
}

// staleParts is the parts of run ids (one id in one trace) all of whose
// spans started before the cutoff that no run row stands for: no row
// holds the id — the calls a later wake of a session answered (their run
// id is a step's), and what landed after its run was deleted — or the
// row is another session's too (as their traces name them), forked from
// it, whose rows are newer. A turn's calls stay while a run of it does.
// Write keeps the first, for it cannot tell one from a call
// whose run is still on its way. Binds: the cutoff six times, a limit.
var staleParts = `SELECT DISTINCT run_id, trace_id FROM spans
	WHERE start_ns < ? AND run_id <> ''
	AND NOT EXISTS (SELECT 1 FROM spans AS s WHERE s.run_id = spans.run_id AND s.run_id <> '' AND s.start_ns >= ? AND s.trace_id = spans.trace_id)
	AND NOT EXISTS (SELECT 1 FROM run_marks AS m WHERE m.run_id = spans.run_id AND m.trace_id = spans.trace_id AND m.last_seen_ns >= ?)
	AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.trace_id = spans.trace_id AND runs.session_id <> '' AND runs.run_id <> spans.run_id AND ` + fmt.Sprintf(inItsTrace, "?") + `)
	AND (NOT EXISTS (SELECT 1 FROM runs WHERE runs.run_id = spans.run_id)
		OR EXISTS (SELECT 1 FROM spans AS s WHERE s.run_id = spans.run_id AND s.run_id <> '' AND s.start_ns >= ? AND s.trace_id <> spans.trace_id
			AND (SELECT min(namespace || char(0) || session_id) FROM spans AS t WHERE t.trace_id = s.trace_id AND t.session_id <> '')
			<> (SELECT min(namespace || char(0) || session_id) FROM spans AS t WHERE t.trace_id = spans.trace_id AND t.session_id <> '')))
	LIMIT ?`

// sweepParts deletes the stale parts, with the non-weft spans and app
// log lines under them. Each batch is one writer transaction over at
// most caps.SweepBatch parts. It returns how many derived runs went with
// them.
func (d *DB) sweepParts(ctx context.Context, before time.Time) (n int, err error) {
	cut := unixNS(before)
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		found := 0
		extra, err := d.deleteTx(ctx, func(tx *sql.Tx) (del deletion, err error) {
			rs, err := tx.QueryContext(ctx, `WITH stale AS (`+staleParts+`)
				SELECT s.run_id, s.trace_id, s.namespace, s.session_id FROM stale JOIN spans AS s ON s.run_id = stale.run_id AND s.run_id <> '' AND s.trace_id = stale.trace_id
				UNION SELECT r.run_id, r.trace_id, r.namespace, r.session_id FROM stale JOIN records AS r ON r.run_id = stale.run_id AND r.trace_id = stale.trace_id
				ORDER BY 1, 2`, cut, cut, cut, cut, cut, cut, caps.SweepBatch)
			if err != nil {
				return del, err
			}
			defer func() { _ = rs.Close() }()
			var last obsdb.RunPart
			for rs.Next() {
				var p obsdb.RunPart
				if err := rs.Scan(&p.RunID, &p.TraceID, &p.Session.Namespace, &p.Session.ID); err != nil {
					return del, err
				}
				if p.RunID != last.RunID || p.TraceID != last.TraceID {
					found++
				}
				last = p
				del.parts = append(del.parts, p)
			}
			return del, rs.Err()
		})
		n += extra
		if err != nil {
			return n, err
		}
		if sweepBatchHook != nil {
			sweepBatchHook(found)
		}
		if found < caps.SweepBatch {
			return n, nil
		}
	}
}

// sweepBatchHook, when set (tests), sees how many parts each sweepParts
// batch deleted, its transaction committed.
var sweepBatchHook func(n int)

// sweptTurn is a session event the sweep takes: older than the cutoff, as
// all of its turn, and with no run of it left (one trace names both), or,
// under no turn, no run of its session. Binds the cutoff twice.
const sweptTurn = `time_ns < ? AND NOT EXISTS (SELECT 1 FROM session_events AS y
	WHERE y.namespace = e.namespace AND y.session_id = e.session_id AND y.turn_key = e.turn_key AND y.time_ns >= ?)
	AND NOT EXISTS (SELECT 1 FROM runs AS r
	WHERE r.namespace = e.namespace AND r.session_id = e.session_id AND r.session_id <> ''
	AND (e.turn_key = '' OR r.trace_id = e.turn_key))`

// sweepSessions deletes the sessions' thread records and compaction
// markers whose turn retention took (sweptTurn), from session_events
// and records, with the turn's app log lines and non-weft spans: its
// trace is the turn's alone. No run delete names them. In batches of
// caps.SweepBatch turns, each one writer transaction.
func (d *DB) sweepSessions(ctx context.Context, before time.Time) error {
	cut := unixNS(before)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := d.sweepTurns(ctx, cut)
		if err != nil {
			return err
		}
		if n < caps.SweepBatch {
			break
		}
	}
	return nil
}

// noRunOf is a row x of a trace no stored run stands for: no run or call
// is in the trace, no session event is of its turn, and the session x
// names, if any, has neither left.
const noRunOf = `(x.trace_id = '' OR NOT EXISTS (SELECT 1 FROM runs AS r WHERE r.trace_id = x.trace_id)
		AND NOT EXISTS (SELECT 1 FROM spans AS s WHERE s.trace_id = x.trace_id AND s.run_id <> '')
		AND NOT EXISTS (SELECT 1 FROM session_events AS e WHERE e.turn_key = x.trace_id AND e.turn_key <> ''))
	AND (x.session_id = '' OR NOT EXISTS (SELECT 1 FROM runs AS r WHERE r.namespace = x.namespace AND r.session_id = x.session_id AND r.session_id <> '')
		AND NOT EXISTS (SELECT 1 FROM session_events AS e WHERE e.namespace = x.namespace AND e.session_id = x.session_id))`

// unowned are the deletes of what no stored run or session stands for,
// each row by its own time: the spans and log lines that name no run,
// and the thread records of a run that name no session. Binds: the
// cutoff, a limit.
var unowned = []string{
	`DELETE FROM spans WHERE (trace_id, span_id) IN (SELECT x.trace_id, x.span_id FROM spans AS x
		WHERE x.start_ns < ? AND x.run_id = '' AND ` + noRunOf + ` LIMIT ?)`,
	`DELETE FROM other_logs WHERE id IN (SELECT x.id FROM other_logs AS x WHERE x.time_ns < ? AND ` + noRunOf + ` LIMIT ?)`,
	`DELETE FROM records WHERE (run_id, kind, pos) IN (SELECT x.run_id, x.kind, x.pos FROM records AS x
		WHERE x.time_ns < ? AND x.session_id = '' AND x.kind IN ('thread', 'compaction')
		AND NOT EXISTS (SELECT 1 FROM runs AS r WHERE r.run_id = x.run_id) LIMIT ?) AND session_id = ''`,
}

// sweepUnowned runs them, in batches of caps.SweepBatch rows, each one
// writer transaction.
func (d *DB) sweepUnowned(ctx context.Context, before time.Time) error {
	for _, stmt := range unowned {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			res, err := d.writer.ExecContext(ctx, stmt, unixNS(before), caps.SweepBatch)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n < int64(caps.SweepBatch) {
				break
			}
		}
	}
	return nil
}

// sweepTurns is one batch of sweepSessions: how many turns it took.
func (d *DB) sweepTurns(ctx context.Context, cut int64) (int, error) {
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rs, err := tx.QueryContext(ctx, `SELECT DISTINCT namespace, session_id, turn_key FROM session_events AS e
		WHERE `+sweptTurn+` LIMIT ?`, cut, cut, caps.SweepBatch)
	if err != nil {
		return 0, err
	}
	var gone [][3]any
	for rs.Next() {
		var ns, id, turn string
		if err := rs.Scan(&ns, &id, &turn); err != nil {
			_ = rs.Close()
			return 0, err
		}
		gone = append(gone, [3]any{ns, id, turn})
	}
	if err := errors.Join(rs.Err(), rs.Close()); err != nil {
		return 0, err
	}
	for _, t := range gone {
		for _, table := range []string{"session_events", "records"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+ofSession+` AND turn_key = ? AND time_ns < ?
				AND kind IN ('thread', 'compaction')`, t[0], t[1], t[2], cut); err != nil {
				return 0, err
			}
		}
		if t[2] == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM other_logs WHERE trace_id = ? AND time_ns < ?`, t[2], cut); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM spans WHERE trace_id = ? AND start_ns < ? AND run_id = ''`, t[2], cut); err != nil {
			return 0, err
		}
	}
	return len(gone), tx.Commit()
}

// Vacuum folds the search index's segments and runs VACUUM (obsdb.DB):
// the whole file is rewritten, every table's contents unchanged —
// thread's too, when it shares the file. VACUUM needs the file to
// itself for its duration; a writer in another process waits on the
// busy timeout. In WAL mode VACUUM writes the new file through the
// WAL, so a checkpoint follows: PASSIVE (what no reader holds), then
// TRUNCATE (the WAL back to zero bytes) — both under a short busy
// timeout of their own (vacuumCheckpointWait), never the writer's 30 s,
// so a live server's reader or writer never stalls the vacuum and the
// vacuum never stalls it: the file's size after a vacuum is its size,
// not the main file's plus a WAL the size of the database.
// A checkpoint a live reader or writer blocks is not an error — the
// next one folds the rest.
func (d *DB) Vacuum(ctx context.Context) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	if _, err := d.writer.ExecContext(ctx, `INSERT INTO runs_fts(runs_fts) VALUES ('optimize')`); err != nil {
		return err
	}
	if _, err = d.writer.ExecContext(ctx, `VACUUM`); err != nil {
		return err
	}
	return d.checkpoint(ctx, vacuumCheckpointWait)
}

// vacuumCheckpointWait is the busy timeout Vacuum's checkpoint waits
// under.
const vacuumCheckpointWait = 250 * time.Millisecond

// checkpoint runs a PASSIVE then a TRUNCATE WAL checkpoint on one
// writer connection whose busy timeout is wait for the two statements
// alone, put back after. A checkpoint SQLite reports busy (a reader or
// writer holds the WAL) is not an error.
func (d *DB) checkpoint(ctx context.Context, wait time.Duration) error {
	conn, err := d.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var was int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&was); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout = %d`, wait.Milliseconds())); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA busy_timeout = %d`, was))
	}()
	for _, mode := range []string{"PASSIVE", "TRUNCATE"} {
		var busy, logFrames, done int64
		if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &logFrames, &done); err != nil {
			return err
		}
	}
	return nil
}

// deleteTx runs one deletion in a writer transaction: pick says what
// goes (an error aborts, ErrNotFound included). It returns how many
// derived rows went beside the picked ids (deleteRows: a stock agent
// under a deleted run's tool).
func (d *DB) deleteTx(ctx context.Context, pick func(*sql.Tx) (deletion, error)) (int, error) {
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	del, err := pick(tx)
	if err != nil {
		return 0, err
	}
	extra, err := deleteRows(ctx, tx, del)
	if err != nil {
		return 0, err
	}
	return extra, tx.Commit()
}

// closure is roots and every run whose parent_run_id chain reaches one
// of them.
func closure(ctx context.Context, tx *sql.Tx, roots []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	frontier := roots
	for _, id := range roots {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for len(frontier) > 0 {
		var next []string
		err := inChunks(frontier, func(ph string, args []any) error {
			kids, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE parent_run_id IN (`+ph+`)`, args...)
			for _, k := range kids {
				if !seen[k] {
					seen[k] = true
					out = append(out, k)
					next = append(next, k)
				}
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		frontier = next
	}
	return out, nil
}

// deleteRows removes the runs' and calls' rows from every obsdb table:
// the search index first (runs_fts has no run_id: its rows go by
// run_search's ids), then the records, the spans DeletedSpans names with
// the app log records under them, and the run rows — and the rows of the
// derived runs whose roots those spans take (obsdb.StockRunsOf), whose
// number it returns as extra. Of a run id a session that stays shares
// (obsdb.SplitRuns) the owners' part goes, and its run row is made again
// from the rows left (rebuildRun). With a session's key the rows that
// name the session go too, under no run id included, and everything of
// its turns' own traces no run owns.
func deleteRows(ctx context.Context, tx *sql.Tx, del deletion) (extra int, err error) {
	key := del.key
	if len(del.ids) == 0 && len(del.parts) == 0 && key.IsZero() {
		return 0, nil
	}
	var parts []obsdb.RunPart
	if err := inChunks(del.ids, func(ph string, args []any) error {
		rs, err := tx.QueryContext(ctx, partsOf(`IN (`+ph+`)`), append(args, args...)...)
		if err != nil {
			return err
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var p obsdb.RunPart
			if err := rs.Scan(&p.RunID, &p.TraceID, &p.Session.Namespace, &p.Session.ID); err != nil {
				return err
			}
			parts = append(parts, p)
		}
		return rs.Err()
	}); err != nil {
		return 0, err
	}
	traces := obsdb.StockTraces(del.ids) // derived runs: their spans carry no run id
	for _, p := range del.parts {
		traces = append(traces, p.TraceID)
	}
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
	turnKeys := map[string]bool{} // the session's turns' own traces
	if !key.IsZero() {
		got, err := queryIDs(ctx, tx, `SELECT trace_id FROM spans WHERE `+ofSession+`
			UNION SELECT turn_key FROM session_events WHERE `+ofSession+` AND turn_key <> ''`, key.Namespace, key.ID, key.Namespace, key.ID)
		if err != nil {
			return 0, err
		}
		traces = append(traces, got...)
		if got, err = queryIDs(ctx, tx, `SELECT DISTINCT turn_key FROM session_events WHERE `+ofSession+` AND turn_key <> ''`, key.Namespace, key.ID); err != nil {
			return 0, err
		}
		for _, t := range got {
			turnKeys[t] = true
			name(t, key)
		}
	}
	type stored struct {
		link    obsdb.SpanLink
		session obsdb.SessionKey
	}
	var spans []stored
	if err := inChunks(dedup(traces), func(ph string, args []any) error {
		rs, err := tx.QueryContext(ctx, `SELECT trace_id, span_id, parent_span_id, run_id, namespace, session_id FROM spans WHERE trace_id IN (`+ph+`)`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var s stored
			if err := rs.Scan(&s.link.TraceID, &s.link.SpanID, &s.link.ParentSpanID, &s.link.RunID, &s.session.Namespace, &s.session.ID); err != nil {
				return err
			}
			name(s.link.TraceID, s.session)
			spans = append(spans, s)
		}
		return rs.Err()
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
	var shared []string
	for _, p := range own {
		isOwn[p] = true
		shared = append(shared, p.RunID)
	}
	links := make([]obsdb.SpanLink, len(spans))
	for i, s := range spans {
		links[i] = s.link
		links[i].Own = isOwn[obsdb.RunPart{RunID: s.link.RunID, TraceID: s.link.TraceID, Session: s.session}] ||
			!key.IsZero() && (s.session == key || turnKeys[s.link.TraceID] && s.link.RunID == "")
	}
	keys := obsdb.DeletedSpans(links, deleted)
	// A derived run whose root span goes with them — a stock agent
	// under a deleted weft run's tool — goes too: its row would
	// otherwise outlive every span it was derived from.
	derivedIDs := obsdb.StockRunsOf(links, keys, deleted)
	if err := inChunks(derivedIDs, func(ph string, args []any) error {
		got, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE run_id IN (`+ph+`)`, args...)
		extra += len(got)
		return err
	}); err != nil {
		return 0, err
	}
	whole = append(whole, derivedIDs...)
	if err := deleteRunRows(ctx, tx, whole); err != nil {
		return 0, err
	}
	for _, stmt := range []string{
		`DELETE FROM records WHERE run_id IN (%s)`,
		`DELETE FROM run_marks WHERE run_id IN (%s)`,
		`DELETE FROM session_events WHERE run_id IN (%s) AND run_id <> ''`,
	} {
		if err := inChunks(whole, func(ph string, args []any) error {
			_, err := tx.ExecContext(ctx, fmt.Sprintf(stmt, ph), args...)
			return err
		}); err != nil {
			return 0, err
		}
	}
	for start := 0; start < len(keys); start += deleteChunk / 2 {
		chunk := keys[start:min(start+deleteChunk/2, len(keys))]
		args := make([]any, 0, 2*len(chunk))
		for _, k := range chunk {
			args = append(args, k.TraceID, k.SpanID)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?),", len(chunk)), ",")
		if _, err := tx.ExecContext(ctx, `DELETE FROM other_logs WHERE (trace_id, span_id) IN (VALUES `+values+`)`, args...); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM spans WHERE (trace_id, span_id) IN (VALUES `+values+`)`, args...); err != nil {
			return 0, err
		}
	}
	for _, p := range own { // its spans went above
		for _, table := range []string{"records", "run_marks"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE run_id = ? AND trace_id = ? AND namespace = ? AND session_id = ?`,
				p.RunID, p.TraceID, p.Session.Namespace, p.Session.ID); err != nil {
				return 0, err
			}
		}
	}
	if !key.IsZero() {
		for _, table := range []string{"records", "run_marks", "session_events", "other_logs"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+ofSession, key.Namespace, key.ID); err != nil {
				return 0, err
			}
		}
		for t := range turnKeys {
			if _, err := tx.ExecContext(ctx, `DELETE FROM other_logs WHERE trace_id = ?`, t); err != nil {
				return 0, err
			}
		}
	}
	for _, id := range dedup(shared) {
		if err := rebuildRun(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return extra, nil
}

// deleteRunRows removes the runs' rows and their search entries.
func deleteRunRows(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, stmt := range []string{
		`DELETE FROM runs_fts WHERE rowid IN (SELECT id FROM run_search WHERE run_id IN (%s))`,
		`DELETE FROM run_search WHERE run_id IN (%s)`,
		`DELETE FROM run_tools WHERE run_id IN (%s)`,
		`DELETE FROM runs WHERE run_id IN (%s)`,
	} {
		if err := inChunks(ids, func(ph string, args []any) error {
			_, err := tx.ExecContext(ctx, fmt.Sprintf(stmt, ph), args...)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// rebuildRun makes a run's row and search entries again from its stored
// spans, records and marks, as if nothing else of it had ever been
// written; no row when none of them is a run's.
func rebuildRun(ctx context.Context, tx *sql.Tx, id string) error {
	u := &runUpdate{firstStep: -1}
	// A stored record keeps no service: the run's own stands.
	if err := tx.QueryRowContext(ctx, `SELECT service FROM runs WHERE run_id = ?`, id).Scan(&u.service); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := deleteRunRows(ctx, tx, []string{id}); err != nil {
		return err
	}
	spans, err := querySpansOn(ctx, tx, runSpansWhere, id)
	if err != nil {
		return err
	}
	for _, s := range spans {
		u.applySpan(s, obsdb.DeriveSpan(s))
		u.isRun = u.isRun || !obsdb.CallSpan(s)
	}
	rs, err := tx.QueryContext(ctx, `SELECT time_ns, trace_id, span_id, body, attrs FROM records
		WHERE run_id = ? AND kind NOT IN ('thread', 'compaction') ORDER BY kind, pos, time_ns`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var r obsdb.Record
		var ns int64
		var attrs []byte
		if err := rs.Scan(&ns, &r.TraceID, &r.SpanID, &r.Body, &attrs); err != nil {
			return err
		}
		r.Time = timeOf(ns)
		if err := unmarshalAttrs(attrs, &r.Attrs); err != nil {
			return fmt.Errorf("sqlite: run %s record attrs: %w", id, err)
		}
		w := obsdb.DeriveRecord(r)
		u.isRun = true
		u.applyIdentity(w, r)
		u.applyRecord(r, w)
	}
	if err := errors.Join(rs.Err(), rs.Close()); err != nil {
		return err
	}
	var deltas, seen sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(delta_count), max(last_seen_ns) FROM run_marks WHERE run_id = ?`, id).Scan(&deltas, &seen); err != nil {
		return err
	}
	u.deltaCount = max(u.deltaCount, deltas.Int64)
	u.seeTime(timeOf(seen.Int64))
	if !u.isRun {
		return nil
	}
	if err := upsertRun(ctx, tx, id, u); err != nil {
		return err
	}
	return updateSearch(ctx, tx, id, u)
}

// inChunks calls fn for each deleteChunk-sized slice of ids with its
// placeholder list and args.
func inChunks(ids []string, fn func(placeholders string, args []any) error) error {
	for start := 0; start < len(ids); start += deleteChunk {
		chunk := ids[start:min(start+deleteChunk, len(ids))]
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

func queryIDs(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]string, error) {
	rs, err := tx.QueryContext(ctx, q, args...)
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
