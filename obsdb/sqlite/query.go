package sqlite

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// The read side. Status is derived on read through obsdb.DeriveStatus —
// never stored — and the SQL WHERE that filters by status must say the
// same thing the derivation does, so both are built from
// statusExpr.

const runColumns = `run_id, parent_run_id, parent_call_id, trace_id, agent, provider, model,
	manifest_hash, weft_version, service, namespace, session_id, public_id, turn,
	forked_from, resumed_from, caller_run_id, caller_call_id, meta,
	started_ns, finished_ns, last_seen_ns, finished_ok, failed, err,
	first_step, steps, step_begun, pending, stop_reason,
	input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens,
	event_count, delta_count, message_count,
	instructions_hash, catalog_hash, request_count, derived, root_ended,
	stopped_by, cancel_cause, events_emitted, messages_emitted, error_type, problems, called_subagent`

// promptPreviewColumn is the run row's prompt_preview: the
// prompt migration 0004's run_search holds, cut to
// obsdb.PromptPreviewRunes characters (” for a run with none).
const promptPreviewColumn = `COALESCE((SELECT substr(run_search.prompt, 1, 200) FROM run_search
	WHERE run_search.run_id = runs.run_id), '')`

// resumedByColumn is the run row's resumed_by (weft's record contract §6):
// the latest run by start time whose resumed_from names this run (a
// tie on started_ns goes to the larger id) — derived at read time, so a
// resumer stored before or after the parked run links it alike. Never
// the largest id alone: a core run id is random hex and a thread turn's
// <session>-t10 sorts before -t9. The partial index runs_resumed_from
// (0018) serves the equality — its condition is stated beside it, as
// sqlite needs — and the handful of resumers it finds are sorted
// (plan_internal_test.go pins the plan).
const resumedByColumn = `COALESCE((SELECT rb.run_id FROM runs AS rb
	WHERE rb.resumed_from = runs.run_id AND rb.resumed_from <> ''
	ORDER BY rb.started_ns DESC, rb.run_id DESC LIMIT 1), '')`

// statusExpr is the four-row table in SQL: it must agree with
// obsdb.DeriveStatus, whose test pins the boundaries — succeeded on a
// run_finish or on the stored invoke_agent span (root_ended, 0009).
// One bind parameter: the interrupted cutoff (now - InterruptedAfter).
const statusExpr = `CASE WHEN failed = 1 THEN 'failed'
	WHEN finished_ok = 1 OR root_ended = 1 THEN 'succeeded'
	WHEN last_seen_ns >= ? THEN 'running'
	ELSE 'interrupted' END`

func (d *DB) Runs(ctx context.Context, q obsdb.RunQuery) (_ obsdb.RunPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.RunPage{}, err
	}
	defer d.closedErr(&err)
	now := time.Now()
	where, args, err := d.runFilter(ctx, q, now)
	if err != nil {
		return obsdb.RunPage{}, err
	}
	var total int
	if err := d.reads.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM runs WHERE `+where, args...).Scan(&total); err != nil {
		return obsdb.RunPage{}, err
	}
	limit := obsdb.LimitOf(q.Limit)
	frag, qargs := where, append([]any{}, args...)
	// past is the cursor's direction: older runs, or newer under Oldest.
	past, dir := "<", "DESC"
	if q.Oldest {
		past, dir = ">", "ASC"
	}
	if !q.Before.IsZero() {
		ns := q.Before.UnixNano()
		if q.BeforeID != "" {
			frag += " AND (started_ns " + past + " ? OR (started_ns = ? AND run_id " + past + " ?))"
			qargs = append(qargs, ns, ns, q.BeforeID)
		} else {
			frag += " AND started_ns " + past + " ?"
			qargs = append(qargs, ns)
		}
	}
	frag += runOrder(q) + ` LIMIT ?`
	qargs = append(qargs, limit)
	rows, err := d.queryRunRows(ctx, frag, qargs, now)
	if err != nil {
		return obsdb.RunPage{}, err
	}
	page := obsdb.RunPage{Runs: rows, Total: total}
	if len(rows) == limit {
		// A page does not end inside a group of runs sharing one
		// Started: a caller paging on Before alone reads strictly older
		// next, and the rest of the group would never be listed. The
		// tied rows ride along — at most MaxTies of them, so one page
		// stays bounded however many runs share a timestamp; past that
		// the (Before, BeforeID) cursor resumes inside the group.
		last := rows[len(rows)-1]
		ties, err := d.queryRunRows(ctx,
			where+` AND started_ns = ? AND run_id `+past+` ? ORDER BY run_id `+dir+` LIMIT ?`,
			append(append([]any{}, args...), last.Started.UnixNano(), last.ID, obsdb.MaxTies), now)
		if err != nil {
			return obsdb.RunPage{}, err
		}
		page.Runs = append(page.Runs, ties...)
		end := page.Runs[len(page.Runs)-1]
		page.NextBefore, page.NextBeforeID = &end.Started, end.ID
	}
	return page, nil
}

// workedBeforeColumn is RunRow.WorkedBefore: the chain is followed by
// run id, each run once.
const workedBeforeColumn = `CASE WHEN resumed_from = '' THEN 0 ELSE (WITH RECURSIVE before(id) AS (
		SELECT runs.resumed_from UNION SELECT b.resumed_from FROM before CROSS JOIN runs AS b ON b.run_id = before.id WHERE b.resumed_from <> '')
	SELECT COALESCE(SUM(MAX(b.finished_ns - b.started_ns, 0)), 0) FROM before CROSS JOIN runs AS b ON b.run_id = before.id) END`

func (d *DB) Outcomes(ctx context.Context, q obsdb.RunQuery, since, until time.Time, limit int) (_ []obsdb.RunRow, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	now := time.Now()
	where, args, err := d.runFilter(ctx, q, now)
	if err != nil {
		return nil, err
	}
	rs, err := d.reads.QueryContext(ctx, `SELECT run_id, parent_run_id, agent, finished_ok OR root_ended, failed, error_type, pending, `+resumedByColumn+`,
		started_ns, finished_ns, last_seen_ns, `+workedBeforeColumn+` FROM runs WHERE `+where+` AND started_ns >= ? AND started_ns < ? ORDER BY started_ns DESC, run_id DESC LIMIT ?`,
		append(args, since.UnixNano(), until.UnixNano(), limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	for rs.Next() {
		var r obsdb.RunRow
		var ended, failed bool
		var started, seen int64
		var finished sql.NullInt64
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.Agent, &ended, &failed, &r.ErrorType, &r.Pending, &r.ResumedBy, &started, &finished, &seen, &r.WorkedBefore); err != nil {
			return nil, err
		}
		r.Started, r.LastSeen = time.Unix(0, started).UTC(), time.Unix(0, seen).UTC()
		if finished.Valid {
			t := time.Unix(0, finished.Int64).UTC()
			r.Finished = &t
		}
		r.Status = obsdb.DeriveStatus(failed, ended, r.LastSeen, now)
		out = append(out, r)
	}
	return out, rs.Err()
}

// runOrder is the Runs page's ORDER BY. The order is always newest
// first, run id breaking ties; only its spelling changes. On the
// all-runs list (ParentRunID "*") narrowed by last_seen_ns — the
// running filter or LastSeenAfter, the live backfill — the matches are
// few and runs_last_seen finds them, but sqlite prefers runs_all's
// order and walks every row until the LIMIT fills. The unary plus
// makes started_ns an expression no index orders, so the plan is
// SEARCH runs USING INDEX runs_last_seen (last_seen_ns>?) and a temp
// B-tree over the matches (TestRunListsUseTheirIndexes pins both).
// Not under a public id or session equality (a public id's live
// backfill, a session's running list): runs_public / runs_session_turns
// lead with that equality and narrow better than runs_last_seen, so the
// plain spelling stays and the planner keeps them.
func runOrder(q obsdb.RunQuery) string {
	if q.Oldest {
		return ` ORDER BY started_ns, run_id`
	}
	if q.ParentRunID == "*" && q.PublicID == "" && q.Session.IsZero() &&
		(q.Status == obsdb.StatusRunning || !q.LastSeenAfter.IsZero()) {
		return ` ORDER BY +started_ns DESC, run_id DESC`
	}
	return ` ORDER BY started_ns DESC, run_id DESC`
}

// runFilter is runWhere with the query's links followed.
func (d *DB) runFilter(ctx context.Context, q obsdb.RunQuery, now time.Time) (string, []any, error) {
	parent, err := d.namesOf(ctx, q.ParentRunID)
	if err != nil {
		return "", nil, err
	}
	caller, err := d.namesOf(ctx, q.CallerRunID)
	if err != nil {
		return "", nil, err
	}
	where, args := runWhere(q, now, parent, caller)
	return where, args, nil
}

// openPark is a run that waits: calls pending, and no run resumed it.
const openPark = `pending > 0 AND NOT EXISTS (SELECT 1 FROM runs AS rb
	WHERE rb.resumed_from = runs.run_id AND rb.resumed_from <> '')`

// runWhere builds the Runs WHERE fragment with its bind arguments, in
// text order. The status filter's condition carries statusExpr, whose
// own cutoff parameter binds first, so it is added before everything
// else. now is the read's clock — the same one queryRunRows derives
// the rows' statuses with, so filtering and rows cannot disagree.
// parent and caller are what a link to q.ParentRunID and q.CallerRunID
// may name.
func runWhere(q obsdb.RunQuery, now time.Time, parent, caller turns.Names) (string, []any) {
	var conds []string
	var args []any
	if q.Status != "" {
		cutoff := now.Add(-obsdb.InterruptedAfter).UnixNano()
		conds = append(conds, "("+statusExpr+") = ?")
		// A read-time word narrows its derived status: parked reads
		// succeeded, cancelled failed — its own condition below.
		args = append(args, cutoff, string(q.Status.Stored()))
		// Each running/failed condition below is implied by the CASE
		// (redundant), and is there for the planner: the CASE, with its
		// bind parameter, can be served by no index, while these name the
		// columns of runs_last_seen and runs_failed (0014), and
		// runs_failed_all (0015) for the all-runs failed page.
		switch q.Status {
		case obsdb.StatusRunning:
			conds = append(conds, "last_seen_ns >= ?")
			args = append(args, cutoff)
		case obsdb.StatusFailed:
			conds = append(conds, "failed = 1")
		case obsdb.StatusCancelled:
			conds = append(conds, "failed = 1 AND error_type = ?")
			args = append(args, obsdb.ErrorTypeCancelled)
		case obsdb.StatusParked:
			// An open park: pending calls and no resumer — resumed_by's
			// rule (resumedByColumn) as an anti-join over the partial
			// index runs_resumed_from.
			conds = append(conds, openPark)
		}
	}
	conds = append(conds, "1=1")
	if q.Agent != "" {
		conds = append(conds, "agent = ?")
		args = append(args, q.Agent)
	}
	if !q.Session.IsZero() {
		// The literal <> '' (redundant: the value is not empty) lets
		// the planner use the partial index runs_session, which only a
		// WHERE implying its own condition may.
		conds = append(conds, "namespace = ? AND session_id = ? AND session_id <> ''")
		args = append(args, q.Session.Namespace, q.Session.ID)
	}
	if len(q.Sessions) > 0 {
		// runs_session, as for Session: one IN over the set.
		in, iargs := keysIn("namespace, session_id", q.Sessions)
		conds = append(conds, in+" AND session_id <> ''")
		args = append(args, iargs...)
	}
	if q.IDs != nil {
		if len(q.IDs) == 0 {
			conds = append(conds, "0 = 1")
		} else {
			conds = append(conds, "run_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(q.IDs)), ",")+")") // the primary key
			for _, id := range q.IDs {
				args = append(args, id)
			}
		}
	}
	if q.PublicID != "" {
		conds = append(conds, "public_id = ? AND public_id <> ''") // runs_public
		args = append(args, q.PublicID)
	}
	if q.ErrorType != "" {
		conds = append(conds, "error_type = ?")
		args = append(args, q.ErrorType)
	}
	if q.Errs != nil {
		cond, cargs := errsCond(q.Errs)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if q.IDPrefix != "" {
		// A prefix as a byte range (no LIKE wildcard, no case folding):
		// every id with the prefix sorts at or after it and before its
		// successor (BINARY collation compares bytes), the range the
		// planner scans on the primary key. substr / length count
		// characters, not bytes, so a prefix ending inside a UTF-8
		// sequence would miss; a prefix of 0xFF bytes alone (no
		// successor) compares the id's leading bytes as a blob.
		if hi, ok := prefixEnd(q.IDPrefix); ok {
			conds = append(conds, "run_id >= ? AND run_id < ?")
			args = append(args, q.IDPrefix, hi)
		} else {
			conds = append(conds, "run_id >= ? AND substr(CAST(run_id AS BLOB), 1, ?) = CAST(? AS BLOB)")
			args = append(args, q.IDPrefix, len(q.IDPrefix), q.IDPrefix)
		}
	}
	if q.StoppedBy != "" {
		cond, cargs := stoppedByCond(q.StoppedBy)
		conds = append(conds, cond)
		args = append(args, cargs...)
	}
	if q.CallerRunID != "" {
		cond, a := caller.Linked("caller_run_id", "trace_id")
		conds = append(conds, cond+" AND caller_run_id <> ''") // runs_caller
		args = append(args, a...)
	}
	if q.TurnBelow > 0 {
		conds = append(conds, "turn < ?")
		args = append(args, q.TurnBelow)
	}
	if q.TurnAbove > 0 {
		conds = append(conds, "turn > ?")
		args = append(args, q.TurnAbove)
	}
	switch q.ParentRunID {
	case "":
		// Top-level: started from no run — no Subagent parent, no
		// caller link (a nested Generate is on its caller's page).
		// runs_started still leads on parent_run_id.
		conds = append(conds, "parent_run_id = '' AND caller_run_id = ''")
	case "*":
	default:
		cond, a := parent.Linked("parent_run_id", "trace_id")
		conds = append(conds, cond)
		args = append(args, a...)
	}
	if !q.LastSeenAfter.IsZero() {
		conds = append(conds, "last_seen_ns >= ?")
		args = append(args, q.LastSeenAfter.UnixNano())
	}
	for k, v := range q.Meta {
		// Key and value are both bound parameters (the store's finding:
		// a JSON path would have to quote the key into SQL).
		conds = append(conds, "EXISTS (SELECT 1 FROM json_each(runs.meta) WHERE json_each.key = ? AND json_each.value = ?)")
		args = append(args, k, v)
	}
	return strings.Join(conds, " AND "), args
}

// stoppedByCond is RunQuery.StoppedBy's condition with its binds: an
// exact match, or — for a filter ending in ':' (has_tool_call:) — a
// prefix, compared with substr so neither LIKE's wildcards nor its
// ASCII case folding apply.
func stoppedByCond(filter string) (string, []any) {
	if strings.HasSuffix(filter, ":") {
		return "substr(stopped_by, 1, length(?)) = ?", []any{filter, filter}
	}
	return "stopped_by = ?", []any{filter}
}

func (d *DB) Run(ctx context.Context, id string) (_ obsdb.RunDetail, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.RunDetail{}, err
	}
	defer d.closedErr(&err)
	now := time.Now()
	rows, err := d.queryRunRows(ctx, "run_id = ?", []any{id}, now)
	if err != nil {
		return obsdb.RunDetail{}, err
	}
	if len(rows) == 0 {
		return obsdb.RunDetail{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, id)
	}
	names, err := d.namesOf(ctx, id)
	if err != nil {
		return obsdb.RunDetail{}, err
	}
	cond, args := names.Linked("parent_run_id", "trace_id")
	children, err := d.queryRunRows(ctx, cond+" ORDER BY started_ns, run_id", args, now)
	if err != nil {
		return obsdb.RunDetail{}, err
	}
	return obsdb.RunDetail{RunRow: rows[0], Children: children}, nil
}

// queryRunRows selects run rows for a WHERE fragment. The fragment's
// args come first; when the fragment references statusExpr the cutoff
// is already among the caller's args (runWhere puts status filtering in
// its own prelude — see Runs). limit is always last. now is the clock
// the rows' statuses derive from — the caller's, so a read that also
// filters or groups by status uses one clock for both. A link that names
// a session's call is pointed at the run that asked for it (turns.Link).
func (d *DB) queryRunRows(ctx context.Context, where string, args []any, now time.Time) ([]obsdb.RunRow, error) {
	out, err := d.runRowsQuery(ctx, where, args, now)
	if err != nil {
		return nil, err
	}
	src, ptrs := links{d.reads, now}, rowPtrs(out)
	if err := turns.Spend(ctx, src, ptrs); err != nil {
		return nil, err
	}
	if err := turns.CallProblems(ctx, src, ptrs); err != nil {
		return nil, err
	}
	return out, turns.Link(ctx, src, ptrs)
}

func rowPtrs(rows []obsdb.RunRow) []*obsdb.RunRow {
	ptrs := make([]*obsdb.RunRow, len(rows))
	for i := range rows {
		ptrs[i] = &rows[i]
	}
	return ptrs
}

func (d *DB) runRowsQuery(ctx context.Context, where string, args []any, now time.Time) ([]obsdb.RunRow, error) {
	rs, err := d.reads.QueryContext(ctx, `SELECT `+runColumns+`, `+promptPreviewColumn+`, `+resumedByColumn+` FROM runs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	for rs.Next() {
		var r runRowScan
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.ParentCallID, &r.TraceID, &r.Agent, &r.Provider,
			&r.Model, &r.ManifestHash, &r.WeftVersion, &r.Service, &r.Namespace, &r.SessionID, &r.PublicID, &r.Turn,
			&r.ForkedFrom, &r.ResumedFrom, &r.CallerRunID, &r.CallerCallID, &r.Meta,
			&r.Started, &r.Finished, &r.LastSeen, &r.FinishedOK, &r.Failed, &r.Err,
			&r.FirstStep, &r.Answered, &r.StepBegun, &r.Pending, &r.StopReason,
			&r.InTok, &r.OutTok, &r.CachedTok, &r.CacheWrite, &r.ReasonTok,
			&r.EventCount, &r.DeltaCount, &r.MessageCount,
			&r.InstructionsHash, &r.CatalogHash, &r.RequestCount, &r.Derived, &r.RootEnded,
			&r.StoppedBy, &r.CancelCause, &r.EventsEmitted, &r.MessagesEmitted,
			&r.ErrorType, &r.Problems, &r.CalledSubagent, &r.PromptPreview, &r.ResumedBy); err != nil {
			return nil, err
		}
		row, err := scanRunRow(r, now)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rs.Err()
}

type runRowScan struct {
	ID, ParentRunID, ParentCallID, TraceID            string
	Agent, Provider, Model, ManifestHash, WeftVersion string
	Service, Namespace, SessionID, PublicID           string
	Turn                                              int
	ForkedFrom, Meta                                  string
	ResumedFrom, ResumedBy                            string
	CallerRunID, CallerCallID                         string
	Started, LastSeen                                 int64
	Finished                                          sql.NullInt64
	FinishedOK, Failed                                bool
	Err, StopReason                                   string
	FirstStep, Answered, StepBegun, Pending           int
	InTok, OutTok, CachedTok, CacheWrite, ReasonTok   int64
	EventCount, DeltaCount, MessageCount              int64
	InstructionsHash, CatalogHash                     string
	RequestCount                                      int64
	Derived, RootEnded, CalledSubagent                bool
	StoppedBy, CancelCause                            string
	EventsEmitted, MessagesEmitted                    int64
	ErrorType, Problems                               string
	PromptPreview                                     string
}

func scanRunRow(r runRowScan, now time.Time) (obsdb.RunRow, error) {
	row := obsdb.RunRow{
		ID: r.ID, ParentRunID: r.ParentRunID, ParentCallID: r.ParentCallID, TraceID: r.TraceID,
		Agent: r.Agent, Provider: r.Provider, Model: r.Model,
		ManifestHash: r.ManifestHash, WeftVersion: r.WeftVersion, Service: r.Service,
		Namespace: r.Namespace, SessionID: r.SessionID, PublicID: r.PublicID, Turn: r.Turn,
		ForkedFrom:  r.ForkedFrom,
		ResumedFrom: r.ResumedFrom, ResumedBy: r.ResumedBy,
		CallerRunID: r.CallerRunID, CallerCallID: r.CallerCallID,
		Started:  time.Unix(0, r.Started).UTC(),
		LastSeen: time.Unix(0, r.LastSeen).UTC(),
		Err:      r.Err, FirstStep: r.FirstStep, Steps: turns.CountSteps(r.Answered, r.StepBegun, r.FirstStep), AnsweredSteps: r.Answered, Pending: r.Pending, StopReason: r.StopReason,
		Usage: core.Usage{
			InputTokens: r.InTok, OutputTokens: r.OutTok,
			CachedInputTokens: r.CachedTok, CacheWriteTokens: r.CacheWrite,
			ReasoningTokens: r.ReasonTok,
		},
		EventCount: r.EventCount, DeltaCount: r.DeltaCount, MessageCount: r.MessageCount,
		InstructionsHash: r.InstructionsHash, CatalogHash: r.CatalogHash, RequestCount: r.RequestCount,
		PromptPreview: r.PromptPreview, Derived: r.Derived, RootEnded: r.RootEnded,
		FinishRecorded: r.FinishedOK,
		StoppedBy:      r.StoppedBy, CancelCause: r.CancelCause,
		EventsEmitted: r.EventsEmitted, MessagesEmitted: r.MessagesEmitted,
		ErrorType: r.ErrorType, Problems: problemsOf(r.Problems),
		CalledSubagent: r.CalledSubagent,
	}
	if r.Finished.Valid {
		f := time.Unix(0, r.Finished.Int64).UTC()
		row.Finished = &f
	}
	if r.Meta != "" && r.Meta != "{}" {
		if err := json.Unmarshal([]byte(r.Meta), &row.Meta); err != nil {
			return obsdb.RunRow{}, fmt.Errorf("sqlite: run %s: meta column: %w", r.ID, err)
		}
	}
	row.Status = obsdb.DeriveStatus(r.Failed, r.FinishedOK || r.RootEnded, row.LastSeen, now)
	// A failed root is terminal: nothing is coming, so it never settles
	// (the event page calls it done at once, the same rule).
	row.Settling = obsdb.DeriveSettling(r.RootEnded && !r.Derived && !r.Failed, r.FinishedOK, row.LastSeen, now)
	return row, nil
}

func (d *DB) Events(ctx context.Context, runID string, after int64, limit int) (_ obsdb.EventPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.EventPage{}, err
	}
	defer d.closedErr(&err)
	// The run's terminal flags are read before its events, never after:
	// a batch committing between the two reads (the last events plus
	// run_finish) would otherwise make a page that is Done yet misses
	// those events, and a reader following the run to Done would stop
	// short of its tail. Read in this order, Done only ever says "the
	// run was already terminal when these events were read".
	var finishedOK, failed, rootEnded, derived bool
	var eventCount, lastSeen int64
	err = d.reads.QueryRowContext(ctx,
		`SELECT finished_ok, failed, root_ended, derived, last_seen_ns, event_count FROM runs WHERE run_id = ?`, runID).
		Scan(&finishedOK, &failed, &rootEnded, &derived, &lastSeen, &eventCount)
	if err == sql.ErrNoRows {
		return obsdb.EventPage{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	if err != nil {
		return obsdb.EventPage{}, err
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	// One row past the limit answers "is there more" in the same read.
	rs, err := d.reads.QueryContext(ctx,
		`SELECT run_id, pos, time_ns, body, attrs FROM records WHERE run_id = ? AND kind = 'event' AND pos > ? ORDER BY pos LIMIT ?`,
		runID, after, limit+1)
	if err != nil {
		return obsdb.EventPage{}, err
	}
	defer func() { _ = rs.Close() }()
	var page obsdb.EventPage
	if err := scanEvents(rs, func(_ string, e obsdb.PosEvent) { page.Events = append(page.Events, e) }); err != nil {
		return obsdb.EventPage{}, err
	}
	if len(page.Events) > limit {
		page.Events = page.Events[:limit]
		last := page.Events[limit-1].Pos
		page.NextAfter = &last
	} else {
		// Every stored event returned: done only when the run is
		// terminal — a running run may still emit more, and a root-ended
		// one's trailing records are waited for while it settles
		// (obsdb.EventPage.Done).
		page.Done = finishedOK || failed ||
			(rootEnded && !obsdb.DeriveSettling(rootEnded && !derived && !failed, finishedOK, time.Unix(0, lastSeen), time.Now()))
	}
	gaps, err := d.eventGaps(ctx, runID, eventCount)
	if err != nil {
		return obsdb.EventPage{}, err
	}
	page.Gaps = gaps
	return page, nil
}

// scanEvents reads rows of run_id, pos, time_ns, body and attrs.
func scanEvents(rs *sql.Rows, row func(run string, e obsdb.PosEvent)) error {
	for rs.Next() {
		var run string
		var ev obsdb.PosEvent
		var ns int64
		var body, attrs []byte
		if err := rs.Scan(&run, &ev.Pos, &ns, &body, &attrs); err != nil {
			return err
		}
		ev.Time = timeOf(ns)
		ev.Event = json.RawMessage(body)
		var st obsdb.StoredRecord
		if err := storedAttrs(attrs, &st); err != nil {
			return err
		}
		ev.Content, ev.TruncatedBytes, ev.Model = st.Content, st.TruncatedBytes, st.Model
		row(run, ev)
	}
	return rs.Err()
}

// eventGaps returns the durable positions missing below the high-water
// mark: a lost batch, never a delta (deltas are on their own counter,
// so their absence cannot open a hole here). At most obsdb.MaxGaps are
// listed.
//
// count is the run's event_count, read before this call. Positions are
// unique per run, so count rows inside 0..max with count = max+1 leave
// no room for a hole: the common, gapless run is answered from the two
// ends of the key without reading every position on every page. A
// count read earlier than the positions can only be too small, which
// falls through to the scan.
func (d *DB) eventGaps(ctx context.Context, runID string, count int64) ([]int64, error) {
	var lo, hi sql.NullInt64
	if err := d.reads.QueryRowContext(ctx,
		`SELECT (SELECT MIN(pos) FROM records WHERE run_id = ? AND kind = 'event'),
		        (SELECT MAX(pos) FROM records WHERE run_id = ? AND kind = 'event')`,
		runID, runID).Scan(&lo, &hi); err != nil {
		return nil, err
	}
	if !hi.Valid || (lo.Int64 >= 0 && count == hi.Int64+1) {
		return nil, nil
	}
	rs, err := d.reads.QueryContext(ctx,
		`SELECT pos FROM records WHERE run_id = ? AND kind = 'event' AND pos >= 0 ORDER BY pos`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var gaps []int64
	next := int64(0)
	for rs.Next() && len(gaps) < obsdb.MaxGaps {
		var p int64
		if err := rs.Scan(&p); err != nil {
			return nil, err
		}
		// The hole below p, bounded: a stray position (a foreign
		// sender's weft.event.pos of 10^12) must not turn one page
		// read into a trillion-element list.
		for ; next < p && len(gaps) < obsdb.MaxGaps; next++ {
			gaps = append(gaps, next)
		}
		next = p + 1
	}
	return gaps, rs.Err()
}

func (d *DB) Transcript(ctx context.Context, runID string) ([]json.RawMessage, error) {
	batches, err := d.TranscriptBatches(ctx, runID)
	return obsdb.TranscriptBodies(batches), err
}

func (d *DB) TranscriptBatches(ctx context.Context, runID string) (_ []obsdb.TranscriptBatch, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	if err := d.runExists(ctx, runID); err != nil {
		return nil, err
	}
	of, err := d.Transcripts(ctx, []string{runID}, []string{runID})
	return of[runID], err
}

func (d *DB) Transcripts(ctx context.Context, runs, inputs []string) (_ map[string][]obsdb.TranscriptBatch, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return d.transcripts(ctx, transcriptsSQL, jsonList(runs), jsonList(inputs))
}

// transcripts are the batches sql selects: run_id, pos, step, body and
// attrs, by run and position.
func (d *DB) transcripts(ctx context.Context, sql string, args ...any) (map[string][]obsdb.TranscriptBatch, error) {
	// step is the record's weft.step.index, stored by the write path
	// (-1 when absent); the input flag is read from the attribute column.
	rs, err := d.reads.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := map[string][]obsdb.TranscriptBatch{}
	for rs.Next() {
		var (
			run   string
			b     obsdb.TranscriptBatch
			body  []byte
			attrs []byte
		)
		if err := rs.Scan(&run, &b.Index, &b.Step, &body, &attrs); err != nil {
			return nil, err
		}
		input, reason := messagesFlags(attrs)
		if reason != "" {
			continue // a compaction view (weft's ADR 0028 §8) is not transcript: Compactions reads it
		}
		b.Messages = json.RawMessage(body)
		b.Input = input
		out[run] = append(out[run], b)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	// A resume's rebuilt tool message supersedes the partial one its
	// input record carried (the later record is the authoritative one).
	for run := range out {
		out[run] = obsdb.DedupBatches(out[run])
	}
	return out, nil
}

// transcriptsSQL is the messages records of a list of runs, the input
// (messagesFlags) of those in a second list alone.
const transcriptsSQL = `SELECT run_id, pos, step, body, attrs FROM records
	WHERE run_id IN (SELECT value FROM json_each(?)) AND kind = 'messages' AND pos >= 0
	  AND (COALESCE(json_extract(attrs, '$."weft.messages.input"'), 0) NOT IN (1, 'true') OR run_id IN (SELECT value FROM json_each(?)))
	ORDER BY run_id, pos`

// messagesFlags reads weft.messages.input (a bool, or the string an
// OTLP sender may have sent) and weft.messages.reason from a record's
// stored attributes.
func messagesFlags(attrs []byte) (input bool, reason string) {
	var a struct {
		Input  any `json:"weft.messages.input"`
		Reason any `json:"weft.messages.reason"`
	}
	if json.Unmarshal(attrs, &a) != nil {
		return false, ""
	}
	switch v := a.Input.(type) {
	case bool:
		input = v
	case string:
		input = v == "true"
	}
	// A reason of any type reads as "not growth", as ClickHouse's
	// stringified column does: a non-string reason must not demote a
	// view into the transcript on one backend only.
	switch v := a.Reason.(type) {
	case nil:
	case string:
		reason = v
	default:
		reason = fmt.Sprint(v)
	}
	return input, reason
}

func (d *DB) Compactions(ctx context.Context, runID string) (_ []obsdb.Compaction, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	run, err := narrowRuns(ctx, d.reads, time.Now(), `run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	if len(run) == 0 {
		return nil, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	// The views are messages records whose attributes name a reason (the
	// instr narrows the scan; CompactionOf decides).
	rs, err := d.reads.QueryContext(ctx,
		`SELECT pos, step, body, attrs FROM records WHERE run_id = ?
		AND kind = 'messages' AND instr(attrs, '"weft.messages.reason"') > 0`, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := []obsdb.Compaction{}
	for rs.Next() {
		var (
			pos         int64
			step        int
			body, attrs []byte
		)
		if err := rs.Scan(&pos, &step, &body, &attrs); err != nil {
			return nil, err
		}
		var m map[string]any
		if len(attrs) > 0 {
			if err := unmarshalAttrs(attrs, &m); err != nil {
				return nil, fmt.Errorf("sqlite: run %s record %d attrs: %w", runID, pos, err)
			}
		}
		c, ok, err := obsdb.CompactionOf("messages", pos, step, m, body)
		if err != nil {
			return nil, fmt.Errorf("sqlite: run %s: %w", runID, err)
		}
		if ok {
			out = append(out, c)
		}
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	// The markers are the turn's: thread knows no run of it.
	markers, err := d.reads.QueryContext(ctx, `SELECT body FROM session_events
		WHERE namespace = ? AND session_id = ? AND turn_key = ? AND turn_key <> '' AND kind = 'compaction'
		ORDER BY time_ns, run_id, body`, run[0].Namespace, run[0].SessionID, run[0].TurnKey())
	if err != nil {
		return nil, err
	}
	defer func() { _ = markers.Close() }()
	for markers.Next() {
		var body []byte
		if err := markers.Scan(&body); err != nil {
			return nil, err
		}
		c, err := turns.Marker(body)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := markers.Err(); err != nil {
		return nil, err
	}
	obsdb.SortCompactions(out)
	return out, nil
}

func (d *DB) RunSpans(ctx context.Context, runID string) (_ []obsdb.Span, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	if err := d.runExists(ctx, runID); err != nil {
		return nil, err
	}
	if trace, _, ok := obsdb.ParseStockRunID(runID); ok {
		// A derived run (weft's record contract §9) names no span by
		// run id: its spans are its root's subtree, read from the
		// trace (obsdb.StockRunSpans).
		spans, err := d.querySpans(ctx, `trace_id = ? ORDER BY start_ns, span_id`, trace)
		if err != nil {
			return nil, err
		}
		return obsdb.StockRunSpans(spans, runID), nil
	}
	spans, err := d.querySpans(ctx, runSpansWhere, runID)
	if err != nil {
		return nil, err
	}
	calls, err := d.callSpans(ctx, runID)
	if err != nil || len(calls) == 0 {
		return spans, err
	}
	spans = append(spans, calls...)
	slices.SortFunc(spans, obsdb.CompareSpans)
	return spans, nil
}

// runSpansWhere is RunSpans' read: the run_id equality with the
// partial index spans_run's own condition (0001: WHERE run_id <> ”)
// beside it, without which sqlite never uses a partial index and scans
// the whole spans table (plan_internal_test.go pins the plan).
const runSpansWhere = `run_id = ? AND run_id <> '' ORDER BY start_ns, span_id`

// The run tree's two reads (RunTreeSpans), each planned on an index
// (plan_internal_test.go pins them):
//
//   - treeRowsSQL: the run and its descendants' rows — a recursive walk
//     down runs.parent_run_id (runs_started, 0014: parent_run_id leads
//     it) from the run and what the calls it asked for started, with the ids core's id rule names its
//     descendants (?2 < run_id < ?3: the run's id + "/" and + "0", the
//     byte after "/"; runs' primary key — a superset, narrowed in the
//     statement itself, before the LIMIT: a row of it that names no
//     parent is kept only in core's child shape, obsdb.TreeChildID
//     spelled in SQL, so the row cap counts members and app-shaped ids
//     under the run never push a real descendant past it) — in
//     RunRow order, each row
//     looked up by key (CROSS JOIN keeps the walk outermost: without
//     it sqlite scans runs in started order to skip the sort);
//   - treeSpansSQL: the members' spans by run id (spans_run, its
//     partial condition stated), with those of the run's calls in its
//     own trace (a fork repeats its origin's step ids), in start order,
//     at most obsdb.TreeSpanCap + 1.
//
// A span with a weft.run.id always has its run's row (Write upserts it
// from the span, the span's weft.parent.run.id its parent), so the
// rows name every run a span of the tree can belong to.
const (
	treeRowsSQL = `WITH RECURSIVE tree(id) AS (
		SELECT ?1
		UNION SELECT run_id FROM runs WHERE parent_run_id IN (SELECT value FROM json_each(?5)) AND trace_id = ?6
		UNION SELECT run_id FROM (SELECT run_id, parent_run_id, substr(run_id, length(?2) + 1) AS rest
			FROM runs WHERE run_id > ?2 AND run_id < ?3)
			WHERE parent_run_id <> '' OR (instr(rest, '/') > 1 AND length(rest) > instr(rest, '/')
				AND (substr(rest, 1, instr(rest, '/') - 1) = 'resume' OR substr(rest, 1, instr(rest, '/') - 1) NOT GLOB '*[^0-9]*'))
		UNION SELECT r.run_id FROM runs AS r JOIN tree AS t ON r.parent_run_id = t.id
	)
	SELECT r.run_id, r.parent_run_id, r.public_id, r.meta, r.started_ns, r.failed, r.finished_ok, r.root_ended, r.last_seen_ns
	FROM tree AS t CROSS JOIN runs AS r ON r.run_id = t.id
	ORDER BY r.started_ns, r.run_id LIMIT ?4`
	treeSpansSQL = `SELECT ` + spanColumns + ` FROM spans
	WHERE run_id IN (SELECT value FROM json_each(?1)) AND run_id <> ''
	UNION ALL SELECT ` + spanColumns + ` FROM spans INDEXED BY spans_run
	WHERE run_id IN (SELECT value FROM json_each(?2)) AND run_id <> '' AND trace_id = ?3
	ORDER BY start_ns, span_id LIMIT ?4`
)

// RunTreeSpans is obsdb.TreeReader's. A weft run's subtree is found
// from the run rows before a span is read (treeRowsSQL, one recursive
// statement; obsdb.TreeMembers places a row whose parent chain does
// not reach the run by the id rule), then the members' spans are read
// by run id, in any trace, capped (treeSpansSQL, obsdb.CapTree): the
// run's trace is never read whole. A derived run (no run id on its
// spans) is cut from its trace, as RunSpans reads it, the trace's first
// obsdb.TreeTraceCap spans (stockTreeWhere). Every statement is bounded
// by the tree's own size: the walk visits each member row once.
func (d *DB) RunTreeSpans(ctx context.Context, q obsdb.TreeQuery) (_ obsdb.RunTree, err error) {
	runID := q.RunID
	if err := d.checkOpen(); err != nil {
		return obsdb.RunTree{}, err
	}
	defer d.closedErr(&err)
	if err := d.runExists(ctx, runID); err != nil {
		return obsdb.RunTree{}, err
	}
	if trace, _, ok := obsdb.ParseStockRunID(runID); ok {
		spans, err := d.querySpans(ctx, stockTreeWhere(), trace)
		if err != nil {
			return obsdb.RunTree{}, err
		}
		cut := len(spans) > caps.TreeTrace
		tree := obsdb.CapTree(spans[:min(len(spans), caps.TreeTrace)], false, q, nil, nil, nil)
		tree.TraceTruncated = cut
		return tree, nil
	}
	names, err := d.namesOf(ctx, runID)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	rows, err := d.treeRows(ctx, names)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	rowsCut := len(rows) > caps.TreeRow
	rows = rows[:min(len(rows), caps.TreeRow)]
	parents := make(map[string]string, len(rows))
	for _, r := range rows {
		parents[r.ID] = r.ParentRunID
	}
	ids := obsdb.TreeReadIDs(q, parents, rows) // the runs'; the calls' spans are read in the run's trace alone
	rs, err := d.reads.QueryContext(ctx, treeSpansSQL, jsonList(ids), jsonList(names.Calls), names.Trace, caps.TreeSpan+1)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	defer func() { _ = rs.Close() }()
	var spans []obsdb.Span
	if err := scanSpans(rs, nil, func(s obsdb.Span) { spans = append(spans, s) }); err != nil {
		return obsdb.RunTree{}, err
	}
	for _, c := range names.Calls {
		parents[c] = runID
	}
	return obsdb.CapTree(spans, rowsCut || len(spans) > caps.TreeSpan, q, parents, rows, names.Calls), nil
}

// stockTreeWhere is a derived run's tree read: its trace in start
// order, the first obsdb.TreeTraceCap spans and one more (the trace
// holds more: RunTree.TraceTruncated), on the primary key.
func stockTreeWhere() string {
	return fmt.Sprintf(`trace_id = ? ORDER BY start_ns, span_id LIMIT %d`, caps.TreeTrace+1)
}

// treeRows is treeRowsSQL for the run: at most obsdb.TreeRowCap rows and
// one more (the caller cuts the tree there, Truncated).
func (d *DB) treeRows(ctx context.Context, names turns.Names) ([]obsdb.TreeRun, error) {
	runID := names.Run
	rs, err := d.reads.QueryContext(ctx, treeRowsSQL, runID, runID+"/", runID+"0", caps.TreeRow+1, jsonList(names.Calls), names.Trace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.TreeRun
	now := time.Now()
	for rs.Next() {
		var r obsdb.TreeRun
		var started, seen int64
		var failed, finished, rootEnded bool
		var meta string
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.PublicID, &meta, &started, &failed, &finished, &rootEnded, &seen); err != nil {
			return nil, err
		}
		if meta != "" && meta != "{}" {
			if err := json.Unmarshal([]byte(meta), &r.Meta); err != nil {
				return nil, fmt.Errorf("sqlite: tree run %s meta: %w", r.ID, err)
			}
		}
		// The id range is a superset: a row it found that names no
		// parent is kept only in core's child shape (obsdb.TreeChildID),
		// the rows ClickHouse's treeIDCondition reads — so both backends
		// hand obsdb.TreeMembers the same runs. treeRowsSQL applies the
		// shape before its LIMIT; this is the Go rule held beside it, so
		// the two can never disagree silently.
		if r.ID != runID && r.ParentRunID == "" && !obsdb.TreeChildID(runID, r.ID) {
			continue
		}
		if slices.Contains(names.Calls, r.ParentRunID) {
			r.ParentRunID = runID // its call's run
		}
		r.Started = timeOf(started)
		r.Status = obsdb.DeriveStatus(failed, finished || rootEnded, timeOf(seen), now)
		out = append(out, r)
	}
	return out, rs.Err()
}

// childChunk bounds one ChildRuns statement's parent ids (sqlite's
// bind-parameter limit is far above it).
const childChunk = 500

// ChildRuns is obsdb.TreeReader's: the parents' children in one
// statement per childChunk ids, `parent_run_id IN (…)` on runs_started
// (0014: parent_run_id leads it), grouped in Go; each statement reads
// at most what is left of obsdb.ChildRunsCap and one more, the one more
// answering obsdb.ErrChildRunsCapped.
func (d *DB) ChildRuns(ctx context.Context, parentIDs []string) (_ map[string][]obsdb.RunRow, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	out := map[string][]obsdb.RunRow{}
	now := time.Now()
	left := caps.ChildRuns
	calls, err := turns.Asked(ctx, links{d.reads, now}, parentIDs)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(parentIDs)
	for _, c := range calls {
		names = append(names, c.ID)
	}
	for start := 0; start < len(names); start += childChunk {
		ids := names[start:min(start+childChunk, len(names))]
		args := make([]any, len(ids), len(ids)+1)
		for i, id := range ids {
			args[i] = id
		}
		args = append(args, left+1)
		rows, err := d.queryRunRows(ctx, childRunsWhere(len(ids))+` LIMIT ?`, args, now)
		if err != nil {
			return nil, err
		}
		if len(rows) > left {
			return nil, obsdb.ErrChildRunsCapped
		}
		left -= len(rows)
		for _, r := range rows {
			if slices.Contains(parentIDs, r.ParentRunID) { // else a call of that id in another trace started it
				out[r.ParentRunID] = append(out[r.ParentRunID], r)
			}
		}
	}
	if len(calls) > 0 && len(names) > childChunk {
		for _, rows := range out { // one parent's ids may be in two chunks
			slices.SortFunc(rows, func(a, b obsdb.RunRow) int {
				return cmp.Or(a.Started.Compare(b.Started), strings.Compare(a.ID, b.ID))
			})
		}
	}
	return out, nil
}

// childRunsWhere is ChildRuns' WHERE for n parent ids, in
// RunDetail.Children's order. A top-level run's ” parent is never
// asked for: the caller names runs.
func childRunsWhere(n int) string {
	return `parent_run_id IN (?` + strings.Repeat(`, ?`, n-1) + `) AND parent_run_id <> '' ORDER BY started_ns, run_id`
}

func (d *DB) Trace(ctx context.Context, traceID string) (_ []obsdb.Span, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return d.querySpans(ctx, `trace_id = ? ORDER BY start_ns, span_id`, traceID)
}

// Traces groups the spans table by trace id (obsdb.DB.Traces): the
// filters in HAVING over the group's aggregates — a trace's Start is
// MIN(start_ns), never one span's — and three keyed reads for the
// page's roots, services and run ids. With no window it is one scan of
// the primary key's order; a Since window narrows the groups first to
// the traces with a span at or after it (spans_start, migration 0019;
// a necessary condition of MIN(start_ns) >= since, so HAVING still
// decides — obsdb/clickhouse's traceInner narrows the same way). The
// public id filter reads weft.session.public_id off every span's attrs, the
// attribute a trace detail read checks.
func (d *DB) Traces(ctx context.Context, q obsdb.TraceQuery) (_ obsdb.TracePage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TracePage{}, err
	}
	defer d.closedErr(&err)
	group, having, args := traceGroup(q)
	var total int
	if err := d.reads.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (`+group+having+`)`, args...).Scan(&total); err != nil {
		return obsdb.TracePage{}, err
	}
	limit := obsdb.LimitOf(q.Limit)
	frag, qargs := having, append([]any{}, args...)
	if !q.Before.IsZero() {
		ns := q.Before.UnixNano()
		if q.BeforeID != "" {
			frag += " AND (MIN(start_ns) < ? OR (MIN(start_ns) = ? AND trace_id < ?))"
			qargs = append(qargs, ns, ns, q.BeforeID)
		} else {
			frag += " AND MIN(start_ns) < ?"
			qargs = append(qargs, ns)
		}
	}
	rows, err := d.queryTraceRows(ctx, group+frag+` ORDER BY MIN(start_ns) DESC, trace_id DESC LIMIT ?`,
		append(qargs, limit))
	if err != nil {
		return obsdb.TracePage{}, err
	}
	page := obsdb.TracePage{Traces: rows, Total: total}
	if len(rows) == limit {
		// The tied traces ride along (RunPage's rule), up to MaxTies.
		last := rows[len(rows)-1]
		ties, err := d.queryTraceRows(ctx,
			group+having+` AND MIN(start_ns) = ? AND trace_id < ? ORDER BY trace_id DESC LIMIT ?`,
			append(append([]any{}, args...), last.Start.UnixNano(), last.TraceID, obsdb.MaxTies))
		if err != nil {
			return obsdb.TracePage{}, err
		}
		page.Traces = append(page.Traces, ties...)
		end := page.Traces[len(page.Traces)-1]
		page.NextBefore, page.NextBeforeID = &end.Start, end.TraceID
	}
	if err := d.fillTraces(ctx, page.Traces); err != nil {
		return obsdb.TracePage{}, err
	}
	return page, nil
}

// sqlStockOp is obsdb.StockCandidate's operation rule over a spans row
// (its run_id checked apart): gen_ai.operation.name one of the three,
// or, without it, the span name's prefix.
const sqlStockOp = `(run_id = '' AND (
	COALESCE(json_extract(attrs, '$."gen_ai.operation.name"'), '') IN ('invoke_agent', 'chat', 'execute_tool')
	OR (COALESCE(json_extract(attrs, '$."gen_ai.operation.name"'), '') = '' AND (
		name LIKE 'invoke\_agent%' ESCAPE '\' OR name LIKE 'execute\_tool%' ESCAPE '\' OR name = 'chat' OR name LIKE 'chat %'))))`

// traceGroup builds Traces' grouped select up to its HAVING keyword
// and the HAVING fragment over one trace's group of spans, with their
// bind arguments in text order.
func traceGroup(q obsdb.TraceQuery) (group, having string, args []any) {
	group = `SELECT trace_id, MIN(start_ns), MAX(end_ns), COUNT(*), MAX(status_code = 2)
		FROM spans `
	var where []string
	if !q.Since.IsZero() {
		where = append(where, `trace_id IN (SELECT trace_id FROM spans WHERE start_ns >= ?)`)
		args = append(args, q.Since.UnixNano())
	}
	if q.IDPrefix != "" {
		// RunQuery.IDPrefix's byte range on the trace id (the spans
		// table's trace_id index).
		if hi, ok := prefixEnd(q.IDPrefix); ok {
			where = append(where, "trace_id >= ? AND trace_id < ?")
			args = append(args, q.IDPrefix, hi)
		} else {
			where = append(where, "trace_id >= ? AND substr(CAST(trace_id AS BLOB), 1, ?) = CAST(? AS BLOB)")
			args = append(args, q.IDPrefix, len(q.IDPrefix), q.IDPrefix)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
		// A span carrying the pair: key and value bound (runsWhere's
		// json_each rule — no key quoted into a JSON path).
		where = append(where, `trace_id IN (SELECT s.trace_id FROM spans AS s, json_each(s.attrs) AS j WHERE j.key = ? AND j.value = ?)`)
		args = append(args, k, q.Meta[k])
	}
	if len(where) > 0 {
		group += `WHERE ` + strings.Join(where, " AND ") + ` `
	}
	group += `GROUP BY trace_id HAVING `
	conds := []string{"1=1"}
	if q.Service != "" {
		conds = append(conds, "SUM(service = ?) > 0")
		args = append(args, q.Service)
	}
	if q.NotRun {
		// GenAI spans, no weft run, no derived row (TraceQuery.NotRun).
		conds = append(conds, `SUM(`+sqlStockOp+`) > 0`, `SUM(run_id <> '') = 0`,
			`trace_id NOT IN (SELECT trace_id FROM runs WHERE derived = 1)`)
	}
	if q.PublicID != "" {
		conds = append(conds, `SUM(COALESCE(json_extract(attrs, '$."weft.session.public_id"'), '') <> ?) = 0`)
		args = append(args, q.PublicID)
	}
	if !q.Since.IsZero() {
		conds = append(conds, "MIN(start_ns) >= ?")
		args = append(args, q.Since.UnixNano())
	}
	if !q.Until.IsZero() {
		conds = append(conds, "MIN(start_ns) < ?")
		args = append(args, q.Until.UnixNano())
	}
	return group, strings.Join(conds, " AND "), args
}

// queryTraceRows reads the grouped columns of Traces' select.
func (d *DB) queryTraceRows(ctx context.Context, query string, args []any) ([]obsdb.TraceRow, error) {
	rs, err := d.reads.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.TraceRow
	for rs.Next() {
		var r obsdb.TraceRow
		var start, end int64
		var failed int
		if err := rs.Scan(&r.TraceID, &start, &end, &r.SpanCount, &failed); err != nil {
			return nil, err
		}
		r.Start, r.End, r.Error = timeOf(start), timeOf(end), failed == 1
		out = append(out, r)
	}
	return out, rs.Err()
}

// fillTraces completes a page's rows by trace id: the root (the
// earliest parentless span), the service (the root's, else the
// earliest span's) and the distinct run ids, derived runs' included.
func (d *DB) fillTraces(ctx context.Context, rows []obsdb.TraceRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]any, len(rows))
	byID := make(map[string]*obsdb.TraceRow, len(rows))
	for i := range rows {
		ids[i] = rows[i].TraceID
		byID[rows[i].TraceID] = &rows[i]
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	// The first span of each trace, a parentless one before any other:
	// the root when there is one, the earliest span otherwise.
	rs, err := d.reads.QueryContext(ctx, `SELECT trace_id, span_id, name, service, parent_span_id = '' FROM (
		SELECT trace_id, span_id, name, service, parent_span_id, ROW_NUMBER() OVER (
			PARTITION BY trace_id ORDER BY parent_span_id <> '', start_ns, span_id) AS rn
		FROM spans WHERE trace_id IN `+in+`) WHERE rn = 1`, ids...)
	if err != nil {
		return err
	}
	for rs.Next() {
		var id, spanID, name, service string
		var root int
		if err := rs.Scan(&id, &spanID, &name, &service, &root); err != nil {
			_ = rs.Close()
			return err
		}
		if r := byID[id]; r != nil {
			r.Service = service
			if root == 1 {
				r.Root = &obsdb.TraceRoot{SpanID: spanID, Name: name}
			}
		}
	}
	if err := rs.Close(); err != nil {
		return err
	}
	// The weft runs the spans name, and the runs derived from the
	// trace's stock GenAI spans (weft's record contract §9: their rows carry
	// the trace id, no span names them).
	// A call's span alone names a step, no run (obsdb.CallSpan).
	rs, err = d.reads.QueryContext(ctx, `SELECT trace_id, run_id FROM spans
		WHERE run_id <> '' AND trace_id IN `+in+`
		AND COALESCE(json_extract(attrs, '$."gen_ai.operation.name"'), '') <> 'execute_tool'
		AND COALESCE(json_extract(attrs, '$."weft.layer.kind"'), '') <> 'tool'
		UNION SELECT trace_id, run_id FROM runs WHERE derived = 1 AND trace_id IN `+in+`
		ORDER BY 1, 2`, append(append([]any{}, ids...), ids...)...)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var id, run string
		if err := rs.Scan(&id, &run); err != nil {
			return err
		}
		if r := byID[id]; r != nil {
			r.RunIDs = append(r.RunIDs, run)
		}
	}
	return rs.Err()
}

func (d *DB) querySpans(ctx context.Context, where string, arg any) ([]obsdb.Span, error) {
	return querySpansOn(ctx, d.reads, where, arg)
}

// spanQueryer is what querySpansOn reads through: the read pool, or the
// writer's transaction (Write re-derives a trace inside it).
type spanQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func querySpansOn(ctx context.Context, q spanQueryer, where string, arg any) ([]obsdb.Span, error) {
	rs, err := q.QueryContext(ctx, `SELECT `+spanColumns+` FROM spans WHERE `+where, arg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.Span
	err = scanSpans(rs, nil, func(s obsdb.Span) { out = append(out, s) })
	return out, err
}

// spanColumns is what scanSpans reads, in its order.
const spanColumns = `trace_id, span_id, parent_span_id, name, kind,
	start_ns, end_ns, status_code, status_message, service, attrs, resource, events`

// scanSpans reads rows of spanColumns, each followed by the extra
// destinations, and hands each span to row — the extra destinations
// hold that row's values while row runs.
func scanSpans(rs *sql.Rows, extra []any, row func(obsdb.Span)) error {
	for rs.Next() {
		var s obsdb.Span
		var attrs, resource, events string
		var start, end int64
		dest := append([]any{&s.TraceID, &s.SpanID, &s.ParentSpanID, &s.Name, &s.Kind,
			&start, &end, &s.StatusCode, &s.StatusMessage, &s.Service, &attrs, &resource, &events}, extra...)
		if err := rs.Scan(dest...); err != nil {
			return err
		}
		s.Start, s.End = timeOf(start), timeOf(end)
		if attrs != "" && attrs != "null" {
			if err := unmarshalAttrs([]byte(attrs), &s.Attrs); err != nil {
				return fmt.Errorf("sqlite: span %s attrs: %w", s.SpanID, err)
			}
		}
		if resource != "" && resource != "null" {
			if err := unmarshalAttrs([]byte(resource), &s.Resource); err != nil {
				return fmt.Errorf("sqlite: span %s resource: %w", s.SpanID, err)
			}
		}
		if events != "" && events != "[]" && events != "null" {
			if err := unmarshalAttrs([]byte(events), &s.Events); err != nil {
				return fmt.Errorf("sqlite: span %s events: %w", s.SpanID, err)
			}
		}
		row(s)
	}
	return rs.Err()
}

// timeOf reads a span or record *_ns column: 0 is the zero time Write
// stored for it (unixNS), anything else the instant.
func timeOf(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// unmarshalAttrs decodes a JSON column keeping integral numbers as
// int64, so a stored attribute map equals the OTLP-decoded one (plain
// json.Unmarshal would turn every number into float64).
func unmarshalAttrs(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	normalizeNumbers(v)
	return nil
}

func normalizeNumbers(v any) {
	switch x := v.(type) {
	case *map[string]any:
		for k, e := range *x {
			(*x)[k] = normalized(e)
		}
	case *[]obsdb.SpanEvent:
		for i := range *x {
			normalizeNumbers(&(*x)[i].Attrs)
		}
	}
}

func normalized(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalized(e)
		}
		return x
	case []any:
		for i := range x {
			x[i] = normalized(x[i])
		}
		return x
	}
	return v
}

func (d *DB) runExists(ctx context.Context, runID string) error {
	var one int
	err := d.reads.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE run_id = ?`, runID).Scan(&one)
	if err == sql.ErrNoRows {
		return fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	return err
}

// keysIn is cols — a namespace column, then a session id one — being one
// of keys, with its binds: a row value, so an index leading with the two
// serves it.
func keysIn(cols string, keys []obsdb.SessionKey) (string, []any) {
	args := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		args = append(args, k.Namespace, k.ID)
	}
	return "(" + cols + ") IN (VALUES (?, ?)" + strings.Repeat(", (?, ?)", len(keys)-1) + ")", args
}

func (d *DB) ResolvePublicID(ctx context.Context, publicID string) (key obsdb.SessionKey, err error) {
	if err := d.checkOpen(); err != nil {
		return key, err
	}
	if publicID == "" { // "" is no public id: the runs without one are nobody's
		return key, fmt.Errorf("%w: empty public id", obsdb.ErrNotFound)
	}
	defer d.closedErr(&err)
	err = d.reads.QueryRowContext(ctx,
		`SELECT namespace, session_id FROM runs WHERE public_id = ? AND public_id <> '' AND session_id <> '' ORDER BY turn DESC, started_ns DESC, run_id DESC LIMIT 1`,
		publicID).Scan(&key.Namespace, &key.ID)
	if err == sql.ErrNoRows { // a session whose every message was dropped has its events alone
		err = d.reads.QueryRowContext(ctx,
			`SELECT namespace, session_id FROM session_events WHERE public_id = ? ORDER BY time_ns DESC LIMIT 1`,
			publicID).Scan(&key.Namespace, &key.ID)
	}
	if err == sql.ErrNoRows {
		return key, fmt.Errorf("%w: public id %s", obsdb.ErrNotFound, publicID)
	}
	return key, err
}

// problemsOf folds runs.problems — a JSON array of obsdb.SpanProblems
// tokens — into the row's counters; a malformed value reads none.
func problemsOf(stored string) obsdb.Problems {
	var tokens []string
	if stored != "" {
		_ = json.Unmarshal([]byte(stored), &tokens)
	}
	return obsdb.CountProblems(tokens)
}

// prefixEnd is the least string greater than every string starting
// with p, byte for byte: p with its last byte below 0xFF incremented
// and the bytes after it dropped. ok is false when p is all 0xFF bytes
// (no such bound: the range is open above).
func prefixEnd(p string) (string, bool) {
	b := []byte(p)
	for len(b) > 0 {
		if i := len(b) - 1; b[i] < 0xFF {
			b[i]++
			return string(b), true
		}
		b = b[:len(b)-1]
	}
	return "", false
}
