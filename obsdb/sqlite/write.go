package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// Write stores one batch in a single transaction: spans and the
// event/messages records first (INSERT OR IGNORE on the transport
// idempotency keys), then one runs upsert per run the batch touched.
//
// The rules: deltas are counted, never inserted unless
// KeepDeltas; heartbeats are never inserted, they only move last_seen;
// counts increment only for rows actually inserted, so retries don't
// inflate them; any record or span — heartbeats and deltas included —
// sets last_seen to its max, started_ns to its min (a span's start, the
// earliest winning: run_start's time, or the invoke_agent span's just
// before it) and fills empty identity columns; run_finish sets the
// terminal fields; the invoke_agent span sets trace, finish, usage,
// steps, root_ended, weft_version (its attribute, else its resource's;
// the larger beside run_start's, ClickHouse's max) and, on error, failed
// and err; any weft span fills an empty manifest_hash. A run first seen
// through a later
// record (a reordered batch) gets a provisional started_ns, corrected
// when the earlier rows land. A stock GenAI span (no weft.run.id,
// obsdb.StockCandidate) re-derives its trace's derived runs
// (deriveStock, weft's record contract §9).
//
// After the commit, every frame the batch produced is published to the
// DB's hub before Write returns — an in-process subscriber sees a
// record within this call.
func (d *DB) Write(ctx context.Context, b obsdb.Batch) (err error) {
	if err := d.checkOpen(); err != nil {
		return err
	}
	defer d.closedErr(&err)
	b, _ = obsdb.Readable(b)
	if len(b.Spans) == 0 && len(b.Records) == 0 {
		return nil
	}
	runIDs := newRunUpdates()
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stats := &spanStatWriter{tx: tx}
	defer stats.close()
	var stockTraces []string
	seenTrace := map[string]bool{}
	for _, s := range b.Spans {
		w := obsdb.DeriveSpan(s)
		inserted, err := insertSpan(ctx, tx, s, w)
		if err != nil {
			return err
		}
		if inserted && w.RunID != "" {
			// The span_stats rollup row (0023), in the span's own
			// transaction: a derived index of what was just stored. A
			// failure rolls back to its savepoint and keeps the span —
			// the index is rebuildable, the batch is not (warned once).
			if err := stats.writeSaved(ctx, s); err != nil {
				return err
			}
		}
		if w.RunID != "" {
			u := runIDs.touch(w.RunID)
			u.applySpan(s, w)
			if !obsdb.CallSpan(s) {
				u.isRun = true
			}
		} else if obsdb.StockCandidate(s) && !seenTrace[s.TraceID] {
			seenTrace[s.TraceID] = true
			stockTraces = append(stockTraces, s.TraceID)
		}
	}
	marks := map[obsdb.RunPart]mark{}
	asked := map[turnRef]bool{}
	for _, r := range b.Records {
		w := obsdb.DeriveRecord(r)
		// OTLP spells "unknown" as a zero time and has the receiver use
		// the observed one (a log bridge that never set Time). The hub
		// frames below still carry the record as ingested.
		if r.Time.IsZero() {
			r.Time = r.Observed
		}
		if w.RunID == "" {
			if obsdb.IsSessionEventKind(w.Record) && w.SessionID != "" {
				// A thread record filed under no run (held at Close):
				// the session's, never an app log line — session_events
				// alone holds it.
				if err := insertSessionEvent(ctx, tx, r, w, asked); err != nil {
					return err
				}
				continue
			}
			if err := insertOtherLog(ctx, tx, r, w); err != nil {
				return err
			}
			continue
		}
		if obsdb.IsSessionEventKind(w.Record) {
			// thread's state log and its compaction marker (weft's record
			// contract §4): stored as plain records under the run, counted
			// under none, and indexed by session (session_events).
			// Never the run's own facts: the run row is not touched — its
			// last_seen does not move (a finished run stays as it ended,
			// Retain's clock does not restart), its meta takes none of the
			// record's pairs, and one landing after DeleteRun recreates no
			// row (ClickHouse's runs view skips them alike, 0023).
			if _, err := insertRecord(ctx, tx, r, w); err != nil {
				return err
			}
			if w.SessionID != "" {
				if err := insertSessionEvent(ctx, tx, r, w, asked); err != nil {
					return err
				}
			}
			continue
		}
		u := runIDs.touch(w.RunID)
		u.isRun = true
		u.applyIdentity(w, r)
		switch w.Record {
		case "event", "messages":
			inserted, err := insertRecord(ctx, tx, r, w)
			if err != nil {
				return err
			}
			if inserted {
				u.applyRecord(r, w)
			}
		case "delta":
			if d.keepDeltasOn() {
				if _, err := insertRecord(ctx, tx, r, w); err != nil {
					return err
				}
			}
			// Counted, never kept. The count is a high-water mark
			// over the delta counter — positions 0..max seen — so a
			// retried batch cannot inflate it, the same protection the
			// row counts get from INSERT OR IGNORE.
			u.applyRecord(r, w)
			hear(marks, r, w, w.Pos+1)
		case "request", "prompt", "tools":
			// weft's ADR 0028's kinds: stored under their own per-run index;
			// a request also feeds the run row (applyRequest).
			if _, err := insertRecord(ctx, tx, r, w); err != nil {
				return err
			}
			u.applyRecord(r, w)
		case obsdb.RecordRaw:
			// weft's ADR 0028 §12: stored under weft.raw.index, counted under
			// none; DB.Requests attaches it to its attempt.
			if _, err := insertRecord(ctx, tx, r, w); err != nil {
				return err
			}
		case "heartbeat":
			// Never a row: no position, so the (run, kind, pos) key
			// could not hold it anyway. It moves last_seen only, which
			// applyIdentity already did.
			hear(marks, r, w, 0)
		default:
			// A weft-adjacent kind this build does not know: stored as a
			// record under its own kind, counted under none.
			if _, err := insertRecord(ctx, tx, r, w); err != nil {
				return err
			}
		}
	}
	for p, m := range marks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_marks (run_id, trace_id, namespace, session_id, delta_count, last_seen_ns)
			VALUES (?,?,?,?,?,?) ON CONFLICT (project_id, env, tenant_id, run_id, trace_id, namespace, session_id) DO UPDATE SET
			delta_count = MAX(delta_count, excluded.delta_count), last_seen_ns = MAX(last_seen_ns, excluded.last_seen_ns)`,
			p.RunID, p.TraceID, p.Session.Namespace, p.Session.ID, m.deltas, m.seen); err != nil {
			return err
		}
	}
	for _, id := range runIDs.order {
		if err := upsertRun(ctx, tx, id, runIDs.upds[id]); err != nil {
			return err
		}
		if err := updateSearch(ctx, tx, id, runIDs.upds[id]); err != nil {
			return err
		}
	}
	derived, removed, err := deriveStock(ctx, tx, stockTraces)
	if err != nil {
		return err
	}
	for t := range asked {
		if err := markAsking(ctx, tx, t); err != nil {
			return err
		}
	}
	stats.close()
	if err := tx.Commit(); err != nil {
		return err
	}
	d.publish(b, runIDs, derived, removed)
	return nil
}

// mark is what one part of a run was heard to say without a row of its
// own (run_marks).
type mark struct{ deltas, seen int64 }

func hear(marks map[obsdb.RunPart]mark, r obsdb.Record, w obsdb.Weft, deltas int64) {
	p := obsdb.RunPart{RunID: w.RunID, TraceID: r.TraceID, Session: obsdb.SessionKey{Namespace: w.Namespace, ID: w.SessionID}}
	m := marks[p]
	marks[p] = mark{max(m.deltas, deltas), max(m.seen, unixNS(r.Time))}
}

// deriveStock re-derives the runs of every trace the batch brought a
// stock GenAI span of (weft's record contract §9): the trace's stored
// spans — this batch's included, read inside its transaction — through
// obsdb.DeriveStockRuns, each run's row written whole (upsertDerived)
// and its error indexed for search. Re-deriving the whole trace is
// what makes a run whose spans arrive over several batches converge: a
// later batch with more chat spans, or the root arriving after its
// children, rewrites the row from everything stored. It returns the
// derived run ids, for the hub.
func deriveStock(ctx context.Context, tx *sql.Tx, traces []string) (ids []string, removed []obsdb.RunRow, err error) {
	for _, trace := range traces {
		spans, err := querySpansOn(ctx, tx, `trace_id = ? ORDER BY start_ns, span_id`, trace)
		if err != nil {
			return nil, nil, err
		}
		runs := obsdb.DeriveStockRuns(spans)
		for _, r := range runs {
			if err := upsertDerived(ctx, tx, r.Row); err != nil {
				return nil, nil, err
			}
			if err := updateSearch(ctx, tx, r.Row.ID, &runUpdate{errText: r.Row.Err}); err != nil {
				return nil, nil, err
			}
			ids = append(ids, r.Row.ID)
		}
		// After the rows, against the same read (the write transaction's:
		// no other writer interleaves — SQLite holds one writer, and a
		// concurrent commit fails this one's upgrade rather than hiding
		// from it): the rows this derivation no longer makes go.
		gone, err := dropStaleDerived(ctx, tx, trace, runs)
		if err != nil {
			return nil, nil, err
		}
		removed = append(removed, gone...)
	}
	return ids, removed, nil
}

// dropStaleDerived deletes the trace's derived rows the latest
// derivation no longer makes (weft's record contract §9) and answers them as
// Removed rows (the live frame's): an agent without a conversation id
// stored before its enclosing agent arrived was a run of its own for a
// while and now folds into the enclosing run. Only the row and its
// search entries go — the spans stay, they are the enclosing run's.
func dropStaleDerived(ctx context.Context, tx *sql.Tx, trace string, runs []obsdb.StockRun) ([]obsdb.RunRow, error) {
	keep := make(map[string]bool, len(runs))
	for _, r := range runs {
		keep[r.Row.ID] = true
	}
	rs, err := tx.QueryContext(ctx, `SELECT run_id, agent, session_id FROM runs WHERE trace_id = ? AND derived = 1`, trace)
	if err != nil {
		return nil, err
	}
	var stale []any
	var gone []obsdb.RunRow
	for rs.Next() {
		var id, agent, session string
		if err := rs.Scan(&id, &agent, &session); err != nil {
			_ = rs.Close()
			return nil, err
		}
		if !keep[id] {
			stale = append(stale, id)
			gone = append(gone, obsdb.RunRow{ID: id, TraceID: trace, Agent: agent, SessionID: session, Derived: true, Removed: true})
		}
	}
	if err := rs.Close(); err != nil {
		return nil, err
	}
	if len(stale) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(stale)), ",")
	for _, q := range []string{
		`DELETE FROM runs_fts WHERE rowid IN (SELECT id FROM run_search WHERE run_id IN (` + ph + `))`,
		`DELETE FROM run_search WHERE run_id IN (` + ph + `)`,
		`DELETE FROM run_tools WHERE run_id IN (` + ph + `)`,
		`DELETE FROM runs WHERE run_id IN (` + ph + `)`,
	} {
		if _, err := tx.ExecContext(ctx, q, stale...); err != nil {
			return nil, err
		}
	}
	return gone, nil
}

// upsertDerived writes a derived run's row whole: every column
// DeriveStockRuns fills is replaced by the latest derivation (it reads
// the whole stored trace, so the latest is the most complete), and the
// columns it does not derive stay at their zero defaults.
func upsertDerived(ctx context.Context, tx *sql.Tx, r obsdb.RunRow) error {
	finished := sql.NullInt64{}
	if r.Finished != nil {
		finished = sql.NullInt64{Int64: unixNS(*r.Finished), Valid: true}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO runs
		(run_id, parent_run_id, parent_call_id, trace_id, agent, provider, model, service, session_id,
		 started_ns, finished_ns, last_seen_ns, finished_ok, failed, err, steps,
		 input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens, message_count, first_step, derived, root_ended)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,1,1)
		ON CONFLICT (project_id, env, tenant_id, run_id) DO UPDATE SET
		  parent_run_id = excluded.parent_run_id, parent_call_id = excluded.parent_call_id,
		  trace_id = excluded.trace_id, agent = excluded.agent, provider = excluded.provider,
		  model = excluded.model, service = excluded.service, session_id = excluded.session_id,
		  started_ns = excluded.started_ns, finished_ns = excluded.finished_ns,
		  last_seen_ns = excluded.last_seen_ns, finished_ok = excluded.finished_ok,
		  failed = excluded.failed, err = excluded.err, steps = excluded.steps,
		  input_tokens = excluded.input_tokens, output_tokens = excluded.output_tokens,
		  cached_input_tokens = excluded.cached_input_tokens,
		  cache_write_tokens = excluded.cache_write_tokens,
		  reasoning_tokens = excluded.reasoning_tokens, message_count = excluded.message_count,
		  derived = 1, root_ended = 1`,
		r.ID, r.ParentRunID, r.ParentCallID, r.TraceID, r.Agent, r.Provider, r.Model, r.Service, r.SessionID,
		unixNS(r.Started), finished, unixNS(r.LastSeen),
		boolInt(r.Status == obsdb.StatusSucceeded), boolInt(r.Status == obsdb.StatusFailed), r.Err, r.Steps,
		r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.CachedInputTokens,
		r.Usage.CacheWriteTokens, r.Usage.ReasoningTokens, r.MessageCount)
	return err
}

// publish sends the batch's frames to the hub before Write returns:
// every record as ingested (deltas included), the attempt spans
// (obsdb.AttemptFrame), the sessions it changed, then the run rows
// that did.
func (d *DB) publish(b obsdb.Batch, ru *runUpdates, derived []string, removed []obsdb.RunRow) {
	if d.hub == nil {
		return
	}
	ctx := context.Background()
	for _, r := range b.Records {
		d.hub.Publish(ctx, obsdb.RecordFrame(r))
	}
	for _, s := range b.Spans {
		if f, ok := obsdb.AttemptFrame(s); ok {
			d.hub.Publish(ctx, f)
		}
	}
	for _, f := range obsdb.SessionFrames(b) {
		d.hub.Publish(ctx, f)
	}
	ids := append(append([]string{}, ru.order...), derived...)
	// A resumer's batch changes its parked run's row too — its
	// resumed_by (read time, query.go) — so a live list relinks it;
	// a parked run not stored here publishes nothing.
	for _, id := range ru.order {
		if from := ru.upds[id].resumedFrom; from != "" && ru.upds[from] == nil && !slices.Contains(ids, from) {
			ids = append(ids, from)
		}
	}
	// Then their parents, at any depth: what they delegated has changed.
	told := map[string]bool{}
	for len(ids) > 0 {
		// One read for them all: what a row takes from its trace (the calls
		// of its step) is read once, not once per run of the batch.
		rows, _ := d.queryRunRows(ctx, `run_id IN (SELECT value FROM json_each(?))`, []any{jsonList(ids)}, time.Now())
		byID := make(map[string]obsdb.RunRow, len(rows))
		for _, row := range rows {
			byID[row.ID] = row
		}
		for _, id := range ids {
			told[id] = true
		}
		var parents []string
		for _, id := range ids {
			row, ok := byID[id]
			if !ok {
				continue
			}
			d.hub.Publish(ctx, obsdb.RunFrame(row))
			if p := row.ParentRunID; p != "" && !told[p] {
				told[p] = true
				parents = append(parents, p)
			}
		}
		ids = parents
	}
	// The derived rows the batch folded away (weft's record contract §9):
	// announced Removed, so an open list drops them.
	for _, row := range removed {
		d.hub.Publish(ctx, obsdb.RunFrame(row))
	}
}

func insertSpan(ctx context.Context, tx *sql.Tx, s obsdb.Span, w obsdb.Weft) (bool, error) {
	attrs, err := marshalColumn(s.Attrs)
	if err != nil {
		return false, err
	}
	resource, err := marshalColumn(s.Resource)
	if err != nil {
		return false, err
	}
	events := "[]"
	if len(s.Events) > 0 {
		b, err := marshalColumn(s.Events)
		if err != nil {
			return false, err
		}
		events = string(b)
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO spans
		(trace_id, span_id, parent_span_id, name, kind, start_ns, end_ns,
		 status_code, status_message, service, run_id, step, tool_seq, namespace, session_id, turn_key,
		 attrs, resource, events)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.TraceID, s.SpanID, s.ParentSpanID, s.Name, s.Kind,
		unixNS(s.Start), unixNS(s.End),
		s.StatusCode, s.StatusMessage, s.Service,
		w.RunID, w.Step, w.ToolSeq, w.Namespace, w.SessionID, w.TurnKey,
		string(attrs), string(resource), events)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func insertRecord(ctx context.Context, tx *sql.Tx, r obsdb.Record, w obsdb.Weft) (bool, error) {
	attrs, err := marshalColumn(r.Attrs)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO records
		(run_id, kind, pos, time_ns, trace_id, span_id, event_type, step, namespace, session_id, turn_key, body, attrs)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.RunID, w.Record, w.Pos, unixNS(r.Time), r.TraceID, r.SpanID,
		w.EventType, w.Step, w.Namespace, w.SessionID, w.TurnKey, r.Body, string(attrs))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// insertSessionEvent indexes a thread record or compaction marker by
// its session, idempotent on (session key, run, kind,
// pos) like the records table.
func insertSessionEvent(ctx context.Context, tx *sql.Tx, r obsdb.Record, w obsdb.Weft, asked map[turnRef]bool) error {
	name := obsdb.SessionEventName(w.Record, r.EventName, []byte(r.Body))
	if slices.Contains(turns.ApprovalKinds, obsdb.SessionEventKind(obsdb.SessionEvent{Kind: w.Record, Name: name})) {
		asked[turnRef{w.Session(), w.TurnKey}] = true
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO session_events
		(namespace, session_id, run_id, turn_key, turn, kind, pos, time_ns, event_name, public_id, content, body)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.Namespace, w.SessionID, w.RunID, w.TurnKey, w.Turn, w.Record, w.Pos, unixNS(r.Time),
		name, w.PublicID,
		attrString(r.Attrs, "weft.content"), r.Body)
	return err
}

// turnRef is a turn of a session.
type turnRef struct {
	session obsdb.SessionKey
	turn    string
}

// markAsking says on the turn's requests for approval until when one is
// open: what is open is then found without what was ever asked.
func markAsking(ctx context.Context, tx *sql.Tx, t turnRef) error {
	const of = `namespace = ? AND session_id = ? AND turn_key = ? AND `
	in, args := eventKindIn(turns.ApprovalKinds)
	key := []any{t.session.Namespace, t.session.ID, t.turn}
	events, err := querySessionEvents(ctx, tx, of+in, append(slices.Clone(key), args...)...)
	if err != nil {
		return err
	}
	until := turns.AskingUntil(t.session, events)
	in, args = eventKindIn(turns.ApprovalKinds[:1])
	_, err = tx.ExecContext(ctx, `UPDATE session_events SET asking_until = ? WHERE `+of+in+` AND asking_until <> ?`,
		slices.Concat([]any{until}, key, args, []any{until})...)
	return err
}

func insertOtherLog(ctx context.Context, tx *sql.Tx, r obsdb.Record, w obsdb.Weft) error {
	attrs, err := marshalColumn(r.Attrs)
	if err != nil {
		return err
	}
	resource, err := marshalColumn(r.Resource)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO other_logs
		(time_ns, trace_id, span_id, severity, event_name, body, service, attrs, resource, namespace, session_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		unixNS(r.Time), r.TraceID, r.SpanID, r.Severity, r.EventName,
		r.Body, r.Service, string(attrs), string(resource), w.Namespace, w.SessionID)
	return err
}

// unixNS is a time as the *_ns columns hold it. The zero time — OTLP's
// "unknown" — is stored as 0: it is outside UnixNano's range, and the
// undefined result read back as a date in 1754.
func unixNS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// marshalColumn encodes an attrs, resource or events column. JSON has
// no spelling for NaN or an infinite double, yet both are legal OTLP
// attribute values — and one of them must not fail the batch it rides
// in (every other span and record lost, the exporter retrying a batch
// that can never succeed). They are stored under the names the
// protobuf JSON mapping gives them.
func marshalColumn(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	var unsupported *json.UnsupportedValueError
	if errors.As(err, &unsupported) {
		return json.Marshal(finite(v))
	}
	return b, err
}

// finite returns v with every non-finite double replaced by its name;
// the attribute value shapes of the model, copied, never
// modified in place — the batch is the caller's.
func finite(v any) any {
	switch x := v.(type) {
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = finite(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = finite(e)
		}
		return out
	case []obsdb.SpanEvent:
		out := make([]obsdb.SpanEvent, len(x))
		for i, e := range x {
			out[i] = e
			if e.Attrs != nil {
				out[i].Attrs, _ = finite(e.Attrs).(map[string]any)
			}
		}
		return out
	}
	return v
}

// runUpdates accumulates the runs a batch touched, in touch order.
type runUpdates struct {
	upds  map[string]*runUpdate
	order []string
}

func newRunUpdates() *runUpdates {
	return &runUpdates{upds: map[string]*runUpdate{}}
}

func (ru *runUpdates) touch(runID string) *runUpdate {
	if u, ok := ru.upds[runID]; ok {
		return u
	}
	u := &runUpdate{firstStep: -1}
	ru.upds[runID] = u
	ru.order = append(ru.order, runID)
	return u
}

// runUpdate is what one batch learned about one run. Zero-value fields
// mean "not learned this batch"; the upsert merges them into the row
// with fill-if-empty for identity, min for started, max for last-seen
// and finished.
type runUpdate struct {
	// isRun: something of a run itself arrived. Call spans alone
	// (obsdb.CallSpan) name a step, not a run: no row is made of them.
	isRun        bool
	lastSeen     int64
	earliest     int64 // the earliest time seen, 0 for none
	finished     int64
	setFinished  bool
	finishedOK   bool
	rootEnded    bool // the invoke_agent span arrived (runs.root_ended)
	failed       bool
	errText      string
	traceID      string
	parentRunID  string
	parentCallID string
	agent        string
	provider     string
	model        string
	manifestHash string
	weftVersion  string
	service      string
	namespace    string // of sessionID
	sessionID    string
	publicID     string
	turn         int
	setTurn      bool
	firstStep    int // the lowest step index seen, -1 for none
	forkedFrom   string
	resumedFrom  string // weft.resumed_from (weft's record contract §6)
	callerRunID  string // weft.caller.run.id (weft's record contract §2)
	callerCallID string // weft.caller.call.id
	meta         map[string]string
	usage        core.Usage
	// usage, steps and pending are the larger of what the root span and
	// run_finish say.
	steps, pending int
	stepEnd        int // the index after the last step that ended
	stepBegun      int // and after the last one that was begun
	stopReason     string
	// stoppedBy and cancelCause (weft's record contract §6): what ended the run,
	// from the invoke_agent span or run_finish — the larger when they
	// differ, ClickHouse's max, so both backends agree.
	stoppedBy   string
	cancelCause string
	// eventsEmitted / messagesEmitted (weft's record contract §6): the root
	// span's weft.run.events / weft.run.messages, merged by max like
	// ClickHouse's SimpleAggregateFunction(max).
	eventsEmitted   int64
	messagesEmitted int64
	// errorType (weft's record contract §6): the root's error.type as the row
	// reads it (obsdb.RunErrorType), the larger when they differ;
	// problems the batch's problem tokens (obsdb.SpanProblems), merged
	// into runs.problems as a set.
	errorType string
	problems  []string
	// calledSubagent: a call span of the run is a Subagent's (weft.tool.origin).
	calledSubagent bool
	eventCount     int64
	deltaCount     int64
	messageCount   int64
	// weft's ADR 0028 §10: instructions_hash (run_start or the invoke_agent
	// span), catalog_hash (request index 0) and request_count (the
	// request high-water mark).
	instructionsHash string
	catalogHash      string
	requestCount     int64
	// srch is what the batch taught the run's search fields
	// (search.go); nil when nothing.
	srch *runSearch
}

// seeInstructions keeps the larger weft.instructions.hash seen — run_start's
// or the invoke_agent span's — which is ClickHouse's max() over the two
// run views, so both backends store the same value when they disagree.
func (u *runUpdate) seeInstructions(attrs map[string]any) {
	if v, ok := attrs["weft.instructions.hash"].(string); ok && v > u.instructionsHash {
		u.instructionsHash = v
	}
}

// applyRequest folds a request record into the run row: the
// high-water mark max(weft.request.index) + 1 — retry-proof, like the
// delta count, and what ClickHouse's run view computes — and request
// index 0's weft.catalog.hash. Applied whether or not the row was new:
// a duplicate changes neither.
func (u *runUpdate) applyRequest(r obsdb.Record, w obsdb.Weft) {
	if _, ok := r.Attrs["weft.request.index"]; !ok {
		return // Pos -1: a malformed producer's record counts nothing
	}
	if hw := w.Pos + 1; hw > u.requestCount {
		u.requestCount = hw
	}
	u.stepBegun = max(u.stepBegun, w.Step+1)
	if w.Pos == 0 {
		if v, ok := r.Attrs["weft.catalog.hash"].(string); ok && v != "" {
			u.catalogHash = v
		}
	}
}

func (u *runUpdate) count(kind string, n int64) {
	switch kind {
	case "event":
		u.eventCount += n
	case "delta":
		u.deltaCount += n
	case "messages":
		u.messageCount += n
	}
}

// applyRecord folds one record of the run into the update, beside its
// identity (applyIdentity): what its kind says of the run row and of the
// search fields. An event or messages record counts, so it is applied
// once, when it is stored; the other kinds may be applied again.
func (u *runUpdate) applyRecord(r obsdb.Record, w obsdb.Weft) {
	switch w.Record {
	case "event", "messages":
		// A compaction view (weft's ADR 0028 §8) is stored but never counted:
		// the run's messages count is its growth records — and a
		// messages record without its index (Pos -1, a malformed
		// producer's) is neither, on either backend.
		if w.Reason == "" && (w.Record != "messages" || w.Pos >= 0) {
			u.count(w.Record, 1)
			u.applyDurable(r, w)
			u.seeSearch(r, w)
		}
	case "delta":
		u.markDelta(w.Pos)
	case "request":
		u.applyRequest(r, w)
	}
}

// markDelta raises the delta high-water mark: the count is one past the
// highest delta position seen, retry-proof.
func (u *runUpdate) markDelta(pos int64) {
	if hw := pos + 1; hw > u.deltaCount {
		u.deltaCount = hw
	}
}

// applySpan folds a weft span into the update: every span moves
// last-seen and fills identity; the invoke_agent span additionally
// sets trace, finish, usage, steps, pending, stop reason and, on error,
// failed and err.
func (u *runUpdate) applySpan(s obsdb.Span, w obsdb.Weft) {
	u.applyIdentity(w, obsdb.Record{})
	u.stepBegun = max(u.stepBegun, w.Step+1)
	u.seeStart(s.Start)
	u.seeTime(s.End)
	for k, v := range obsdb.MetaOf(s.Attrs) {
		u.mergeMeta(k, v)
	}
	// The identity a span carries beside the records' (weft's record contract
	// §6): the manifest hash from its attributes — so a run whose records were
	// lost, or never emitted, still names it. Fill-if-empty like every
	// identity column: a record's value, equal by construction, is as
	// good.
	if v := attrString(s.Attrs, "weft.manifest.hash"); v != "" && u.manifestHash == "" {
		u.manifestHash = v
	}
	u.problems = append(u.problems, obsdb.SpanProblems(s)...)
	u.calledSubagent = u.calledSubagent || attrString(s.Attrs, "weft.tool.origin") == "subagent"
	if !isInvokeAgent(s) {
		return
	}
	// The version from the root span alone (weft's record contract §6's precedence):
	// its weft.version attribute, else its resource's (otel.Install
	// stamps it there) — never another span's resource. Beside the
	// run_start record's value the larger string is kept, ClickHouse's
	// max(String) over the same two values, so both backends agree
	// whatever arrives first (equal by construction: one literal,
	// TestWeftVersionMatchesRoot).
	if v := attrString(s.Attrs, "weft.version"); v != "" {
		u.weftVersion = maxString(u.weftVersion, v)
	} else if v := attrString(s.Resource, "weft.version"); v != "" {
		u.weftVersion = maxString(u.weftVersion, v)
	}
	// The root is exported only once it ended: the run is over, whatever
	// records are missing (DeriveStatus's ended; an Error status is failed).
	u.rootEnded = true
	if s.TraceID != "" {
		u.traceID = s.TraceID
	}
	if s.Service != "" {
		u.service = s.Service
	}
	u.setFinishedAt(s.End)
	u.usage = maxUsage(u.usage, core.Usage{
		InputTokens:       attrInt64(s.Attrs, "gen_ai.usage.input_tokens"),
		OutputTokens:      attrInt64(s.Attrs, "gen_ai.usage.output_tokens"),
		CachedInputTokens: attrInt64(s.Attrs, "gen_ai.usage.cache_read.input_tokens"),
		CacheWriteTokens:  attrInt64(s.Attrs, "gen_ai.usage.cache_creation.input_tokens"),
		ReasoningTokens:   attrInt64(s.Attrs, "gen_ai.usage.reasoning.output_tokens"),
	})
	u.steps = max(u.steps, int(attrInt64(s.Attrs, "weft.run.steps")))
	u.pending = max(u.pending, int(attrInt64(s.Attrs, "weft.run.pending")))
	if v, ok := s.Attrs["weft.run.stop_reason"].(string); ok {
		u.stopReason = v
	}
	u.stoppedBy = maxString(u.stoppedBy, attrString(s.Attrs, "weft.run.stopped_by"))
	u.cancelCause = maxString(u.cancelCause, attrString(s.Attrs, "weft.cancel.cause"))
	u.eventsEmitted = max(u.eventsEmitted, attrInt64(s.Attrs, "weft.run.events"))
	u.messagesEmitted = max(u.messagesEmitted, attrInt64(s.Attrs, "weft.run.messages"))
	if s.StatusCode == 2 { // error
		u.failed = true
		if s.StatusMessage != "" {
			u.errText = s.StatusMessage
		}
	}
	u.errorType = maxString(u.errorType, obsdb.RunErrorType(attrString(s.Attrs, "error.type")))
	u.seeInstructions(s.Attrs)
	if p, ok := s.Attrs["gen_ai.provider.name"].(string); ok && p != "" {
		u.provider = p
	}
	if m, ok := s.Attrs["gen_ai.request.model"].(string); ok && m != "" {
		u.model = m
	}
}

// applyIdentity fills the identity columns from a derived Weft (empty
// values mean absent and fill nothing) and moves last-seen for records.
func (u *runUpdate) applyIdentity(w obsdb.Weft, r obsdb.Record) {
	if w.ParentRunID != "" {
		u.parentRunID = w.ParentRunID
	}
	if w.ParentCallID != "" {
		u.parentCallID = w.ParentCallID
	}
	if w.Agent != "" {
		u.agent = w.Agent
	}
	if w.SessionID != "" {
		u.namespace, u.sessionID = w.Namespace, w.SessionID
	}
	if w.PublicID != "" {
		u.publicID = w.PublicID
	}
	if w.Turn != 0 {
		u.turn, u.setTurn = w.Turn, true
	}
	u.firstStep = minStep(u.firstStep, w.Step)
	if w.ForkedFrom != "" {
		u.forkedFrom = w.ForkedFrom
	}
	if w.ResumedFrom != "" {
		u.resumedFrom = w.ResumedFrom
	}
	if w.CallerRunID != "" {
		u.callerRunID = w.CallerRunID
	}
	if w.CallerCallID != "" {
		u.callerCallID = w.CallerCallID
	}
	if r.Attrs != nil {
		if v, ok := r.Attrs["weft.manifest.hash"].(string); ok && v != "" {
			u.manifestHash = v
		}
		if v, ok := r.Attrs["weft.version"].(string); ok && v != "" {
			u.weftVersion = maxString(u.weftVersion, v)
		}
	}
	if r.TraceID != "" {
		u.traceID = r.TraceID
	}
	if r.Service != "" {
		u.service = r.Service
	}
	for k, v := range obsdb.MetaOf(r.Attrs) {
		u.mergeMeta(k, v)
	}
	if !r.Time.IsZero() {
		u.seeTime(r.Time)
	}
}

// mergeMeta adds one pair: of a key two rows carry with different values
// the greater is kept, whatever came first (ClickHouse's maxMap).
func (u *runUpdate) mergeMeta(k, v string) {
	if u.meta == nil {
		u.meta = map[string]string{}
	}
	u.meta[k] = max(u.meta[k], v)
}

// seeTime folds one record or span time into the update: last-seen is
// the latest time seen, the start the earliest — of anything, heartbeats,
// deltas and spans included, which is the ClickHouse views' min/max
// rule, so both backends date a run alike whatever reached them first.
// The zero time is "unknown" and moves neither.
func (u *runUpdate) seeTime(t time.Time) {
	ns := unixNS(t)
	if ns == 0 {
		return
	}
	if ns > u.lastSeen {
		u.lastSeen = ns
	}
	u.seeStart(t)
}

// seeStart lowers the start alone: a span's start time, whose end is
// its last-seen.
func (u *runUpdate) seeStart(t time.Time) {
	if ns := unixNS(t); ns != 0 && (u.earliest == 0 || ns < u.earliest) {
		u.earliest = ns
	}
}

func (u *runUpdate) setFinishedAt(t time.Time) {
	if t.IsZero() {
		return // an unknown time finishes nothing
	}
	ns := t.UnixNano()
	if !u.setFinished || ns > u.finished {
		u.finished, u.setFinished = ns, true
	}
}

// applyDurable handles a newly inserted event or messages record: the
// two records that carry run-level meaning are run_start (the start
// time, the earliest winning, plus provider/model from the body) and
// run_finish (the terminal fields from the body).
func (u *runUpdate) applyDurable(r obsdb.Record, w obsdb.Weft) {
	if w.EventType == "step_start" || w.EventType == "step_finish" || w.Record == "messages" && !w.Input {
		u.stepBegun = max(u.stepBegun, w.Step+1)
	}
	switch w.EventType {
	case "run_start":
		u.seeInstructions(r.Attrs)
		var body struct {
			Model struct {
				Provider string `json:"provider"`
				Name     string `json:"name"`
			} `json:"model"`
		}
		if err := json.Unmarshal([]byte(r.Body), &body); err == nil {
			if body.Model.Provider != "" {
				u.provider = body.Model.Provider
			}
			if body.Model.Name != "" {
				u.model = body.Model.Name
			}
		}
	case "step_finish":
		u.stepEnd = max(u.stepEnd, w.Step+1)
	case "run_finish":
		u.finishedOK = true
		u.setFinishedAt(r.Time)
		var body struct {
			Usage     core.Usage `json:"usage"`
			Steps     int        `json:"steps"`
			Approvals []struct{} `json:"tool_approvals"`
			StoppedBy string     `json:"stopped_by"`
		}
		if err := json.Unmarshal([]byte(r.Body), &body); err == nil {
			u.usage = maxUsage(u.usage, body.Usage)
			u.steps = max(u.steps, body.Steps)
			u.pending = max(u.pending, len(body.Approvals))
			u.stoppedBy = maxString(u.stoppedBy, body.StoppedBy)
		}
	}
}

// maxString is the larger of a and b: the stopped_by / cancel_cause
// merge, ClickHouse's max over the same values ("" loses to any).
func maxString(a, b string) string {
	if b > a {
		return b
	}
	return a
}

// minStep is the lower of two step indices, -1 being none.
func minStep(a, b int) int {
	if a < 0 || b >= 0 && b < a {
		return b
	}
	return a
}

// attrString is m[k] when it is a non-empty string, else "".
func attrString(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

// attrInt64 is a count of a root span: 0 when absent.
func attrInt64(m map[string]any, k string) int64 {
	switch v := m[k].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case string: // a decimal string is an int too (weft's record contract §1)
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	return 0
}

// maxUsage is the larger of a and b, count by count: the root span and
// run_finish name one usage, and a body without one takes nothing away
// (ClickHouse's max).
func maxUsage(a, b core.Usage) core.Usage {
	return core.Usage{
		InputTokens:       max(a.InputTokens, b.InputTokens),
		OutputTokens:      max(a.OutputTokens, b.OutputTokens),
		CachedInputTokens: max(a.CachedInputTokens, b.CachedInputTokens),
		CacheWriteTokens:  max(a.CacheWriteTokens, b.CacheWriteTokens),
		ReasoningTokens:   max(a.ReasoningTokens, b.ReasoningTokens),
	}
}

// isInvokeAgent reports whether a span is a run's invoke_agent span —
// by its semconv operation attribute when present (the core sets it),
// by name prefix otherwise (an imported span from a pipeline that
// dropped the attribute).
func isInvokeAgent(s obsdb.Span) bool {
	if v, ok := s.Attrs["gen_ai.operation.name"].(string); ok {
		return v == "invoke_agent"
	}
	return len(s.Name) >= len("invoke_agent") && s.Name[:len("invoke_agent")] == "invoke_agent"
}

// upsertRun merges one runUpdate into the runs row: INSERT on first
// sight, UPDATE after. Identity fills only empty columns (only one
// non-empty value exists per run); started takes the minimum;
// last_seen and finished take the maximum; the terminal flags are
// sticky.
func upsertRun(ctx context.Context, tx *sql.Tx, runID string, u *runUpdate) error {
	var ex struct {
		started, lastSeen, finished sql.NullInt64
		finishedOK, failed          bool
		rootEnded                   bool
		parentRun, parentC, traceID string
		agent, provider, model      string
		manifest, version, service  string
		namespace                   string
		sessionID, publicID         string
		turn                        int
		forked, meta                string
		resumedFrom                 string
		callerRun, callerC          string
		err, stopReason             string
		stoppedBy, cancelCause      string
		errorType, problems         string
		firstStep, steps, pending   int
		stepEnd, stepBegun          int
		inTok, outTok               int64
		cachedTok, cacheWrite       int64
		reasoningTok                int64
	}
	err := tx.QueryRowContext(ctx, `SELECT started_ns, last_seen_ns, finished_ns, finished_ok, failed, root_ended,
		parent_run_id, parent_call_id, trace_id, agent, provider, model, manifest_hash, weft_version,
		service, namespace, session_id, public_id, turn, forked_from, resumed_from, caller_run_id, caller_call_id, meta, err,
		first_step, steps, step_end, step_begun, pending, stop_reason, stopped_by, cancel_cause, error_type, problems,
		input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens
		FROM runs WHERE run_id = ?`, runID).
		Scan(&ex.started, &ex.lastSeen, &ex.finished, &ex.finishedOK, &ex.failed, &ex.rootEnded,
			&ex.parentRun, &ex.parentC, &ex.traceID, &ex.agent, &ex.provider, &ex.model,
			&ex.manifest, &ex.version, &ex.service, &ex.namespace, &ex.sessionID, &ex.publicID, &ex.turn,
			&ex.forked, &ex.resumedFrom, &ex.callerRun, &ex.callerC, &ex.meta, &ex.err,
			&ex.firstStep, &ex.steps, &ex.stepEnd, &ex.stepBegun, &ex.pending, &ex.stopReason, &ex.stoppedBy, &ex.cancelCause,
			&ex.errorType, &ex.problems,
			&ex.inTok, &ex.outTok, &ex.cachedTok, &ex.cacheWrite, &ex.reasoningTok)
	switch {
	case err == sql.ErrNoRows:
		if !u.isRun {
			return nil
		}
		// The call spans that came before the run: their times, problems
		// and pairs are its as if they had come after.
		calls, err := querySpansOn(ctx, tx, runSpansWhere, runID)
		if err != nil {
			return err
		}
		for _, s := range calls {
			if obsdb.CallSpan(s) {
				u.applySpan(s, obsdb.DeriveSpan(s))
			}
		}
		// The earliest time seen; a reordered batch's provisional start
		// is corrected by the min below when earlier records land.
		started := u.earliest
		lastSeen := maxNS(u.lastSeen, started)
		meta := "{}"
		if len(u.meta) > 0 {
			if b, err := json.Marshal(u.meta); err == nil {
				meta = string(b)
			}
		}
		finished := sql.NullInt64{}
		if u.setFinished {
			finished = sql.NullInt64{Int64: u.finished, Valid: true}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runs
			(run_id, parent_run_id, parent_call_id, trace_id, agent, provider, model,
			 manifest_hash, weft_version, service, namespace, session_id, public_id, turn,
			 forked_from, resumed_from, caller_run_id, caller_call_id, meta,
			 started_ns, finished_ns, last_seen_ns, finished_ok, failed, root_ended, err,
			 first_step, steps, step_end, step_begun, pending, stop_reason, stopped_by, cancel_cause,
			 input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens,
			 event_count, delta_count, message_count,
			 instructions_hash, catalog_hash, request_count, events_emitted, messages_emitted,
			 error_type, problems, called_subagent)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			runID, u.parentRunID, u.parentCallID, u.traceID, u.agent, u.provider, u.model,
			u.manifestHash, u.weftVersion, u.service, u.namespace, u.sessionID, u.publicID, u.turn,
			u.forkedFrom, u.resumedFrom, u.callerRunID, u.callerCallID, meta,
			started, finished, lastSeen, boolInt(u.finishedOK), boolInt(u.failed), boolInt(u.rootEnded), u.errText,
			u.firstStep, turns.CountSteps(u.steps, u.stepEnd, u.firstStep), u.stepEnd, u.stepBegun, u.pending, u.stopReason, u.stoppedBy, u.cancelCause,
			u.usage.InputTokens, u.usage.OutputTokens, u.usage.CachedInputTokens,
			u.usage.CacheWriteTokens, u.usage.ReasoningTokens,
			u.eventCount, u.deltaCount, u.messageCount,
			u.instructionsHash, u.catalogHash, u.requestCount, u.eventsEmitted, u.messagesEmitted,
			u.errorType, mergeProblems("", u.problems), boolInt(u.calledSubagent))
		return err
	case err != nil:
		return err
	}

	sess := obsdb.SessionKey{Namespace: ex.namespace, ID: ex.sessionID}
	if sess.IsZero() {
		sess = obsdb.SessionKey{Namespace: u.namespace, ID: u.sessionID}
	}
	// UPDATE: merge the update into what the row holds.
	started := ex.started.Int64
	if u.earliest != 0 && (started == 0 || u.earliest < started) {
		started = u.earliest // 0 was "no time seen yet", never an instant
	}
	lastSeen := maxNS(u.lastSeen, ex.lastSeen.Int64)
	finished := ex.finished
	if u.setFinished && (!finished.Valid || u.finished > finished.Int64) {
		finished = sql.NullInt64{Int64: u.finished, Valid: true}
	}
	finishedOK := ex.finishedOK || u.finishedOK
	failed := ex.failed || u.failed
	rootEnded := ex.rootEnded || u.rootEnded
	usage := maxUsage(u.usage, core.Usage{
		InputTokens: ex.inTok, OutputTokens: ex.outTok,
		CachedInputTokens: ex.cachedTok, CacheWriteTokens: ex.cacheWrite,
		ReasoningTokens: ex.reasoningTok,
	})
	firstStep, stepEnd := minStep(ex.firstStep, u.firstStep), max(ex.stepEnd, u.stepEnd)
	steps, pending, stopReason := turns.CountSteps(max(ex.steps, u.steps), stepEnd, firstStep), max(ex.pending, u.pending), ex.stopReason
	if u.stopReason != "" {
		stopReason = u.stopReason
	}
	_, err = tx.ExecContext(ctx, `UPDATE runs SET
		parent_run_id = ?, parent_call_id = ?, trace_id = ?, agent = ?, provider = ?, model = ?,
		manifest_hash = ?, weft_version = ?, service = ?, namespace = ?, session_id = ?, public_id = ?, turn = ?,
		forked_from = ?, resumed_from = ?,
		caller_run_id = ?, caller_call_id = ?, meta = ?,
		started_ns = ?, finished_ns = ?, last_seen_ns = ?, finished_ok = ?, failed = ?, root_ended = ?, err = ?,
		first_step = ?, steps = ?, step_end = ?, step_begun = ?, pending = ?, stop_reason = ?, stopped_by = ?, cancel_cause = ?,
		input_tokens = ?, output_tokens = ?, cached_input_tokens = ?, cache_write_tokens = ?, reasoning_tokens = ?,
		event_count = event_count + ?, delta_count = MAX(delta_count, ?), message_count = message_count + ?,
		instructions_hash = MAX(instructions_hash, ?),
		catalog_hash = CASE WHEN catalog_hash = '' THEN ? ELSE catalog_hash END,
		request_count = MAX(request_count, ?),
		events_emitted = MAX(events_emitted, ?), messages_emitted = MAX(messages_emitted, ?),
		error_type = ?, problems = ?, called_subagent = MAX(called_subagent, ?)
		WHERE run_id = ?`,
		coalesce(ex.parentRun, u.parentRunID), coalesce(ex.parentC, u.parentCallID),
		coalesce(ex.traceID, u.traceID), coalesce(ex.agent, u.agent),
		coalesce(ex.provider, u.provider), coalesce(ex.model, u.model),
		coalesce(ex.manifest, u.manifestHash), maxString(ex.version, u.weftVersion),
		coalesce(ex.service, u.service), sess.Namespace, sess.ID,
		coalesce(ex.publicID, u.publicID), turnOr(ex.turn, u.turn, u.setTurn),
		coalesce(ex.forked, u.forkedFrom),
		maxString(ex.resumedFrom, u.resumedFrom),
		coalesce(ex.callerRun, u.callerRunID), coalesce(ex.callerC, u.callerCallID),
		mergeMetaJSON(ex.meta, u.meta),
		started, finished, lastSeen, boolInt(finishedOK), boolInt(failed), boolInt(rootEnded), coalesce(ex.err, u.errText),
		firstStep, steps, stepEnd, max(ex.stepBegun, u.stepBegun), pending, stopReason, maxString(ex.stoppedBy, u.stoppedBy), maxString(ex.cancelCause, u.cancelCause),
		usage.InputTokens, usage.OutputTokens, usage.CachedInputTokens,
		usage.CacheWriteTokens, usage.ReasoningTokens,
		u.eventCount, u.deltaCount, u.messageCount,
		u.instructionsHash, u.catalogHash, u.requestCount,
		u.eventsEmitted, u.messagesEmitted,
		maxString(ex.errorType, u.errorType), mergeProblems(ex.problems, u.problems), boolInt(u.calledSubagent),
		runID)
	return err
}

// mergeProblems is runs.problems after a batch (weft's record contract §6): the
// stored JSON array's tokens and the batch's, as one sorted set — so a
// span stored twice, or a retried batch, adds nothing. A malformed
// stored value is replaced by the batch's set.
func mergeProblems(stored string, add []string) string {
	var set []string
	if stored != "" {
		_ = json.Unmarshal([]byte(stored), &set)
	}
	if len(add) == 0 && stored != "" && set != nil {
		return stored
	}
	set = append(set, add...)
	slices.Sort(set)
	set = slices.Compact(set)
	if set == nil {
		set = []string{}
	}
	b, _ := json.Marshal(set)
	return string(b)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func maxNS(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func coalesce(existing, update string) string {
	if existing != "" {
		return existing
	}
	return update
}

func turnOr(existing, update int, set bool) int {
	if set {
		return update
	}
	return existing
}

func mergeMetaJSON(existing string, add map[string]string) string {
	if len(add) == 0 {
		return existing
	}
	m := map[string]string{}
	if existing != "" && existing != "{}" {
		_ = json.Unmarshal([]byte(existing), &m)
	}
	for k, v := range add {
		m[k] = max(m[k], v)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return existing
	}
	return string(b)
}
