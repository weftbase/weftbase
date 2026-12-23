package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// Deletion and retention (plan A7, §13.13): every statement below names
// one of obsdb's own tables — runs, records, spans, other_logs,
// run_search, run_tools, runs_fts, session_events — and nothing else. A file that also
// holds thread's sessions (sessions, entries, session_locks,
// thread_migrations) keeps them byte-identical: obsdb never writes the
// app's conversation store.

// deleteChunk bounds one IN list: far under SQLite's bind-variable
// limit, so a sweep of many runs is many statements, never one too big.
const deleteChunk = 400

// DeleteRun removes a run and its subagent children (obsdb.DB).
func (d *DB) DeleteRun(ctx context.Context, id string) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	return d.deleteTx(ctx, obsdb.SessionKey{}, func(tx *sql.Tx) ([]string, []turns.Call, error) {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE run_id = ?`, id).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n == 0 {
			return nil, nil, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, id)
		}
		// What its calls started names the call, in the run's trace.
		calls, err := turns.Asked(ctx, links{tx, time.Now()}, []string{id})
		if err != nil {
			return nil, nil, err
		}
		roots := []string{id}
		for _, c := range calls {
			kids, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE parent_run_id = ? AND trace_id = ?`, c.ID, c.TraceID)
			if err != nil {
				return nil, nil, err
			}
			roots = append(roots, kids...)
		}
		ids, err := closure(ctx, tx, roots, false)
		return ids, calls, err
	})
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
	return d.deleteTx(ctx, key, func(tx *sql.Tx) ([]string, []turns.Call, error) {
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM spans WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM records WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM session_events WHERE `+ofSession+`)
			OR EXISTS (SELECT 1 FROM other_logs WHERE `+ofSession+`)`,
			key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID, key.Namespace, key.ID).Scan(&found); err != nil {
			return nil, nil, err
		}
		if !found {
			return nil, nil, fmt.Errorf("%w: session %s", obsdb.ErrNotFound, key)
		}
		// Its runs, and the Subagent children of its calls that name no
		// session: a call answered by a later wake names a step as its
		// run id, which no run row holds.
		roots, err := queryIDs(ctx, tx, `SELECT run_id FROM runs WHERE `+ofSession+`
			UNION SELECT run_id FROM runs WHERE session_id = '' AND parent_run_id <> ''
			AND parent_run_id IN (SELECT run_id FROM spans WHERE `+ofSession+`)`,
			key.Namespace, key.ID, key.Namespace, key.ID)
		if err != nil {
			return nil, nil, err
		}
		ids, err := closure(ctx, tx, roots, false)
		return ids, nil, err
	})
}

// ofSession is a table's rows of one session; two binds, its key.
const ofSession = `namespace = ? AND session_id = ? AND session_id <> ''`

// notRunning is the sweep's status test over a runs row: failed,
// succeeded, or interrupted (last seen before the bound parameter, now -
// InterruptedAfter) — statusExpr's rows other than running.
const notRunning = `(failed = 1 OR finished_ok = 1 OR root_ended = 1 OR last_seen_ns < ?)`

// Sweep deletes the runs not running whose last_seen is before the
// cutoff, with their children that are not running (obsdb.DB). A run's
// subtree is swept from its topmost not-running ancestor: a candidate
// whose parent is a stored run is reached through it, or — when the
// parent is running, or was never stored — is its own root. Each pass
// is one writer transaction over at most obsdb.SweepBatch roots, so a
// write waits on one pass, never on the whole sweep; a pass that found
// fewer roots than the batch was the last. The passes done, what no run
// row stands for goes by its own time: the calls' spans
// (sweepRunlessSpans), then the sessions' records (sweepSessions).
func (d *DB) Sweep(ctx context.Context, before time.Time) (n int, err error) {
	if err := d.checkOpen(); err != nil {
		return 0, err
	}
	defer d.closedErr(&err)
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		roots, deleted, err := d.sweepPass(ctx, before)
		if err != nil {
			return n, err
		}
		n += deleted
		if roots < caps.SweepBatch {
			extra, err := d.sweepRunlessSpans(ctx, before)
			if err != nil {
				return n + extra, err
			}
			return n + extra, d.sweepSessions(ctx, before)
		}
		if sweepPassHook != nil {
			sweepPassHook()
		}
	}
}

// sweepPassHook, when set (tests), runs between two Sweep passes, with
// no transaction open.
var sweepPassHook func()

// sweepPass deletes one batch: up to obsdb.SweepBatch roots and their
// not-running subtrees, in one writer transaction. It returns how many
// roots it found and how many runs it deleted.
func (d *DB) sweepPass(ctx context.Context, before time.Time) (roots, deleted int, err error) {
	extra, err := d.deleteTxCount(ctx, obsdb.SessionKey{}, func(tx *sql.Tx) ([]string, []turns.Call, error) {
		cut := time.Now().Add(-obsdb.InterruptedAfter).UnixNano()
		ids, err := queryIDs(ctx, tx, `SELECT run_id FROM runs AS r
			WHERE last_seen_ns < ? AND `+notRunning+`
			AND NOT EXISTS (SELECT 1 FROM runs AS p WHERE p.run_id = r.parent_run_id AND r.parent_run_id <> ''
				AND p.last_seen_ns < ? AND (p.failed = 1 OR p.finished_ok = 1 OR p.root_ended = 1 OR p.last_seen_ns < ?))
			LIMIT ?`,
			unixNS(before), cut, unixNS(before), cut, caps.SweepBatch)
		if err != nil {
			return nil, nil, err
		}
		roots = len(ids)
		all, err := closure(ctx, tx, ids, true)
		deleted = len(all)
		return all, nil, err
	})
	if err != nil {
		return 0, 0, err
	}
	return roots, deleted + extra, nil
}

// sweepRunlessSpans deletes the spans filed under a run id no runs row
// holds, once every span under that id started before the cutoff, with
// the non-weft spans and app log lines under them: the calls a later
// wake of a session answered (their run id is a step's), and what
// landed after its run was deleted. Write keeps them, for it cannot
// tell one from a call whose run is still on its way. Each batch is one
// writer transaction over at most caps.SweepBatch ids. It returns how
// many derived runs went with them.
func (d *DB) sweepRunlessSpans(ctx context.Context, before time.Time) (n int, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		var found int
		extra, err := d.deleteTxCount(ctx, obsdb.SessionKey{}, func(tx *sql.Tx) ([]string, []turns.Call, error) {
			ids, err := queryIDs(ctx, tx, `SELECT DISTINCT run_id FROM spans
				WHERE start_ns < ? AND run_id <> ''
				AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.run_id = spans.run_id)
				AND NOT EXISTS (SELECT 1 FROM spans AS s WHERE s.run_id = spans.run_id AND s.run_id <> '' AND s.start_ns >= ?)
				LIMIT ?`, unixNS(before), unixNS(before), caps.SweepBatch)
			found = len(ids)
			return ids, nil, err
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

// sweepBatchHook, when set (tests), sees how many run ids each
// sweepRunlessSpans batch deleted, its transaction committed.
var sweepBatchHook func(n int)

// sweptTurn is a session event the sweep takes: older than the cutoff
// and with no run of its turn left (one trace names both), or, under no
// turn, no run of its session. One bind, the cutoff.
const sweptTurn = `time_ns < ? AND NOT EXISTS (SELECT 1 FROM runs AS r
	WHERE r.namespace = e.namespace AND r.session_id = e.session_id AND r.session_id <> ''
	AND (e.turn_key = '' OR r.trace_id = e.turn_key))`

// sweepSessions deletes the sessions' thread records and compaction
// markers whose turn retention took (sweptTurn), from session_events
// and records, with the turn's app log lines and non-weft spans: its
// trace is the turn's alone. No run delete names them. A log line that
// names a session goes once it is older than the cutoff and the session
// has nothing else left. In batches of caps.SweepBatch turns, each one
// writer transaction.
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
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := d.writer.ExecContext(ctx, `DELETE FROM other_logs WHERE id IN (
			SELECT l.id FROM other_logs AS l WHERE l.session_id <> '' AND l.time_ns < ?
			AND NOT EXISTS (SELECT 1 FROM runs AS r WHERE r.namespace = l.namespace AND r.session_id = l.session_id AND r.session_id <> '')
			AND NOT EXISTS (SELECT 1 FROM session_events AS e WHERE e.namespace = l.namespace AND e.session_id = l.session_id)
			LIMIT ?)`, cut, caps.SweepBatch)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n < int64(caps.SweepBatch) {
			return err
		}
	}
}

// sweepTurns is one batch of sweepSessions: how many turns it took.
func (d *DB) sweepTurns(ctx context.Context, cut int64) (int, error) {
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rs, err := tx.QueryContext(ctx, `SELECT DISTINCT namespace, session_id, turn_key FROM session_events AS e
		WHERE `+sweptTurn+` LIMIT ?`, cut, caps.SweepBatch)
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
// not the main file's plus a WAL the size of the database (UX-S5a-12).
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

// deleteTx runs one deletion in a writer transaction: pick chooses the
// run ids (an error aborts, ErrNotFound included) and the calls that go
// with them, deleteRuns removes them — and with a session's key, the
// rows that name it.
func (d *DB) deleteTx(ctx context.Context, key obsdb.SessionKey, pick func(*sql.Tx) ([]string, []turns.Call, error)) error {
	_, err := d.deleteTxCount(ctx, key, pick)
	return err
}

// deleteTxCount is deleteTx reporting how many derived rows went beside
// the picked ids (deleteRuns: a stock agent under a deleted run's tool).
func (d *DB) deleteTxCount(ctx context.Context, key obsdb.SessionKey, pick func(*sql.Tx) ([]string, []turns.Call, error)) (int, error) {
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	ids, calls, err := pick(tx)
	if err != nil {
		return 0, err
	}
	extra, err := deleteRuns(ctx, tx, key, ids, calls)
	if err != nil {
		return 0, err
	}
	return extra, tx.Commit()
}

// closure is roots and every run whose parent_run_id chain reaches one
// of them. sweeping keeps a descendant out when it is running (and so
// its subtree with it): the sweep never deletes a running run.
func closure(ctx context.Context, tx *sql.Tx, roots []string, sweeping bool) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	frontier := roots
	for _, id := range roots {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	cut := time.Now().Add(-obsdb.InterruptedAfter).UnixNano()
	for len(frontier) > 0 {
		var next []string
		err := inChunks(frontier, func(ph string, args []any) error {
			q := `SELECT run_id FROM runs WHERE parent_run_id IN (` + ph + `)`
			if sweeping {
				q += ` AND ` + notRunning
				args = append(args, cut)
			}
			kids, err := queryIDs(ctx, tx, q, args...)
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

// deleteRuns removes the runs' rows from every obsdb table: the search
// index first (runs_fts has no run_id: its rows go by run_search's ids),
// then the records, the spans DeletedSpans names with the app log
// records under them, and the run rows — and the rows of the derived
// runs whose roots those spans take (obsdb.StockRunsOf), whose number
// it returns as extra. With a session's key (zero for none) the rows
// that name the session go too, whatever run id they carry — a run id
// alone does not say whose they are, a fork repeating its origin's turn
// and step ids — and everything of its turns' own traces no run owns.
// The calls' spans go by their id within its trace, for the same reason.
func deleteRuns(ctx context.Context, tx *sql.Tx, key obsdb.SessionKey, ids []string, calls []turns.Call) (extra int, err error) {
	if len(ids) == 0 && key.IsZero() {
		return 0, nil
	}
	deleted := make(map[string]bool, len(ids))
	for _, id := range ids {
		deleted[id] = true
	}
	var traces []string
	err = inChunks(ids, func(ph string, args []any) error {
		got, err := queryIDs(ctx, tx, `SELECT DISTINCT trace_id FROM spans WHERE run_id IN (`+ph+`)`, args...)
		traces = append(traces, got...)
		return err
	})
	if err != nil {
		return 0, err
	}
	traces = append(traces, obsdb.StockTraces(ids)...) // derived runs: their spans carry no run id
	called := map[obsdb.SpanLink]bool{}
	for _, c := range calls {
		traces = append(traces, c.TraceID)
		called[obsdb.SpanLink{TraceID: c.TraceID, RunID: c.ID}] = true
	}
	turnKeys := map[string]bool{}
	if !key.IsZero() {
		got, err := queryIDs(ctx, tx, `SELECT DISTINCT trace_id FROM spans WHERE `+ofSession, key.Namespace, key.ID)
		if err != nil {
			return 0, err
		}
		traces = append(traces, got...)
		if got, err = queryIDs(ctx, tx, `SELECT DISTINCT turn_key FROM session_events WHERE `+ofSession+` AND turn_key <> ''`, key.Namespace, key.ID); err != nil {
			return 0, err
		}
		traces = append(traces, got...)
		for _, t := range got {
			turnKeys[t] = true
		}
	}
	var links []obsdb.SpanLink
	err = inChunks(dedup(traces), func(ph string, args []any) error {
		rs, err := tx.QueryContext(ctx, `SELECT trace_id, span_id, parent_span_id, run_id, namespace, session_id FROM spans WHERE trace_id IN (`+ph+`)`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rs.Close() }()
		for rs.Next() {
			var l obsdb.SpanLink
			var k obsdb.SessionKey
			if err := rs.Scan(&l.TraceID, &l.SpanID, &l.ParentSpanID, &l.RunID, &k.Namespace, &k.ID); err != nil {
				return err
			}
			l.Own = called[obsdb.SpanLink{TraceID: l.TraceID, RunID: l.RunID}] ||
				!key.IsZero() && (k == key || turnKeys[l.TraceID] && l.RunID == "")
			links = append(links, l)
		}
		return rs.Err()
	})
	if err != nil {
		return 0, err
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
	ids = append(ids, derivedIDs...)
	for _, stmt := range []string{
		`DELETE FROM runs_fts WHERE rowid IN (SELECT id FROM run_search WHERE run_id IN (%s))`,
		`DELETE FROM run_search WHERE run_id IN (%s)`,
		`DELETE FROM run_tools WHERE run_id IN (%s)`,
		`DELETE FROM records WHERE run_id IN (%s)`,
		`DELETE FROM session_events WHERE run_id IN (%s) AND run_id <> ''`,
	} {
		if err := inChunks(ids, func(ph string, args []any) error {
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
	if !key.IsZero() {
		for _, table := range []string{"records", "session_events", "other_logs"} {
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
	// A run's own spans are all in keys; this catches a span whose
	// trace id the first read did not see (none today) so no span of a
	// deleted run outlives it.
	if err := inChunks(ids, func(ph string, args []any) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM spans WHERE run_id IN (`+ph+`)`, args...)
		return err
	}); err != nil {
		return 0, err
	}
	return extra, inChunks(ids, func(ph string, args []any) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE run_id IN (`+ph+`)`, args...)
		return err
	})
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
