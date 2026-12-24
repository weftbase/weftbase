package clickhouse

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/caps"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// The read side. Status is derived on read through obsdb.DeriveStatus —
// never stored — and every SQL condition that filters by status says
// the same thing the derivation does (statusCase). Lists read through
// GROUP BY RunId over weft_runs' aggregates; single-run pages
// read FINAL, which is exact for ReplacingMergeTree duplicates and for
// unmerged AggregatingMergeTree parts alike.

// runColumns is weft_runs' column list, the names a run row is read by
// (a FINAL read selects runFinalColumns).
const runColumns = `RunId, ParentRunID, ParentCallID, TraceID, Agent, Provider, Model,
	ManifestHash, WeftVersion, Service, Namespace, SessionID, PublicID, Turn,
	ForkedFrom, Meta, Started, Finished, LastSeen, FinishedOK,
	Failed, Err, FirstStep, Steps, StepBegun, Pending, StopReason, InputTokens, OutputTokens,
	CachedInputTokens, CacheWriteTokens, ReasoningTokens, DeltaCount,
	InstructionsHash, CatalogHash, RequestCount, Derived, RootEnded,
	StoppedBy, CancelCause, EventsEmitted, MessagesEmitted, ErrorType, Problems,
	ResumedFrom, CallerRunID, CallerCallID, DerivedMessages, CalledSubagent`

// runFinalColumns is runColumns as a FINAL read selects them: Meta
// read from the row's MetaKV (rowMetaJSON) — the union FINAL's merge
// keeps — never the Meta column, one row's map (migration 0034) — and
// Steps as runSteps has them.
var runFinalColumns = strings.NewReplacer("ForkedFrom, Meta,", "ForkedFrom, "+rowMetaJSON("")+" AS Meta,", "FirstStep, Steps,", "FirstStep, "+finalSteps+",").Replace(runColumns)

// A run's metadata (migration 0034): the union of its rows' pairs,
// MetaKV under maxMap — on a key two rows carry with different values
// the greater value (SQLite: the later write). metaUnionMap is the
// collapse's map (GROUP BY RunId), metaUnion its JSON — what Meta
// held before, one row's map, which a merge made the run's for good.
// Never alias anything MetaKV: ClickHouse aliases are query-global, and
// the column is what every read here aggregates.
const (
	metaUnionMap = "CAST(maxMap(MetaKV), 'Map(String, String)')"
	metaUnion    = "toJSONString(" + metaUnionMap + ")"
)

// rowMetaMap is one weft_runs row's metadata as a map — its MetaKV,
// the union of the rows a merge folded into it; alias is the table's
// ("t.", or "" for none). rowMetaJSON is its JSON, the expression
// idx_meta_kv indexes (metaNarrow's LIKE asks it); rowMetaCond its
// exact match of one pair, three binds (key, key, value).
func rowMetaMap(alias string) string { return "CAST(" + alias + "MetaKV, 'Map(String, String)')" }

func rowMetaJSON(alias string) string { return "toJSONString(" + rowMetaMap(alias) + ")" }

func rowMetaCond(alias string) string {
	m := rowMetaMap(alias)
	return "mapContains(" + m + ", ?) AND " + m + "[?] = ?"
}

// runAggregates is the same list as a GROUP BY RunId select: max for
// identity strings, flags, usage and last-seen; min for started; the
// metadata's union (metaUnion) — the same aggregates the
// AggregatingMergeTree columns carry.
const runAggregates = `RunId, max(ParentRunID) AS ParentRunID, max(ParentCallID) AS ParentCallID,
	max(TraceID) AS TraceID, max(Agent) AS Agent, max(Provider) AS Provider, max(Model) AS Model,
	max(ManifestHash) AS ManifestHash, max(WeftVersion) AS WeftVersion, max(Service) AS Service,
	max(Namespace) AS Namespace, max(SessionID) AS SessionID, max(PublicID) AS PublicID, max(Turn) AS Turn,
	max(ForkedFrom) AS ForkedFrom,
	` + metaUnion + ` AS Meta, min(Started) AS Started, max(Finished) AS Finished, max(LastSeen) AS LastSeen,
	max(FinishedOK) AS FinishedOK, max(Failed) AS Failed, max(Err) AS Err,
	min(FirstStep) AS FirstStep, ` + runSteps + ` AS Steps, max(StepBegun) AS StepBegun, max(Pending) AS Pending, max(StopReason) AS StopReason,
	max(InputTokens) AS InputTokens, max(OutputTokens) AS OutputTokens,
	max(CachedInputTokens) AS CachedInputTokens, max(CacheWriteTokens) AS CacheWriteTokens,
	max(ReasoningTokens) AS ReasoningTokens, max(DeltaCount) AS DeltaCount,
	max(InstructionsHash) AS InstructionsHash, max(CatalogHash) AS CatalogHash,
	max(RequestCount) AS RequestCount, max(Derived) AS Derived, max(RootEnded) AS RootEnded,
	max(StoppedBy) AS StoppedBy, max(CancelCause) AS CancelCause,
	max(EventsEmitted) AS EventsEmitted, max(MessagesEmitted) AS MessagesEmitted,
	max(ErrorType) AS ErrorType, groupUniqArrayArray(Problems) AS Problems,
	max(ResumedFrom) AS ResumedFrom, max(CallerRunID) AS CallerRunID, max(CallerCallID) AS CallerCallID,
	max(DerivedMessages) AS DerivedMessages, max(CalledSubagent) AS CalledSubagent`

// runSteps is how many steps a run answered: what its end says, or for
// one whose end is not stored, those that ended; finalSteps is it of a
// merged row.
const finalSteps = `greatest(weft_runs.Steps, toInt32(weft_runs.StepEnd - ifNull(weft_runs.FirstStep, 0))) AS Steps`

const runSteps = `toInt32(greatest(max(weft_runs.Steps), max(weft_runs.StepEnd) - ifNull(min(weft_runs.FirstStep), 0)))`

// statusCase is the four-row table in SQL over weft_runs' columns: it
// must agree with obsdb.DeriveStatus, whose test pins the boundaries —
// succeeded on a run_finish or on the stored invoke_agent span
// (RootEnded, migration 0010).
// One bind parameter precedes it: the interrupted cutoff
// (now - InterruptedAfter) as integer nanoseconds — a positional
// time.Time bind renders at Seconds scale (clickhouse-go's bind.go),
// which would widen the running band by up to a second.
const statusCase = `CASE WHEN Failed = 1 THEN 'failed'
	WHEN FinishedOK = 1 OR RootEnded = 1 THEN 'succeeded'
	WHEN toUnixTimestamp64Nano(LastSeen) >= ? THEN 'running'
	ELSE 'interrupted' END`

// statusConds is a status filter over the grouped rows (Runs and
// Search alike): statusCase equal to the derived status, and for a
// read-time word its own condition — parked an open park (Pending
// above 0 and no run whose ResumedFrom names it: resumed_by's rule — the
// NOT IN set is built from every row's ResumedFrom, a column scan the
// bloom idx_resumed_from cannot narrow (it serves lookups of given ids;
// README.md states the cost), and only the resumers cut keeps count
// (resumedFromSet): a cut resume is no resumer, so its parked run reads
// parked again, as fillResumedByOf leaves its resumed_by empty),
// cancelled a failed run whose ErrorType is cancelled. None for "".
func statusConds(st obsdb.Status, now time.Time, cut runsCut) ([]string, []any) {
	if st == "" {
		return nil, nil
	}
	conds := []string{"(" + statusCase + ") = ?"}
	args := []any{now.Add(-obsdb.InterruptedAfter).UnixNano(), string(st.Stored())}
	switch st {
	case obsdb.StatusCancelled:
		conds = append(conds, "ErrorType = ?")
		args = append(args, obsdb.ErrorTypeCancelled)
	case obsdb.StatusParked:
		conds = append(conds, "Pending > 0 AND RunId NOT IN ("+resumedFromSet(cut)+")")
	}
	return conds, args
}

// resumedFromSet is the set of parked-run ids the runs cut keeps a
// resumer of: each kept resumer's ResumedFrom. With no
// window known it is every row's ResumedFrom, a column scan; under a cut
// the resumers are collapsed first (each one's newest LastSeen, the
// cut's column), the collapse narrowed to the runs some row of which
// names a parked run. The aliases are rb*: ClickHouse aliases are
// query-global, and the enclosing reads alias max(LastSeen) AS LastSeen.
func resumedFromSet(cut runsCut) string {
	if !cut.on {
		return "SELECT rb.ResumedFrom FROM weft_runs AS rb WHERE rb.ResumedFrom <> ''"
	}
	return "SELECT rbFrom FROM (SELECT max(rb.ResumedFrom) AS rbFrom, max(rb.LastSeen) AS rbSeen FROM weft_runs AS rb" +
		" WHERE rb.RunId IN (SELECT rc.RunId FROM weft_runs AS rc WHERE rc.ResumedFrom <> '') GROUP BY rb.RunId)" +
		" WHERE rbFrom <> ''" + cut.over("rbSeen")
}

func (d *DB) Runs(ctx context.Context, q obsdb.RunQuery) (_ obsdb.RunPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.RunPage{}, err
	}
	defer d.closedErr(&err)
	now := time.Now()
	cut := d.runsCut(ctx) // one instant: the list, its parked filter, its resumers
	names, err := d.linkNames(ctx, q, cut)
	if err != nil {
		return obsdb.RunPage{}, err
	}
	inner, args := runsInner(q, names, cut)
	conds, outerArgs := statusConds(q.Status, now, cut)
	total, err := d.countRows(ctx,
		"SELECT count() FROM ("+inner+") WHERE "+strings.Join(or1(conds), " AND "), args, outerArgs)
	if err != nil {
		return obsdb.RunPage{}, err
	}
	pageArgs := append(append([]any{}, args...), outerArgs...)
	frag := "SELECT * FROM (" + inner + ") WHERE " + strings.Join(or1(conds), " AND ")
	// past is the cursor's direction: older runs, or newer under Oldest.
	past, dir := "<", "DESC"
	if q.Oldest {
		past, dir = ">", "ASC"
	}
	if !q.Before.IsZero() {
		// Integer nanoseconds, not a time.Time bind: the driver renders
		// positional time.Time at Seconds scale, so `Started < ?`
		// compared against S.000000000 and every row in
		// [S.000, S.<nanos>) sorted right after the boundary row — no
		// later page ever returned it (rows silently skipped at
		// essentially every page boundary).
		ns := q.Before.UnixNano()
		if q.BeforeID != "" {
			frag += " AND (toUnixTimestamp64Nano(Started) " + past + " ? OR (toUnixTimestamp64Nano(Started) = ? AND RunId " + past + " ?))"
			pageArgs = append(pageArgs, ns, ns, q.BeforeID)
		} else {
			frag += " AND toUnixTimestamp64Nano(Started) " + past + " ?"
			pageArgs = append(pageArgs, ns)
		}
	}
	// WITH TIES: a page does not end inside a group of runs sharing one
	// Started — the tied rows ride along, or a next page read on Before
	// alone (`Started < cursor`) would skip them for good. The outer
	// sort gives the page its total order and caps the ride-along at
	// MaxTies, so one page stays bounded however large the tie; past
	// the cap the (Before, BeforeID) cursor resumes inside the group.
	limit := obsdb.LimitOf(q.Limit)
	frag = "SELECT * FROM (" + frag + " ORDER BY Started " + dir + " LIMIT ? WITH TIES) ORDER BY Started " + dir + ", RunId " + dir + " LIMIT ?"
	pageArgs = append(pageArgs, limit, limit+obsdb.MaxTies)
	rows, err := d.queryRunRows(ctx, now, frag, pageArgs...)
	if err != nil {
		return obsdb.RunPage{}, err
	}
	if err := d.finish(ctx, rowPtrs(rows), now, cut); err != nil {
		return obsdb.RunPage{}, err
	}
	page := obsdb.RunPage{Runs: rows, Total: total}
	if len(rows) >= limit {
		end := rows[len(rows)-1]
		page.NextBefore, page.NextBeforeID = &end.Started, end.ID
	}
	return page, nil
}

func (d *DB) Outcomes(ctx context.Context, q obsdb.RunQuery, since, until time.Time, limit int) (_ []obsdb.RunRow, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	now, cut := time.Now(), d.runsCut(ctx)
	names, err := d.linkNames(ctx, q, cut)
	if err != nil {
		return nil, err
	}
	inner, args := runsInner(q, names, cut)
	conds, condArgs := statusConds(q.Status, now, cut)
	conds = append(conds, "toUnixTimestamp64Nano(Started) >= ?", "toUnixTimestamp64Nano(Started) < ?")
	rs, err := d.conn.Query(ctx, `SELECT RunId, ParentRunID, Agent, FinishedOK = 1 OR RootEnded = 1, Failed, ErrorType, Pending, Started, Finished, LastSeen, ResumedFrom
		FROM (`+inner+`) WHERE `+strings.Join(conds, " AND ")+` ORDER BY Started DESC, RunId DESC LIMIT ?`,
		slices.Concat(args, condArgs, []any{since.UnixNano(), until.UnixNano(), limit})...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	chain := map[string]piece{}
	for rs.Next() {
		var r obsdb.RunRow
		var ended, failed bool
		var pending int32
		var from string
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.Agent, &ended, &failed, &r.ErrorType, &pending, &r.Started, &r.Finished, &r.LastSeen, &from); err != nil {
			return nil, err
		}
		r.Pending, r.Started, r.LastSeen = int(pending), r.Started.UTC(), r.LastSeen.UTC()
		if r.Finished != nil {
			*r.Finished = r.Finished.UTC()
		}
		r.Status = obsdb.DeriveStatus(failed, ended, r.LastSeen, now)
		out = append(out, r)
		chain[r.ID] = pieceOf(from, r.Started, r.Finished)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	if err := d.readChain(ctx, chain, cut); err != nil {
		return nil, err
	}
	for i := range out {
		seen := map[string]bool{out[i].ID: true}
		for id := chain[out[i].ID].from; id != "" && !seen[id]; id = chain[id].from {
			seen[id] = true
			out[i].WorkedBefore += chain[id].took
		}
	}
	waits := map[string]*obsdb.RunRow{} // only a run with calls pending is resumed
	var ids []string
	for i := range out {
		if out[i].Pending > 0 {
			waits[out[i].ID], ids = &out[i], append(ids, out[i].ID)
		}
	}
	for len(ids) > 0 {
		n := idChunk(ids)
		if err := d.fillResumedByOf(ctx, ids[:n], waits, cut); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// piece is a run of a chain: the one it resumes and how long it ran.
type piece struct {
	from string
	took time.Duration
}

func pieceOf(from string, started time.Time, finished *time.Time) piece {
	p := piece{from: from}
	if finished != nil {
		p.took = max(finished.Sub(started), 0)
	}
	return p
}

// readChain adds to chain the runs that its own go on with, however far
// back.
func (d *DB) readChain(ctx context.Context, chain map[string]piece, cut runsCut) error {
	missing := func(ps iter.Seq[piece]) (ids []string) {
		for p := range ps {
			if _, ok := chain[p.from]; !ok && p.from != "" {
				chain[p.from] = piece{} // one that is not stored stays so
				ids = append(ids, p.from)
			}
		}
		return ids
	}
	for ids := missing(maps.Values(maps.Clone(chain))); len(ids) > 0; {
		n := idChunk(ids)
		var read []piece
		rs, err := d.conn.Query(ctx, `SELECT * FROM (SELECT RunId, max(ResumedFrom) AS ResumedFrom, min(Started) AS Started, max(Finished) AS Finished, max(LastSeen) AS LastSeen
			FROM weft_runs WHERE RunId IN (`+placeholders(n)+`) GROUP BY RunId HAVING max(IsRun) = 1) WHERE 1 = 1`+cut.where(), anys(ids[:n])...)
		if err != nil {
			return err
		}
		for rs.Next() {
			var id, from string
			var started, seen time.Time
			var finished *time.Time
			if err := rs.Scan(&id, &from, &started, &finished, &seen); err != nil {
				_ = rs.Close()
				return err
			}
			chain[id] = pieceOf(from, started, finished)
			read = append(read, chain[id])
		}
		if err := errors.Join(rs.Err(), rs.Close()); err != nil {
			return err
		}
		ids = append(ids[n:], missing(slices.Values(read))...)
	}
	return nil
}

// runsInner builds the filtered run list — one row per run, the whole
// run's aggregates — with its bind arguments. The filters apply to the
// grouped rows, never to weft_runs' stored ones: until a background
// merge collapses them a run is several rows (one per insert), each
// holding only what its own records carried, so a row-level filter both
// leaks and truncates — a subagent's later records carry no parent id
// and passed the top-level filter, while a parent filter kept
// only the run_start row and aggregated a run that never finished.
//
// An equality on an identity column additionally narrows the scan to
// the runs that have a row with that value (a superset of the answer:
// max returns a value some row holds), so a session's or a public
// id's list reads those runs by primary key instead of
// aggregating the table. The narrowing subquery names its columns
// through a table alias: ClickHouse aliases are query-global, and a
// bare `Agent` beside `max(Agent) AS Agent` would resolve to the
// aggregate.
//
// names is what a link to q.ParentRunID and q.CallerRunID may name
// (linkNames). cut is the retention cut (DB.runsCut) over the grouped
// rows: every run list states it, so no list shows a run another has
// already cut.
func runsInner(q obsdb.RunQuery, names linkNames, cut runsCut) (string, []any) {
	var narrow, conds []string
	var narrowArgs, args []any
	eq := func(col, v string) {
		narrow = append(narrow, "RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE r."+col+" = ?)")
		narrowArgs = append(narrowArgs, v)
		conds = append(conds, col+" = ?")
		args = append(args, v)
	}
	link := func(col string, n turns.Names) {
		in := append([]string{n.Run}, n.Calls...)
		narrow = append(narrow, runIDsBy(col, len(in)))
		narrowArgs = append(narrowArgs, anys(in)...)
		c, a := n.Linked(col, "TraceID")
		conds, args = append(conds, c), append(args, a...)
	}
	if q.Agent != "" {
		eq("Agent", q.Agent)
	}
	if !q.Session.IsZero() {
		eq("SessionID", q.Session.ID)
		conds, args = append(conds, "Namespace = ?"), append(args, q.Session.Namespace)
	}
	if q.PublicID != "" {
		eq("PublicID", q.PublicID)
	}
	if len(q.Sessions) > 0 {
		// eq's narrow over the set: the runs with a row of one of the
		// sessions, the collapsed rows held to them.
		n, na := sessionNarrow(q.Sessions)
		c, ca := keysIn("Namespace, SessionID", q.Sessions)
		narrow, narrowArgs = append(narrow, n), append(narrowArgs, na...)
		conds, args = append(conds, c), append(args, ca...)
	}
	if q.CallerRunID != "" {
		link("CallerRunID", names.caller)
	}
	if q.IDs != nil {
		// RunId is the grouping key: narrowing on it is the whole filter.
		if len(q.IDs) == 0 {
			narrow = append(narrow, "0 = 1")
		} else {
			narrow = append(narrow, "RunId IN ("+placeholders(len(q.IDs))+")")
			narrowArgs = append(narrowArgs, anys(q.IDs)...)
		}
	}
	if q.TurnBelow > 0 {
		conds = append(conds, "Turn < ?")
		args = append(args, q.TurnBelow)
	}
	if q.TurnAbove > 0 {
		conds = append(conds, "Turn > ?")
		args = append(args, q.TurnAbove)
	}
	switch q.ParentRunID {
	case "":
		// Top-level: no Subagent parent, no caller link.
		conds = append(conds, ownTurnCH)
	case "*":
	default:
		link("ParentRunID", names.parent)
	}
	if !q.LastSeenAfter.IsZero() {
		conds = append(conds, "toUnixTimestamp64Nano(LastSeen) >= ?")
		args = append(args, q.LastSeenAfter.UnixNano())
	}
	if q.ErrorType != "" {
		eq("ErrorType", q.ErrorType)
	}
	if q.Errs != nil {
		// RunQuery.Errs over the collapsed Err: the set, or nothing.
		if len(q.Errs) == 0 {
			conds = append(conds, "0 = 1")
		} else {
			conds = append(conds, "Err IN ("+placeholders(len(q.Errs))+")")
			args = append(args, anys(q.Errs)...)
		}
	}
	if q.IDPrefix != "" {
		// RunId is the grouping key: narrowing on it is the whole filter.
		narrow = append(narrow, "startsWith(RunId, ?)")
		narrowArgs = append(narrowArgs, q.IDPrefix)
	}
	switch {
	case q.StoppedBy == "":
	case strings.HasSuffix(q.StoppedBy, ":"):
		// A prefix (has_tool_call: matches every has_tool_call:<tools>):
		// startsWith, so no LIKE wildcard in a tool name reads as one.
		conds = append(conds, "startsWith(StoppedBy, ?)")
		args = append(args, q.StoppedBy)
	default:
		eq("StoppedBy", q.StoppedBy)
	}
	for k, v := range q.Meta {
		// Meta holds the caller metadata (contract keys filtered at the
		// view); a subset match asks for the key's exact string.
		conds = append(conds, "JSONHas(Meta, ?) AND JSONExtractString(Meta, ?) = ?")
		args = append(args, k, k, v)
	}
	if like, largs := metaNarrow(rowMetaJSON("t."), q.Meta); like != "" {
		// The runs one of whose rows carries every pair's JSON text
		// (idx_meta_kv, 0034): a superset — a row holds the union of the
		// rows merged into it, not yet the run's — the exact match above
		// decides.
		narrow = append(narrow, "RunId IN (SELECT t.RunId FROM weft_runs AS t WHERE "+like+")")
		for _, a := range largs {
			narrowArgs = append(narrowArgs, a)
		}
	}
	return "SELECT * FROM (SELECT " + runAggregates + " FROM weft_runs WHERE " +
		strings.Join(or1(narrow), " AND ") + " GROUP BY RunId HAVING max(IsRun) = 1) WHERE " +
		strings.Join(or1(conds), " AND ") + cut.where(), append(narrowArgs, args...)
}

// sessionNarrow is the runs one of whose rows names one of the sessions
// (by id alone: a superset, the collapsed rows' keysIn decides).
func sessionNarrow(keys []obsdb.SessionKey) (string, []any) {
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k.ID
	}
	return runIDsBy("SessionID", len(keys)), args
}

// keysIn is cols — a namespace column, then a session id one — being one
// of keys, with its binds.
func keysIn(cols string, keys []obsdb.SessionKey) (string, []any) {
	args := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		args = append(args, k.Namespace, k.ID)
	}
	return "(" + cols + ") IN (" + strings.TrimSuffix(strings.Repeat("(?,?),", len(keys)), ",") + ")", args
}

// metaNarrow is the tag filters' index narrowing (migration 0034's
// idx_meta_kv over rowMetaJSON, col): for each pair whose key and value
// hold only characters toJSONString writes verbatim (printable ASCII but
// '"', '\' and '/'), col LIKE '%"<k>":"<v>"%' — the pair's JSON text, a
// substring of every row's map that carries it, so a superset of the exact JSONExtractString
// match the caller keeps beside it; the ngram bloom filter skips the
// granules holding none of it. Pairs in key order; "" when no pair
// qualifies. LIKE's own wildcards are escaped.
func metaNarrow(col string, meta map[string]string) (string, []string) {
	verbatim := func(s string) bool {
		for _, c := range s {
			if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '/' {
				return false
			}
		}
		return true
	}
	like := strings.NewReplacer(`%`, `\%`, `_`, `\_`)
	var conds, args []string
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		v := meta[k]
		if !verbatim(k) || !verbatim(v) {
			continue
		}
		conds = append(conds, col+" LIKE ?")
		args = append(args, "%"+like.Replace(`"`+k+`":"`+v+`"`)+"%")
	}
	return strings.Join(conds, " AND "), args
}

// or1 returns conds or ["1=1"], so WHERE clauses never dangle.
func or1(conds []string) []string {
	if len(conds) == 0 {
		return []string{"1=1"}
	}
	return conds
}

// countRows counts the grouped rows with the status filters applied; args
// are the inner binds, outerArgs the status binds.
func (d *DB) countRows(ctx context.Context, sql string, args, outerArgs []any) (int, error) {
	var n uint64
	all := append(append([]any{}, args...), outerArgs...)
	if err := d.conn.QueryRow(ctx, sql, all...).Scan(&n); err != nil {
		return 0, err
	}
	return int(n), nil
}

func (d *DB) Run(ctx context.Context, id string) (_ obsdb.RunDetail, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.RunDetail{}, err
	}
	defer d.closedErr(&err)
	now := time.Now()
	cut := d.runsCut(ctx)
	var rows []obsdb.RunRow
	var names turns.Names
	var g errgroup.Group
	g.Go(func() (err error) {
		rows, err = d.queryRunRows(ctx, now,
			"SELECT "+runFinalColumns+" FROM weft_runs FINAL WHERE RunId = ? AND IsRun = 1"+cut.where(), id)
		return err
	})
	g.Go(func() (err error) { names, err = d.namesOf(ctx, id, cut); return err })
	if err := g.Wait(); err != nil {
		return obsdb.RunDetail{}, err
	}
	if len(rows) == 0 {
		return obsdb.RunDetail{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, id)
	}
	// The RunId IN (...) narrows FINAL to the candidate runs by primary
	// key (a superset: some row of each child names the parent); the
	// equality then reads their merged rows. Without it FINAL merges
	// the whole table for every run page.
	cond, args := names.Linked("ParentRunID", "TraceID")
	children, err := d.queryRunRows(ctx, now,
		"SELECT "+runFinalColumns+" FROM weft_runs FINAL WHERE "+
			runIDsBy("ParentRunID", 1+len(names.Calls))+" AND "+cond+" AND IsRun = 1"+cut.where()+
			" ORDER BY Started, RunId", slices.Concat([]any{id}, anys(names.Calls), args)...)
	if err != nil {
		return obsdb.RunDetail{}, err
	}
	ptrs := rowPtrs(children)
	ptrs = append(ptrs, &rows[0])
	if err := d.finish(ctx, ptrs, now, cut); err != nil {
		return obsdb.RunDetail{}, err
	}
	return obsdb.RunDetail{RunRow: rows[0], Children: children}, nil
}

// queryRunRows selects run rows (FINAL or already-aggregated SQL) and
// derives status with one clock for the whole result — the caller's
// now, the same instant its status filter's cutoff was cut from, so a
// row the filter passed as running cannot derive interrupted a moment
// later.
func (d *DB) queryRunRows(ctx context.Context, now time.Time, sql string, args ...any) ([]obsdb.RunRow, error) {
	rs, err := d.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.RunRow
	for rs.Next() {
		var s runScan
		if err := rs.Scan(s.dest()...); err != nil {
			return nil, err
		}
		row, err := s.row(now)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rs.Err()
}

// dest is runColumns' scan targets.
func (s *runScan) dest() []any {
	return []any{&s.ID, &s.ParentRunID, &s.ParentCallID, &s.TraceID, &s.Agent,
		&s.Provider, &s.Model, &s.ManifestHash, &s.WeftVersion, &s.Service,
		&s.Namespace, &s.SessionID, &s.PublicID, &s.Turn, &s.ForkedFrom,
		&s.Meta, &s.Started, &s.Finished, &s.LastSeen, &s.FinishedOK, &s.Failed, &s.Err,
		&s.FirstStep, &s.Answered, &s.StepBegun, &s.Pending, &s.StopReason,
		&s.InTok, &s.OutTok, &s.CachedTok, &s.CacheWriteTok, &s.ReasonTok, &s.DeltaCount,
		&s.InstructionsHash, &s.CatalogHash, &s.RequestCount, &s.Derived, &s.RootEnded,
		&s.StoppedBy, &s.CancelCause, &s.EventsEmitted, &s.MessagesEmitted,
		&s.ErrorType, &s.Problems, &s.ResumedFrom, &s.CallerRunID, &s.CallerCallID, &s.DerivedMessages, &s.CalledSubagent}
}

type runScan struct {
	ID, ParentRunID, ParentCallID, TraceID             string
	Agent, Provider, Model                             string
	ManifestHash, WeftVersion, Service                 string
	Namespace, SessionID, PublicID                     string
	Turn                                               int32
	FinishedOK, Failed                                 bool
	ForkedFrom, Meta                                   string
	Started, LastSeen                                  time.Time
	Finished                                           *time.Time
	Err, StopReason                                    string
	FirstStep                                          *int32
	Answered, StepBegun, Pending                       int32
	InTok, OutTok, CachedTok, CacheWriteTok, ReasonTok int64
	DeltaCount                                         int64
	InstructionsHash, CatalogHash                      string
	RequestCount                                       int64
	Derived, RootEnded, CalledSubagent                 bool
	StoppedBy, CancelCause                             string
	EventsEmitted, MessagesEmitted                     int64
	ErrorType                                          string
	Problems                                           []string
	ResumedFrom                                        string
	CallerRunID, CallerCallID                          string
	// DerivedMessages is a derived run's MessageCount (weft's record contract
	// §9): its chat spans carrying message content; it has no messages record.
	DerivedMessages int64
}

func (s *runScan) row(now time.Time) (obsdb.RunRow, error) {
	row := obsdb.RunRow{
		ID: s.ID, ParentRunID: s.ParentRunID, ParentCallID: s.ParentCallID, TraceID: s.TraceID,
		Agent: s.Agent, Provider: s.Provider, Model: s.Model,
		ManifestHash: s.ManifestHash, WeftVersion: s.WeftVersion, Service: s.Service,
		Namespace: s.Namespace, SessionID: s.SessionID, PublicID: s.PublicID, Turn: int(s.Turn),
		ForkedFrom:  s.ForkedFrom,
		ResumedFrom: s.ResumedFrom, CallerRunID: s.CallerRunID, CallerCallID: s.CallerCallID,
		Started: s.Started.UTC(), LastSeen: s.LastSeen.UTC(),
		Err: s.Err, FirstStep: stepOrNone(s.FirstStep), AnsweredSteps: int(s.Answered), Pending: int(s.Pending), StopReason: s.StopReason,
		Usage: core.Usage{
			InputTokens: s.InTok, OutputTokens: s.OutTok,
			CachedInputTokens: s.CachedTok, CacheWriteTokens: s.CacheWriteTok,
			ReasoningTokens: s.ReasonTok,
		},
		DeltaCount:       s.DeltaCount,
		InstructionsHash: s.InstructionsHash, CatalogHash: s.CatalogHash, RequestCount: s.RequestCount,
		Derived: s.Derived, RootEnded: s.RootEnded, FinishRecorded: s.FinishedOK,
		StoppedBy: s.StoppedBy, CancelCause: s.CancelCause,
		EventsEmitted: s.EventsEmitted, MessagesEmitted: s.MessagesEmitted,
		ErrorType: s.ErrorType, Problems: obsdb.CountProblems(s.Problems),
		CalledSubagent: s.CalledSubagent,
	}
	row.Steps = turns.CountSteps(row.AnsweredSteps, int(s.StepBegun), row.FirstStep)
	if s.Derived {
		row.MessageCount = s.DerivedMessages
	}
	if s.Finished != nil {
		f := s.Finished.UTC()
		row.Finished = &f
	}
	if s.Meta != "" {
		var attrs map[string]any
		if err := unmarshalAttrs([]byte(s.Meta), &attrs); err != nil {
			return obsdb.RunRow{}, fmt.Errorf("clickhouse: run %s: meta column: %w", s.ID, err)
		}
		row.Meta = obsdb.MetaOf(attrs)
	}
	row.Status = obsdb.DeriveStatus(s.Failed, s.FinishedOK || s.RootEnded, row.LastSeen, now)
	// A failed root is terminal: nothing is coming, so it never settles
	// (the event page calls it done at once, the same rule).
	row.Settling = obsdb.DeriveSettling(s.RootEnded && !s.Derived && !s.Failed, s.FinishedOK, row.LastSeen, now)
	return row, nil
}

// stepOrNone is a FirstStep column: NULL, no step named, reads -1.
func stepOrNone(p *int32) int {
	if p == nil {
		return -1
	}
	return int(*p)
}

// rowPtrs turns a slice into pointers to its elements, so fillCounts
// writes through to the caller's rows.
func rowPtrs(rows []obsdb.RunRow) []*obsdb.RunRow {
	ptrs := make([]*obsdb.RunRow, len(rows))
	for i := range rows {
		ptrs[i] = &rows[i]
	}
	return ptrs
}

// finish completes the rows of a run list: their counts, previews and
// resumers (fillCounts), what went wrong in the calls a session's step
// asked for, and a link that names such a call pointed at the run that
// did (turns).
func (d *DB) finish(ctx context.Context, rows []*obsdb.RunRow, now time.Time, cut runsCut) error {
	if err := d.fillCounts(ctx, rows, cut); err != nil {
		return err
	}
	src := links{d, now, cut}
	if err := turns.Spend(ctx, src, rows); err != nil {
		return err
	}
	if err := turns.CallProblems(ctx, src, rows); err != nil {
		return err
	}
	return turns.Link(ctx, src, rows)
}

// fillCounts loads EventCount/MessageCount (and PromptPreview,
// fillPreviewsOf) for the rows' runs from
// weft_records: uniqExact over the table's key is exact even
// before ReplacingMergeTree merges a retried batch's duplicates, so a
// transport retry can never inflate a count (the reason counts are
// derived here rather than summed in weft_runs). cut is the calling
// read's own retention cut (DB.runsCut) — never a second one, so the
// resumers fillResumedByOf names are the ones that read keeps.
func (d *DB) fillCounts(ctx context.Context, rows []*obsdb.RunRow, cut runsCut) error {
	byID := make(map[string]*obsdb.RunRow, len(rows))
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, seen := byID[row.ID]; !seen {
			byID[row.ID] = row
			ids = append(ids, row.ID)
		}
	}
	// The ids bind as literals into the query text, which the server
	// caps (max_query_size, 256 KiB by default): an uncapped Session's
	// thousands of runs read in chunks, each well under the cap.
	for len(ids) > 0 {
		n := idChunk(ids)
		var g errgroup.Group
		g.Go(func() error { return d.fillCountsOf(ctx, ids[:n], byID) })
		g.Go(func() error { return d.fillPreviewsOf(ctx, ids[:n], byID) })
		g.Go(func() error { return d.fillResumedByOf(ctx, ids[:n], byID, cut) })
		if err := g.Wait(); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// fillResumedByOf loads ResumedBy (weft's record contract §6): for each of the
// rows' runs, the latest run by start time whose ResumedFrom names it
// (a tie on Started goes to the larger RunId; never the largest id
// alone — a core run id is random hex, a thread turn's <session>-t10
// sorts before -t9) — derived here rather than stored, so a resumer
// ingested before or after the parked run links it alike and no row is
// written for a parked run not stored (migration 0019). Each resumer's
// partial rows are merged first (min Started), the way every run read
// does; idx_resumed_from skips the granules no resumer names. A
// resumer the call's cut drops (cut, the caller's DB.runsCut) is no
// resumer: Run and every list leave it out, so the
// parked run reads parked and names no resumed_by — the SQLite
// backend's reading once the resume is deleted.
func (d *DB) fillResumedByOf(ctx context.Context, ids []string, byID map[string]*obsdb.RunRow, cut runsCut) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rs, err := d.conn.Query(ctx,
		"SELECT ResumedFrom, argMax(RunId, (Started, RunId)) FROM ("+
			"SELECT RunId, max(ResumedFrom) AS ResumedFrom, min(Started) AS Started, max(LastSeen) AS LastSeen FROM weft_runs "+
			"WHERE RunId IN (SELECT RunId FROM weft_runs WHERE ResumedFrom IN ("+placeholders+")) GROUP BY RunId"+
			") WHERE ResumedFrom IN ("+placeholders+")"+cut.where()+" GROUP BY ResumedFrom",
		append(args, args...)...)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var from, by string
		if err := rs.Scan(&from, &by); err != nil {
			return err
		}
		if row, ok := byID[from]; ok {
			row.ResumedBy = by
		}
	}
	return rs.Err()
}

func (d *DB) fillCountsOf(ctx context.Context, ids []string, byID map[string]*obsdb.RunRow) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rs, err := d.conn.Query(ctx,
		"SELECT RunId, uniqExactIf((Pos, Namespace, SessionId, TraceId), Kind = 'event'), uniqExactIf((Pos, Namespace, SessionId, TraceId), Kind = 'messages' AND Reason = '' AND Pos >= 0) FROM weft_records WHERE RunId IN ("+placeholders+") GROUP BY RunId",
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var id string
		var events, messages uint64
		if err := rs.Scan(&id, &events, &messages); err != nil {
			return err
		}
		if row, ok := byID[id]; ok {
			row.EventCount, row.MessageCount = int64(events), int64(messages)
		}
	}
	return rs.Err()
}

func (d *DB) Events(ctx context.Context, runID string, after int64, limit int) (_ obsdb.EventPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.EventPage{}, err
	}
	defer d.closedErr(&err)
	// The terminal flags are read before the events: a run that
	// finishes between the two reads then answers Done false with its
	// tail still to come, never Done true short of its tail. Read in
	// this order, Done only ever says "the run was already terminal
	// when these events were read". The same row count is the
	// existence check.
	var finishedOK, failed, rootEnded, derived bool
	var lastSeen time.Time
	var stored uint64
	if err := d.conn.QueryRow(ctx,
		`SELECT max(FinishedOK), max(Failed), max(RootEnded), max(Derived), max(LastSeen), countIf(IsRun = 1) FROM weft_runs WHERE RunId = ?`, runID).
		Scan(&finishedOK, &failed, &rootEnded, &derived, &lastSeen, &stored); err != nil {
		return obsdb.EventPage{}, err
	}
	if stored == 0 {
		return obsdb.EventPage{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	// One row past the limit answers "is there more" in the same read.
	rs, err := d.conn.Query(ctx,
		`SELECT Pos, Time, Body, Content, TruncatedBytes, Model FROM weft_records FINAL
		WHERE RunId = ? AND Kind = 'event' AND Pos > ? ORDER BY Pos LIMIT ?`,
		runID, after, limit+1)
	if err != nil {
		return obsdb.EventPage{}, err
	}
	defer func() { _ = rs.Close() }()
	var page obsdb.EventPage
	for rs.Next() {
		var ev obsdb.PosEvent
		if err := rs.Scan(&ev.Pos, &ev.Time, &ev.Event, &ev.Content, &ev.TruncatedBytes, &ev.Model); err != nil {
			return obsdb.EventPage{}, err
		}
		ev.Time = timeOf(ev.Time)
		page.Events = append(page.Events, ev)
	}
	if err := rs.Err(); err != nil {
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
			(rootEnded && !obsdb.DeriveSettling(rootEnded && !derived && !failed, finishedOK, lastSeen, time.Now()))
	}
	gaps, err := d.eventGaps(ctx, runID)
	if err != nil {
		return obsdb.EventPage{}, err
	}
	page.Gaps = gaps
	return page, nil
}

// eventGaps returns the durable positions missing below the high-water
// mark: a lost batch, never a delta (deltas are on their own counter,
// so their absence cannot open a hole here). At most obsdb.MaxGaps are
// listed.
//
// The common, gapless run is answered from one aggregate: positions
// are unique per run, so n distinct positions inside 0..max with
// n = max+1 leave no room for a hole, and no position is read back.
func (d *DB) eventGaps(ctx context.Context, runID string) ([]int64, error) {
	var n uint64
	var hi int64
	if err := d.conn.QueryRow(ctx,
		`SELECT uniqExact(Pos), max(Pos) FROM weft_records WHERE RunId = ? AND Kind = 'event' AND Pos >= 0`,
		runID).Scan(&n, &hi); err != nil {
		return nil, err
	}
	if n == 0 || int64(n) == hi+1 {
		return nil, nil
	}
	rs, err := d.conn.Query(ctx,
		`SELECT DISTINCT Pos FROM weft_records WHERE RunId = ? AND Kind = 'event' AND Pos >= 0 ORDER BY Pos`, runID)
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
	whole := make(map[string]bool, len(inputs))
	for _, id := range inputs {
		whole[id] = true
	}
	out := map[string][]obsdb.TranscriptBatch{}
	for len(runs) > 0 {
		n := idChunk(runs)
		var asked []string
		for _, id := range runs[:n] {
			if whole[id] {
				asked = append(asked, id)
			}
		}
		if err := d.transcripts(ctx, runs[:n], asked, out); err != nil {
			return nil, err
		}
		runs = runs[n:]
	}
	// The later record of a rebuilt tool message is the authoritative
	// one (the rule every backend reads through).
	for run := range out {
		out[run] = obsdb.DedupBatches(out[run])
	}
	return out, nil
}

// transcripts adds the batches of runs to out, the input's of inputs,
// some of runs, alone.
func (d *DB) transcripts(ctx context.Context, runs, inputs []string, out map[string][]obsdb.TranscriptBatch) error {
	wanted, args := `RunId IN (`+placeholders(len(runs))+`) AND Input != 1`, anys(runs)
	if len(inputs) > 0 {
		wanted, args = `RunId IN (`+placeholders(len(runs))+`) AND (Input != 1 OR RunId IN (`+placeholders(len(inputs))+`))`, append(args, anys(inputs)...)
	}
	return d.messages(ctx, wanted, args, inputs, out)
}

// messages adds the batches of the messages records cond keeps to out,
// an inferred input of inputs' runs alone.
func (d *DB) messages(ctx context.Context, cond string, args []any, inputs []string, out map[string][]obsdb.TranscriptBatch) error {
	// Growth records only (Reason = ''): a compaction view (weft's ADR 0028
	// §8) is not transcript; Compactions reads it.
	// Step is weft_records.Step and Input weft_records.Input (0004;
	// -1 on rows written before it). A row without a stored input flag
	// has its index 0 inferred and marked so (obsdb.TranscriptBatch).
	rs, err := d.conn.Query(ctx,
		`SELECT RunId, Pos, Step, Input, Body FROM weft_records FINAL
		WHERE `+cond+` AND Kind = 'messages' AND Reason = '' AND Pos >= 0
		ORDER BY RunId, Pos`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var (
			run   string
			pos   int64
			step  int32
			input int8
			body  string
		)
		if err := rs.Scan(&run, &pos, &step, &input, &body); err != nil {
			return err
		}
		b := obsdb.TranscriptBatch{Index: pos, Step: int(step), Input: input == 1, Messages: json.RawMessage(body)}
		if input < 0 && pos == 0 {
			// Written before 0004 stored the flag: inferred, and said so.
			b.Input, b.InputDerived = !loneAssistant(b.Messages), true
			if b.Input && !slices.Contains(inputs, run) {
				continue
			}
		}
		out[run] = append(out[run], b)
	}
	return rs.Err()
}

// Compactions reads the run's views (weft's ADR 0028 §8) from otel_logs, the
// one table that keeps their attributes — weft_records holds a view's
// Reason but not its range or hash — and the session's markers filed
// under the run's turn from weft_session_events: thread knows no run of
// it. The otel_logs scan is bounded by the run's time window from
// weft_runs; a retried batch's duplicate view is dropped here, by index.
func (d *DB) Compactions(ctx context.Context, runID string) (_ []obsdb.Compaction, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	runs, err := d.narrowRuns(ctx, time.Now(), runsCut{}, "RunId = ?", []any{runID}, "1 = 1", nil)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	run := runs[0]
	// otel_logs' order key leads with time: every record of the run sits
	// inside its window. skew absorbs the clocks of its emitters.
	const skew = time.Minute
	rs, err := d.conn.Query(ctx,
		`SELECT LogAttributes, Body FROM otel_logs
		WHERE Timestamp BETWEEN ? AND ?
		  AND LogAttributes['weft.run.id'] = ?
		  AND LogAttributes['weft.record'] = 'messages' AND mapContains(LogAttributes, 'weft.messages.reason')
		ORDER BY Timestamp`, run.Started.Add(-skew), run.LastSeen.Add(skew), runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	seen := map[int64]bool{}
	out := []obsdb.Compaction{}
	for rs.Next() {
		var (
			la   map[string]string
			body string
		)
		if err := rs.Scan(&la, &body); err != nil {
			return nil, err
		}
		attrs := make(map[string]any, len(la))
		for k, v := range la {
			attrs[k] = v
		}
		index, perr := strconv.ParseInt(la["weft.messages.index"], 10, 64)
		if perr != nil {
			// SQLite stores such a record at its derived position; a view
			// this backend cannot place is an error, never a silent drop.
			return nil, fmt.Errorf("clickhouse: run %s: messages record with weft.messages.reason %q has no usable weft.messages.index (%q)",
				runID, la["weft.messages.reason"], la["weft.messages.index"])
		}
		step := -1
		if n, perr := strconv.Atoi(la["weft.step.index"]); perr == nil {
			step = n
		}
		c, ok, cerr := obsdb.CompactionOf("messages", index, step, attrs, []byte(body))
		if cerr != nil {
			return nil, fmt.Errorf("clickhouse: run %s: %w", runID, cerr)
		}
		if ok && !seen[index] {
			seen[index] = true
			out = append(out, c)
		}
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	if key := run.TurnKey(); key != "" {
		markers, err := d.queryEvents(ctx, `Namespace = ? AND SessionId = ? AND TurnKey = ? AND Kind = 'compaction'`, run.Namespace, run.SessionID, key)
		if err != nil {
			return nil, err
		}
		for _, e := range markers {
			c, err := turns.Marker(e.Body)
			if err != nil {
				return nil, fmt.Errorf("clickhouse: run %s: %w", runID, err)
			}
			out = append(out, c)
		}
	}
	obsdb.SortCompactions(out)
	return out, nil
}

// loneAssistant reports whether a messages body is exactly one
// assistant message: the core's step-0 batch of a run fed no messages,
// never an input record it writes for a run fed some.
func loneAssistant(body json.RawMessage) bool {
	var msgs []struct {
		Role string `json:"role"`
	}
	return json.Unmarshal(body, &msgs) == nil && len(msgs) == 1 && msgs[0].Role == "assistant"
}

const spanColumns = `Timestamp, TraceId, SpanId, ParentSpanId, SpanName, SpanKind, ServiceName,
	ResourceAttributes, SpanAttributes, Duration, StatusCode, StatusMessage,
	Events.Timestamp, Events.Name, Events.Attributes,
	WeftAttrs, WeftEvents, WeftResource`

func (d *DB) RunSpans(ctx context.Context, runID string) (_ []obsdb.Span, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	runTrace, err := d.runTrace(ctx, runID)
	if err != nil {
		return nil, err
	}
	if trace, _, ok := obsdb.ParseStockRunID(runID); ok {
		// A derived run (weft's record contract §9) names no span by
		// run id: its spans are its root's subtree, read from the
		// trace (obsdb.StockRunSpans).
		spans, err := d.querySpans(ctx, "SELECT "+spanColumns+" FROM otel_traces WHERE TraceId = ?"+
			spanDedup, trace)
		if err != nil {
			return nil, err
		}
		return obsdb.StockRunSpans(spans, runID), nil
	}
	if runTrace != "" {
		// The run row names its trace: the bloom-indexed TraceId
		// (idx_trace_id) narrows the granules before RunId is tested.
		// A run whose spans are not under that trace (its records
		// carried a trace its spans did not) falls through to RunId
		// alone, which idx_weft_run_id (0016) serves. A non-empty
		// by-trace answer is trusted as the whole run: no writer path
		// splits one run id across traces, so the fallback fires only
		// on an empty result.
		spans, err := d.querySpans(ctx, runSpansByTrace, runTrace, runID)
		if err != nil {
			return nil, err
		}
		if len(spans) > 0 {
			return d.withCallSpans(ctx, runID, spans)
		}
	}
	spans, err := d.querySpans(ctx, runSpansByRun, runID)
	if err != nil {
		return nil, err
	}
	return d.withCallSpans(ctx, runID, spans)
}

// withCallSpans is the run's spans with those of the calls it asked for.
func (d *DB) withCallSpans(ctx context.Context, runID string, spans []obsdb.Span) ([]obsdb.Span, error) {
	names, err := d.namesOf(ctx, runID, d.runsCut(ctx))
	if err != nil || len(names.Calls) == 0 {
		return spans, err
	}
	calls, err := d.querySpans(ctx, callSpans(len(names.Calls))+spanDedup, slices.Concat([]any{names.Trace}, anys(names.Calls))...)
	if err != nil {
		return nil, err
	}
	spans = append(spans, calls...)
	slices.SortFunc(spans, obsdb.CompareSpans)
	return spans, nil
}

// callSpans is the spans of n calls of one trace; its binds the trace,
// then the calls.
func callSpans(n int) string {
	return "SELECT " + spanColumns + " FROM otel_traces WHERE TraceId = ? AND RunId IN (" + placeholders(n) + ")"
}

// RunTreeSpans is obsdb.TreeReader's. A weft run's subtree is found
// from the run rows before a span is read: the run and the rows core's
// id rule names its descendants (treeIDRows: weft_runs' primary key,
// RunId = ? OR startsWith), the rows whose ParentRunID is one of them
// (treeChildRows: idx_parent_run, 0020, the same set as a subquery),
// and one more level per non-Subagent child found (a literal list);
// obsdb.TreeMembers places a row whose parent chain does not reach the
// run by the id rule. Then the members' spans are read by RunId
// (idx_weft_run_id, 0016), in any trace, capped (treeSpans,
// obsdb.CapTree): the run's trace is never read whole. Every span with
// a weft.run.id has its run's row (weft_runs_traces_mv), so the rows
// name every run a span of the tree can belong to. A derived run (no
// run id on its spans) is cut from its trace (traceSpans), as RunSpans
// reads it. A Subagent-only tree costs four statements: the run's row,
// the id-rule rows, their children, the spans; a deeper chain of
// non-Subagent children one statement more per level, bounded by the
// tree's own depth. A derived run reads its trace's first
// obsdb.TreeTraceCap spans (stockTreeSpans). Every row statement and
// the id-rule span read take the call's retention cut (retention.go),
// so the tree holds the runs Run's children, ChildRuns and the cost
// reads hold: a child past weft_runs' TTL is out of all of them alike,
// merged away or not, and a run past it — a derived one too — is
// ErrNotFound here as in Run, checked before any other read. A run
// whose parent was cut is out too: the walk follows kept rows. The
// id-rule row read alone is uncut, its cut rows kept as
// obsdb.TreeCutParent, so the id rule stops at a cut run: its
// descendants stay out whether their rows name it or only their ids do.
func (d *DB) RunTreeSpans(ctx context.Context, q obsdb.TreeQuery) (_ obsdb.RunTree, err error) {
	runID := q.RunID
	if err := d.checkOpen(); err != nil {
		return obsdb.RunTree{}, err
	}
	defer d.closedErr(&err)
	// The cut first, for every run — a derived one too:
	// a run Run reads not found is not found here.
	cut := d.runsCut(ctx)
	seen, err := d.runLastSeen(ctx, runID)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	if !cut.keeps(seen) {
		return obsdb.RunTree{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	if t, _, ok := obsdb.ParseStockRunID(runID); ok {
		spans, err := d.querySpans(ctx, stockTreeSpans, t, caps.TreeTrace+1)
		if err != nil {
			return obsdb.RunTree{}, err
		}
		cut := len(spans) > caps.TreeTrace
		tree := obsdb.CapTree(spans[:min(len(spans), caps.TreeTrace)], false, q, nil, nil, nil)
		tree.TraceTruncated = cut
		return tree, nil
	}
	// The id-rule rows are read uncut, and a row the cut holds is kept
	// in parents as obsdb.TreeCutParent: no member, so
	// out of the tree, and the id rule stops at it — a descendant of a
	// cut child stays out whether its row names the child or only its id
	// does, never re-attached to the root above the cut child.
	all, seens, err := d.treeRunRows(ctx, treeIDRows()+treeRowLimit, append(treeIDArgs(runID), caps.TreeRow+1)...)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	idCapped := len(all) > caps.TreeRow
	if idCapped {
		all, seens = all[:caps.TreeRow], seens[:caps.TreeRow]
	}
	parents := make(map[string]string, len(all))
	var rows []obsdb.TreeRun
	for i, r := range all {
		if !cut.keeps(seens[i]) {
			parents[r.ID] = obsdb.TreeCutParent
			continue
		}
		parents[r.ID] = r.ParentRunID
		rows = append(rows, r)
	}
	if p, ok := parents[runID]; (!ok || p == obsdb.TreeCutParent) && !idCapped {
		// The row was there (runLastSeen) and is gone, or cut since.
		return obsdb.RunTree{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	level, _, err := d.treeRunRows(ctx, treeChildRows(treeIDCondition, cut)+treeRowLimit, append(treeIDArgs(runID), caps.TreeRow+1)...)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	names, err := d.namesOf(ctx, runID, cut)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	if len(names.Calls) > 0 { // what the calls it asked for started
		called, _, err := d.treeRunRows(ctx, treeCalledRows(len(names.Calls), cut)+treeRowLimit,
			append(append(anys(names.Calls), names.Trace), caps.TreeRow+1)...)
		if err != nil {
			return obsdb.RunTree{}, err
		}
		for i := range called {
			called[i].ParentRunID = runID
		}
		level = append(level, called...)
	}
	// Past obsdb.TreeRowCap rows the walk stops: the tree is cut there
	// (Truncated), its rows the first read.
	for len(level) > 0 && len(rows) <= caps.TreeRow && !idCapped {
		var frontier []string
		for _, r := range level {
			if p, kept := parents[r.ParentRunID]; !kept || p == obsdb.TreeCutParent {
				// Its parent is no member: an id-rule row the cut
				// holds, so the child is out of the tree as it is out
				// of every listing that reaches it through its parent.
				continue
			}
			if _, ok := parents[r.ID]; !ok {
				parents[r.ID] = r.ParentRunID
				rows = append(rows, r)
				frontier = append(frontier, r.ID)
			}
		}
		level = nil
		for len(frontier) > 0 {
			n := idChunk(frontier)
			more, _, err := d.treeRunRows(ctx, treeChildRows("RunId IN ("+placeholders(n)+")", cut)+treeRowLimit, append(anys(frontier[:n]), caps.TreeRow+1)...)
			if err != nil {
				return obsdb.RunTree{}, err
			}
			level = append(level, more...)
			frontier = frontier[n:]
		}
	}
	rowsCut := idCapped || len(rows) > caps.TreeRow
	if len(rows) > caps.TreeRow {
		for _, r := range rows[caps.TreeRow:] {
			delete(parents, r.ID)
		}
		rows = rows[:caps.TreeRow]
	}
	spans, err := d.treeSpans(ctx, q, parents, rows, cut)
	if err != nil {
		return obsdb.RunTree{}, err
	}
	if len(names.Calls) > 0 {
		calls, err := d.querySpans(ctx, callSpans(len(names.Calls))+treeSpanOrder,
			slices.Concat([]any{names.Trace}, anys(names.Calls), []any{caps.TreeSpan + 1})...)
		if err != nil {
			return obsdb.RunTree{}, err
		}
		for _, c := range names.Calls {
			parents[c] = runID
		}
		spans = append(spans, calls...)
		slices.SortFunc(spans, obsdb.CompareSpans)
	}
	return obsdb.CapTree(spans, rowsCut || len(spans) > caps.TreeSpan, q, parents, rows, names.Calls), nil
}

// The run tree's statements (RunTreeSpans; runspans_internal_test.go
// pins their indexes). A run's merged columns are read grouped by
// RunId, in RunRow order, held to the retention cut (treeRowOrder).
const (
	treeRowColumns = "SELECT RunId, max(ParentRunID), max(PublicID), " + metaUnion + ", min(Started) AS started, " +
		"max(Failed), max(FinishedOK), max(RootEnded), max(LastSeen) FROM weft_runs WHERE "
	// treeRowLimit bounds each row read: obsdb.TreeRowCap and one more.
	treeRowLimit = " LIMIT ?"
	// treeIDCondition: the run and the ids the id rule names its
	// descendants, on weft_runs' primary key (the run's id, then its
	// id + "/"), of core's child shape (match: obsdb.TreeChildID's
	// rule, treeIDArgs' pattern) — obsdb.TreeMembers keeps those whose
	// row names no parent.
	treeIDCondition = "RunId = ? OR (startsWith(RunId, ?) AND match(RunId, ?))"
	// treeSpanOrder: start order, one row per span, the cap and one more.
	treeSpanOrder = " ORDER BY Timestamp, SpanId LIMIT 1 BY TraceId, SpanId LIMIT ?"
)

// treeRowOrder groups a tree row read by RunId and keeps the runs the
// retention cut keeps (their newest LastSeen after it), in RunRow order.
func treeRowOrder(cut runsCut) string {
	return " GROUP BY RunId HAVING max(IsRun) = 1" + cut.over("max(LastSeen)") + " ORDER BY started, RunId"
}

// treeIDRows is the run's row and the rows the id rule names its
// descendants, uncut: RunTreeSpans applies the cut in Go, keeping a
// cut row as obsdb.TreeCutParent so the id rule stops at it.
func treeIDRows() string {
	return treeRowColumns + treeIDCondition + treeRowOrder(runsCut{})
}

// treeSpansByIDRule is the spans of the runs treeIDCondition selects
// and the cut keeps, by RunId; treeSpans closes the parenthesis, after
// the literal list of the other members when there are any.
func treeSpansByIDRule(cut runsCut) string {
	ids := "SELECT RunId FROM weft_runs WHERE " + treeIDCondition
	if cut.on {
		ids += " GROUP BY RunId HAVING 1 = 1" + cut.over("max(LastSeen)")
	}
	return "SELECT " + spanColumns + " FROM otel_traces WHERE RunId != '' AND (RunId IN (" + ids + ")"
}

// treeIDArgs is treeIDCondition's binds for runID: the id, its prefix,
// and the RE2 pattern of core's child shape under it (obsdb.TreeChildID:
// a step of digits or "resume", then a non-empty call id).
func treeIDArgs(runID string) []any {
	return []any{runID, runID + "/", "^" + regexp.QuoteMeta(runID) + "/([0-9]+|resume)/(?s:.+)$"}
}

// stockTreeSpans is a derived run's tree read: its trace in start
// order, one row per span, the first obsdb.TreeTraceCap and one more
// (the trace holds more: RunTree.TraceTruncated).
const stockTreeSpans = traceSpans + " LIMIT ?"

// treeChildRows is the rows whose ParentRunID is one of the runs the
// condition parents selects on weft_runs — idx_parent_run's narrowing,
// then the runs' merged columns.
func treeChildRows(parents string, cut runsCut) string {
	return treeRowColumns + "RunId IN (" + treeChildIDs(parents) + ")" + treeRowOrder(cut)
}

// treeCalledRows is the rows whose ParentRunID is one of n calls of one
// trace; its binds the calls, then the trace.
func treeCalledRows(n int, cut runsCut) string {
	return treeRowColumns + "RunId IN (SELECT RunId FROM weft_runs WHERE ParentRunID IN (" + placeholders(n) + "))" +
		" GROUP BY RunId HAVING max(IsRun) = 1 AND max(TraceID) = ?" + cut.over("max(LastSeen)") + " ORDER BY started, RunId"
}

// treeChildIDs is treeChildRows' narrowing: the ids of the rows whose
// ParentRunID is one of the runs parents selects, on idx_parent_run.
func treeChildIDs(parents string) string {
	return "SELECT RunId FROM weft_runs WHERE ParentRunID != '' AND ParentRunID IN (SELECT RunId FROM weft_runs WHERE " + parents + ")"
}

// placeholders is n comma-separated binds.
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// anys is ids as bind arguments.
func anys(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// metaOf decodes a grouped row's metadata as a run row's (MetaOf
// over the stored attributes): TreeQuery.Meta's scope reads it.
func metaOf(stored string) (map[string]string, error) {
	if stored == "" {
		return nil, nil
	}
	var attrs map[string]any
	if err := unmarshalAttrs([]byte(stored), &attrs); err != nil {
		return nil, fmt.Errorf("meta column: %w", err)
	}
	return obsdb.MetaOf(attrs), nil
}

// treeRunRows reads one of the tree's row statements: the runs, and
// beside each its newest LastSeen (the cut's column).
func (d *DB) treeRunRows(ctx context.Context, q string, args ...any) ([]obsdb.TreeRun, []time.Time, error) {
	rs, err := d.conn.Query(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.TreeRun
	var seens []time.Time
	now := time.Now()
	for rs.Next() {
		var r obsdb.TreeRun
		var failed, finished, rootEnded bool
		var seen time.Time
		var meta string
		if err := rs.Scan(&r.ID, &r.ParentRunID, &r.PublicID, &meta, &r.Started, &failed, &finished, &rootEnded, &seen); err != nil {
			return nil, nil, err
		}
		if r.Meta, err = metaOf(meta); err != nil {
			return nil, nil, err
		}
		r.Started = timeOf(r.Started)
		r.Status = obsdb.DeriveStatus(failed, finished || rootEnded, timeOf(seen), now)
		out = append(out, r)
		seens = append(seens, seen)
	}
	return out, seens, rs.Err()
}

// treeSpans reads the members' spans (obsdb.TreeReadIDs: under a scope
// the visible ones alone): the run's and its id-rule rows' by one
// subquery when the read takes every row that subquery names — no
// scope, and every row of the id rule's shape a member — else by
// literal lists alone; every other member by a literal list (idChunk
// ids a statement, the first chunk in the subquery's statement), each
// statement in start order and capped at obsdb.TreeSpanCap + 1, merged
// in that order when there is more than one.
func (d *DB) treeSpans(ctx context.Context, q obsdb.TreeQuery, parents map[string]string, rows []obsdb.TreeRun, cut runsCut) ([]obsdb.Span, error) {
	ids := obsdb.TreeReadIDs(q, parents, rows)
	read := make(map[string]bool, len(ids))
	for _, id := range ids {
		read[id] = true
	}
	useRule := !q.Scoped()
	byRule := map[string]bool{}
	if useRule {
		byRule[q.RunID] = true
		for _, r := range rows {
			if obsdb.TreeChildID(q.RunID, r.ID) {
				byRule[r.ID] = true
				useRule = useRule && read[r.ID]
			}
		}
	}
	if !useRule {
		byRule = map[string]bool{}
	}
	var others []string
	for _, id := range ids {
		if !byRule[id] {
			others = append(others, id)
		}
	}
	var out []obsdb.Span
	merged := false
	if useRule {
		n := 0
		if len(others) > 0 {
			n = idChunk(others)
		}
		stmt, args := treeSpansByIDRule(cut), treeIDArgs(q.RunID)
		if n > 0 {
			stmt += " OR RunId IN (" + placeholders(n) + ")"
			args = append(args, anys(others[:n])...)
		}
		var err error
		if out, err = d.querySpans(ctx, stmt+")"+treeSpanOrder, append(args, caps.TreeSpan+1)...); err != nil {
			return nil, err
		}
		others = others[n:]
		merged = len(others) > 0
	} else {
		merged = len(others) > idChunk(others)
	}
	for rest := others; len(rest) > 0; {
		k := idChunk(rest)
		more, err := d.querySpans(ctx, "SELECT "+spanColumns+" FROM otel_traces WHERE RunId IN ("+placeholders(k)+")"+
			treeSpanOrder, append(anys(rest[:k]), caps.TreeSpan+1)...)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
		rest = rest[k:]
	}
	if merged {
		slices.SortStableFunc(out, obsdb.CompareSpans)
		out = out[:min(len(out), caps.TreeSpan+1)]
	}
	return out, nil
}

// traceSpans is a trace's spans in start order, one row per span.
const traceSpans = "SELECT " + spanColumns + " FROM otel_traces WHERE TraceId = ?" + spanDedup

// idChunk is how many of ids one statement binds: the ids bind as
// literals into the query text, which the server caps (max_query_size,
// 256 KiB by default) — fillCounts' rule, at most 1000 ids and 64 KiB.
func idChunk(ids []string) int {
	n, size := 0, 0
	for n < len(ids) && n < 1000 && (n == 0 || size+len(ids[n]) < 64<<10) {
		size += len(ids[n])
		n++
	}
	return n
}

// ChildRuns is obsdb.TreeReader's: the parents' children, merged rows
// (FINAL) narrowed by primary key to the runs some row of which names
// one of the parents — idx_parent_run (0020) skips the granules none
// does — one statement per idChunk of parent ids, grouped in Go; the
// counts filled as Run's children are. Each statement reads at most
// what is left of obsdb.ChildRunsCap and one more, the one more
// answering obsdb.ErrChildRunsCapped.
func (d *DB) ChildRuns(ctx context.Context, parentIDs []string) (_ map[string][]obsdb.RunRow, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	out := map[string][]obsdb.RunRow{}
	now := time.Now()
	left := caps.ChildRuns
	cut := d.runsCut(ctx)
	calls, err := turns.Asked(ctx, links{d, now, cut}, parentIDs)
	if err != nil {
		return nil, err
	}
	names := slices.Clone(parentIDs)
	for _, c := range calls {
		names = append(names, c.ID)
	}
	chunks := 0
	for ids := names; len(ids) > 0; chunks++ {
		n := idChunk(ids)
		args := make([]any, 0, 2*n+1)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		args = append(args, args...)
		args = append(args, left+1)
		rows, err := d.queryRunRows(ctx, now, childRunsSQL(n, cut)+" LIMIT ?", args...)
		if err != nil {
			return nil, err
		}
		if len(rows) > left {
			return nil, obsdb.ErrChildRunsCapped
		}
		left -= len(rows)
		if err := d.finish(ctx, rowPtrs(rows), now, cut); err != nil {
			return nil, err
		}
		for _, r := range rows {
			if slices.Contains(parentIDs, r.ParentRunID) { // else a call of that id in another trace started it
				out[r.ParentRunID] = append(out[r.ParentRunID], r)
			}
		}
		ids = ids[n:]
	}
	if len(calls) > 0 && chunks > 1 {
		for _, rows := range out { // one parent's ids may be in two chunks
			slices.SortFunc(rows, func(a, b obsdb.RunRow) int {
				return cmp.Or(a.Started.Compare(b.Started), strings.Compare(a.ID, b.ID))
			})
		}
	}
	return out, nil
}

// childRunsSQL is ChildRuns' statement for n parent ids (bound twice:
// the narrowing, then the merged rows' equality), in
// RunDetail.Children's order; cut the retention cut (DB.runsCut).
func childRunsSQL(n int, cut runsCut) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", n), ",")
	return "SELECT " + runFinalColumns + " FROM weft_runs FINAL WHERE " +
		"RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE r.ParentRunID IN (" + placeholders + ")) " +
		"AND ParentRunID IN (" + placeholders + ") AND ParentRunID != '' AND IsRun = 1" + cut.where() + " ORDER BY Started, RunId"
}

// RunSpans' two statements: by the run row's trace and run id, and by
// run id alone.
const (
	runSpansByTrace = "SELECT " + spanColumns + " FROM otel_traces WHERE TraceId = ? AND RunId = ?" + spanDedup
	runSpansByRun   = "SELECT " + spanColumns + " FROM otel_traces WHERE RunId = ?" + spanDedup
)

// runTrace is runExists answering the run row's trace id too ("" when
// the row names none). ErrNotFound for a run with no row.
func (d *DB) runTrace(ctx context.Context, runID string) (string, error) {
	var n uint64
	var trace string
	if err := d.conn.QueryRow(ctx,
		`SELECT countIf(IsRun = 1), max(TraceID) FROM weft_runs WHERE RunId = ?`, runID).Scan(&n, &trace); err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	return trace, nil
}

// runLastSeen is runExists answering the run's newest LastSeen (the
// retention cut's column). ErrNotFound for a run with no row.
func (d *DB) runLastSeen(ctx context.Context, runID string) (time.Time, error) {
	var n uint64
	var seen time.Time
	if err := d.conn.QueryRow(ctx,
		`SELECT countIf(IsRun = 1), max(LastSeen) FROM weft_runs WHERE RunId = ?`, runID).Scan(&n, &seen); err != nil {
		return time.Time{}, err
	}
	if n == 0 {
		return time.Time{}, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	return seen, nil
}

// Trace returns any trace's spans — weft and non-weft alike (the
// polyglot promise). An unknown trace id returns no rows and no error,
// like the SQLite backend.
func (d *DB) Trace(ctx context.Context, traceID string) (_ []obsdb.Span, err error) {
	if err := d.checkOpen(); err != nil {
		return nil, err
	}
	defer d.closedErr(&err)
	return d.querySpans(ctx, "SELECT "+spanColumns+" FROM otel_traces WHERE TraceId = ?"+
		spanDedup, traceID)
}

// traceColumns is Traces' outer select over traceInner's groups.
const traceColumns = `TraceId, StartNs, EndNs, SpanCount, Failed, HasRoot, RootSpanId, RootName, Svc, RunIds`

// Traces groups otel_traces by TraceId (obsdb.DB.Traces), every column
// an aggregate over the trace's span rows — idempotent under a retried
// batch's duplicate rows (uniqExact counts each SpanId once; argMin,
// min, max and groupUniqArray ignore a repeat) — and filters the groups,
// never the rows: a trace's Start is min(Timestamp) over all its spans.
// Times bind as integer nanoseconds (Runs' reason: a positional
// time.Time renders at Seconds scale).
func (d *DB) Traces(ctx context.Context, q obsdb.TraceQuery) (_ obsdb.TracePage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.TracePage{}, err
	}
	defer d.closedErr(&err)
	inner, args := traceInner(q)
	conds := []string{"1=1"}
	if q.Service != "" {
		conds = append(conds, "SvcHits > 0")
	}
	if q.PublicID != "" {
		conds = append(conds, "Foreign = 0")
	}
	if q.NotRun {
		conds = append(conds, "GenAIHits > 0", "WeftHits = 0",
			"TraceId NOT IN ("+notRunDerivedTraces+")")
	}
	if !q.Since.IsZero() {
		conds = append(conds, "StartNs >= ?")
		args = append(args, q.Since.UnixNano())
	}
	if !q.Until.IsZero() {
		conds = append(conds, "StartNs < ?")
		args = append(args, q.Until.UnixNano())
	}
	where := strings.Join(conds, " AND ")
	var total uint64
	if err := d.conn.QueryRow(ctx, "SELECT count() FROM ("+inner+") WHERE "+where, args...).Scan(&total); err != nil {
		return obsdb.TracePage{}, err
	}
	pageArgs := append([]any{}, args...)
	if !q.Before.IsZero() {
		ns := q.Before.UnixNano()
		if q.BeforeID != "" {
			where += " AND (StartNs < ? OR (StartNs = ? AND TraceId < ?))"
			pageArgs = append(pageArgs, ns, ns, q.BeforeID)
		} else {
			where += " AND StartNs < ?"
			pageArgs = append(pageArgs, ns)
		}
	}
	// WITH TIES, capped at MaxTies past the limit: Runs' paging rule.
	limit := obsdb.LimitOf(q.Limit)
	sql := "SELECT " + traceColumns + " FROM (SELECT * FROM (" + inner + ") WHERE " + where +
		" ORDER BY StartNs DESC LIMIT ? WITH TIES) ORDER BY StartNs DESC, TraceId DESC LIMIT ?"
	pageArgs = append(pageArgs, limit, limit+obsdb.MaxTies)
	rs, err := d.conn.Query(ctx, sql, pageArgs...)
	if err != nil {
		return obsdb.TracePage{}, err
	}
	defer func() { _ = rs.Close() }()
	page := obsdb.TracePage{Total: int(total)}
	for rs.Next() {
		var r obsdb.TraceRow
		var start, end int64
		var count uint64
		var failed, hasRoot uint8
		var rootID, rootName string
		if err := rs.Scan(&r.TraceID, &start, &end, &count, &failed, &hasRoot,
			&rootID, &rootName, &r.Service, &r.RunIDs); err != nil {
			return obsdb.TracePage{}, err
		}
		r.Start, r.End = timeOf(time.Unix(0, start)), timeOf(time.Unix(0, end))
		r.SpanCount, r.Error = int(count), failed == 1
		if hasRoot == 1 {
			r.Root = &obsdb.TraceRoot{SpanID: rootID, Name: rootName}
		}
		if len(r.RunIDs) == 0 {
			r.RunIDs = nil
		}
		page.Traces = append(page.Traces, r)
	}
	if err := rs.Err(); err != nil {
		return obsdb.TracePage{}, err
	}
	if err := d.fillDerivedTraceRuns(ctx, page.Traces); err != nil {
		return obsdb.TracePage{}, err
	}
	if len(page.Traces) >= limit {
		end := page.Traces[len(page.Traces)-1]
		page.NextBefore, page.NextBeforeID = &end.Start, end.TraceID
	}
	return page, nil
}

// fillDerivedTraceRuns adds to each trace row the runs derived from its
// stock GenAI spans (weft's record contract §9): no span names them by run id,
// so they are read by their ids' trace prefix (a primary-key range per trace),
// merged into RunIDs sorted, each once.
func (d *DB) fillDerivedTraceRuns(ctx context.Context, rows []obsdb.TraceRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	byID := make(map[string]*obsdb.TraceRow, len(rows))
	for i := range rows {
		ids[i] = rows[i].TraceID
		byID[rows[i].TraceID] = &rows[i]
	}
	// By id prefix (obsdb.StockRunPrefix): weft_runs' primary key, one
	// key range per trace — a TraceID filter would scan the table.
	conds := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, t := range ids {
		conds[i] = "startsWith(RunId, ?)"
		args[i] = obsdb.StockRunPrefix(t)
	}
	rs, err := d.conn.Query(ctx, derivedTraceRunsSQL(conds), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rs.Close() }()
	touched := map[*obsdb.TraceRow]bool{}
	for rs.Next() {
		var trace, run string
		if err := rs.Scan(&trace, &run); err != nil {
			return err
		}
		if r := byID[trace]; r != nil && !slices.Contains(r.RunIDs, run) {
			r.RunIDs = append(r.RunIDs, run)
			touched[r] = true
		}
	}
	for r := range touched {
		slices.Sort(r.RunIDs)
	}
	return rs.Err()
}

// traceNarrowing is one of traceInner's narrowing subqueries: the traces
// holding a span that satisfies cond (over the alias t), bounded by
// since when set — a trace that starts at or after since has every span
// there, so the superset holds and the read stays inside the window.
func traceNarrowing(cond string, since time.Time, args ...any) (string, []any) {
	sub := "SELECT t.TraceId FROM otel_traces AS t WHERE " + cond
	if !since.IsZero() {
		sub += " AND t.Timestamp >= fromUnixTimestamp64Nano(toInt64(?))"
		args = append(args, since.UnixNano())
	}
	return sub, args
}

// notRunNarrowing is TraceQuery.NotRun's narrowing condition: a stock
// GenAI span (chStockOp over the alias t).
var notRunNarrowing = strings.ReplaceAll(chStockOp, "SpanAttributes", "t.SpanAttributes")

// notRunDerivedTraces is the traces derived runs exist for, from their
// ids (otel-<trace>-<span>): the 'otel-' key range of weft_runs alone,
// never a scan for TraceID (TraceQuery.NotRun's outer condition).
const notRunDerivedTraces = `SELECT substring(RunId, 6, 32) FROM weft_runs WHERE startsWith(RunId, 'otel-') AND Derived = 1`

// derivedTraceRunsSQL is the trace list's read of its traces' derived
// runs: one id-prefix condition per trace (conds), ORed — a key range
// each.
func derivedTraceRunsSQL(conds []string) string {
	return `SELECT DISTINCT TraceID, RunId FROM weft_runs
		WHERE (` + strings.Join(conds, " OR ") + `) AND Derived = 1 ORDER BY TraceID, RunId`
}

// chStockOp is obsdb.StockCandidate's operation rule over an
// otel_traces row: no weft.run.id, gen_ai.operation.name one of the
// three, or, without it, the span name's prefix.
const chStockOp = `(RunId = '' AND (SpanAttributes['gen_ai.operation.name'] IN ('invoke_agent', 'chat', 'execute_tool')
	OR (SpanAttributes['gen_ai.operation.name'] = '' AND (startsWith(SpanName, 'invoke_agent')
		OR startsWith(SpanName, 'execute_tool') OR SpanName = 'chat' OR startsWith(SpanName, 'chat ')))))`

// traceInner is the grouped trace list with its bind arguments, in text
// order: the select list's two filter counts first, then the narrowing.
// Each filter also narrows the scan to the traces holding a span that
// could satisfy it (a superset: a trace that starts at or after Since
// has a span that does; one every span of which carries the public id
// has one that does), so a filtered list reads those traces by the
// TraceId bloom index instead of grouping the table. The aliases differ
// from every column name: ClickHouse aliases are query-global
// (runsInner's note).
func traceInner(q obsdb.TraceQuery) (string, []any) {
	const first = "(Timestamp, SpanId)"
	cols := []string{
		"TraceId",
		"min(toUnixTimestamp64Nano(Timestamp)) AS StartNs",
		"max(toUnixTimestamp64Nano(Timestamp) + toInt64(Duration)) AS EndNs",
		"uniqExact(SpanId) AS SpanCount",
		"countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR')) > 0 AS Failed",
		"countIf(ParentSpanId = '') > 0 AS HasRoot",
		"argMinIf(SpanId, " + first + ", ParentSpanId = '') AS RootSpanId",
		"toString(argMinIf(SpanName, " + first + ", ParentSpanId = '')) AS RootName",
		"toString(if(HasRoot, argMinIf(ServiceName, " + first + ", ParentSpanId = ''), argMin(ServiceName, " + first + "))) AS Svc",
		"arraySort(groupUniqArrayIf(toString(RunId), RunId != '' AND SpanAttributes['gen_ai.operation.name'] != 'execute_tool' AND SpanAttributes['weft.layer.kind'] != 'tool')) AS RunIds",
	}
	var args, narrowArgs []any
	var narrow []string
	// A narrowing subquery reads the spans that could satisfy its filter;
	// with Since, only those at or after it — a trace that starts at or
	// after Since has every span there, so the superset holds and no
	// subquery scans older spans.
	narrowBy := func(cond string, condArgs ...any) {
		sub, subArgs := traceNarrowing(cond, q.Since, condArgs...)
		narrow = append(narrow, "TraceId IN ("+sub+")")
		narrowArgs = append(narrowArgs, subArgs...)
	}
	if q.Service != "" {
		cols = append(cols, "countIf(ServiceName = ?) AS SvcHits")
		args = append(args, q.Service)
		narrowBy("t.ServiceName = ?", q.Service)
	}
	if q.NotRun {
		// GenAI spans, no weft run (TraceQuery.NotRun); the derived rows
		// are the outer condition's (notRunDerivedTraces).
		cols = append(cols, "countIf("+chStockOp+") AS GenAIHits", "countIf(RunId != '') AS WeftHits")
		narrowBy(notRunNarrowing)
	}
	if q.PublicID != "" {
		cols = append(cols, "countIf(PublicId != ?) AS Foreign")
		args = append(args, q.PublicID)
		narrowBy("t.PublicId = ?", q.PublicID)
	}
	if !q.Since.IsZero() {
		narrow = append(narrow, "TraceId IN (SELECT t.TraceId FROM otel_traces AS t WHERE t.Timestamp >= fromUnixTimestamp64Nano(toInt64(?)))")
		narrowArgs = append(narrowArgs, q.Since.UnixNano())
	}
	if q.IDPrefix != "" {
		// TraceQuery.IDPrefix: bytes, no wildcard, no case folding.
		narrow = append(narrow, "startsWith(TraceId, ?)")
		narrowArgs = append(narrowArgs, q.IDPrefix)
	}
	for _, k := range slices.Sorted(maps.Keys(q.Meta)) {
		// A span carrying the pair (exact, not a superset: the filter is
		// this narrowing).
		narrowBy("mapContains(t.SpanAttributes, ?) AND t.SpanAttributes[?] = ?", k, k, q.Meta[k])
	}
	sql := "SELECT " + strings.Join(cols, ", ") + " FROM otel_traces"
	if len(narrow) > 0 {
		sql += " WHERE " + strings.Join(narrow, " AND ")
	}
	return sql + " GROUP BY TraceId", append(args, narrowArgs...)
}

// spanDedup makes the span reads idempotent on (trace, span) — the
// promise doc.go makes and obsdb/sqlite keeps with INSERT OR IGNORE.
// otel_traces is a plain MergeTree (a replacing key would collapse
// non-weft spans), so a retried batch's duplicates are removed at
// read: span rows are immutable by construction, so LIMIT 1 BY on the
// identity pair is exact and never hides a real second version.
const spanDedup = " ORDER BY Timestamp, SpanId LIMIT 1 BY TraceId, SpanId"

func (d *DB) querySpans(ctx context.Context, sql string, args ...any) ([]obsdb.Span, error) {
	rs, err := d.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	var out []obsdb.Span
	for rs.Next() {
		var s obsdb.Span
		var res, attrs map[string]string
		var dur uint64
		var kind, code string
		var evT []time.Time
		var evN []string
		var evA []map[string]string
		var weftAttrs, weftEvents, weftRes string
		if err := rs.Scan(&s.Start, &s.TraceID, &s.SpanID, &s.ParentSpanID, &s.Name,
			&kind, &s.Service, &res, &attrs, &dur, &code, &s.StatusMessage,
			&evT, &evN, &evA, &weftAttrs, &weftEvents, &weftRes); err != nil {
			return nil, err
		}
		s.Kind = spanKindInt(kind)
		s.StatusCode = statusCodeInt(code)
		s.Start, s.End = timeOf(s.Start), timeOf(s.Start.Add(time.Duration(dur)))
		s.Attrs = attrsFromJSONOrMap(weftAttrs, attrs)
		s.Resource = attrsFromJSONOrMap(weftRes, res)
		s.Events = eventsFromJSONOrNested(weftEvents, evT, evN, evA)
		out = append(out, s)
	}
	return out, rs.Err()
}

// attrsFromJSONOrMap restores attributes: the weft JSON column when this
// package wrote the row (typed values survive), the collector's map
// columns otherwise (string values — what a stock collector stored).
func attrsFromJSONOrMap(js string, m map[string]string) map[string]any {
	if js != "" {
		var attrs map[string]any
		if err := unmarshalAttrs([]byte(js), &attrs); err == nil {
			return attrs
		}
	}
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// eventsFromJSONOrNested restores span events: the weft JSON column
// when this package wrote the row — decoded through unmarshalAttrs, so
// an int64 event attribute survives as int64 exactly as on the
// top-level Attrs (plain json.Unmarshal would produce
// float64) — and the collector's nested
// arrays otherwise (string values, what a stock collector stored).
func eventsFromJSONOrNested(js string, times []time.Time, names []string, attrs []map[string]string) []obsdb.SpanEvent {
	if js != "" {
		// obsdb.SpanEvent's fields carry the wire keys Time/Name/Attrs.
		var events []obsdb.SpanEvent
		if err := unmarshalAttrs([]byte(js), &events); err == nil && len(events) > 0 {
			for i := range events {
				events[i].Time = events[i].Time.UTC()
			}
			return events
		}
	}
	if len(times) == 0 {
		return nil
	}
	out := make([]obsdb.SpanEvent, len(times))
	for i := range times {
		var a map[string]any
		if i < len(attrs) && len(attrs[i]) > 0 {
			a = make(map[string]any, len(attrs[i]))
			for k, v := range attrs[i] {
				a[k] = v
			}
		}
		out[i] = obsdb.SpanEvent{Time: timeOf(times[i]), Name: names[i], Attrs: a}
	}
	return out
}

// timeOf reads a span or record time column: the Unix epoch is what a
// zero time.Time — OTLP's "unknown" — was stored as (DateTime64 cannot
// hold year 1), and reads back as the zero time, as the SQLite backend
// returns it.
func timeOf(t time.Time) time.Time {
	if t.UnixNano() == 0 {
		return time.Time{}
	}
	return t.UTC()
}

func (d *DB) runExists(ctx context.Context, runID string) error {
	var n uint64
	err := d.conn.QueryRow(ctx,
		`SELECT count() FROM weft_runs WHERE RunId = ? AND IsRun = 1`, runID).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: run %s", obsdb.ErrNotFound, runID)
	}
	return nil
}

func (d *DB) ResolvePublicID(ctx context.Context, publicID string) (key obsdb.SessionKey, err error) {
	if err := d.checkOpen(); err != nil {
		return key, err
	}
	if publicID == "" { // "" is no public id: the runs without one are nobody's
		return key, fmt.Errorf("%w: empty public id", obsdb.ErrNotFound)
	}
	defer d.closedErr(&err)
	// The RunId IN (...) narrows FINAL to the runs that carry the id, by
	// primary key (Session's and Run's rule) — without it every
	// resolution merged the whole table.
	err = d.conn.QueryRow(ctx,
		`SELECT Namespace, SessionID FROM weft_runs FINAL
		WHERE RunId IN (SELECT r.RunId FROM weft_runs AS r WHERE r.PublicID = ?)
			AND PublicID = ? AND SessionID != '' AND IsRun = 1`+d.runsCut(ctx).where()+` ORDER BY Turn DESC, Started DESC, RunId DESC LIMIT 1`,
		publicID, publicID).Scan(&key.Namespace, &key.ID)
	if errors.Is(err, sql.ErrNoRows) { // a session whose every message was dropped has its events alone
		err = d.conn.QueryRow(ctx,
			`SELECT Namespace, SessionId FROM weft_session_events WHERE PublicId = ? ORDER BY Time DESC LIMIT 1`,
			publicID).Scan(&key.Namespace, &key.ID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return key, fmt.Errorf("%w: public id %s", obsdb.ErrNotFound, publicID)
	}
	return key, err
}

// contractKeys is the read-side copy of obsdb's record/span contract —
// the attribute keys obsdb.MetaOf excludes from a run row's metadata.
// The SQL filter needs them inside the database; MetaOf itself stays
// the one implementation (applied to every row on read), and
// TestContractKeys pins the copy to MetaOf's behaviour key by key.
var contractKeys = []string{
	"weft.run.id", "weft.parent.run.id", "weft.parent.call.id",
	"weft.session.id", "weft.session.namespace", "weft.session.public_id", "weft.turn", "gen_ai.agent.name",
	"weft.record", "weft.event.type", "weft.event.pos", "weft.delta.pos",
	"weft.messages.index", "weft.step.index", "weft.tool.seq",
	"weft.forked_from",
	"weft.messages.count", "weft.messages.input", "weft.content",
	"weft.content.truncated_bytes", "weft.version", "weft.manifest.hash",
	"weft.run.steps", "weft.run.pending", "weft.run.stop_reason",
	"weft.stop.raw", "weft.model.tool_calls", "weft.tool.approved",
	"weft.tool.pending", "weft.tool.result_bytes", "weft.metadata.dropped",
	"weft.override.hash",
	"gen_ai.operation.name", "gen_ai.provider.name", "gen_ai.request.model",
	"gen_ai.response.finish_reasons", "gen_ai.usage.input_tokens",
	"gen_ai.usage.output_tokens", "gen_ai.usage.cache_read.input_tokens",
	"gen_ai.usage.cache_creation.input_tokens", "gen_ai.usage.reasoning.output_tokens",
	"gen_ai.tool.name", "gen_ai.tool.call.id", "gen_ai.conversation.id",
	"session.id", "user.id", "error.type",
	// weft's ADR 0028 (migration 0004's tuple; 0001's and 0003's end above).
	"weft.request.index", "weft.prompt.index", "weft.tools.index",
	"weft.system.hash", "weft.catalog.hash", "weft.attempt.index",
	"weft.instructions.hash", "weft.messages.reason", "weft.messages.from_seq",
	"weft.messages.to_seq", "weft.compaction.hash", "weft.compaction.scope",
	// The step timing and the answering model, the same restatement of 0004.
	"gen_ai.response.model", "weft.stream", "weft.ttft_ms", "weft.latency_ms",
	// The attempt span's retry-after ask and the experiment
	// fingerprint's fields, the same restatement of 0004.
	"weft.attempt.retry_after_ms",
	"weft.override.instructions", "weft.override.max_steps",
	"weft.override.parallelism", "weft.override.params", "weft.override.park_all_except",
	"weft.override.park_on", "weft.override.thinking", "weft.override.tool_choice",
	"weft.override.tools",
	// weft's ADR 0028 §12: the raw record's position (migration 0005's
	// restatement of the logs view).
	"weft.raw.index",
	// What ended the run, the run row's stopped_by and
	// cancel_cause columns (migration 0011's restatement of both views).
	"weft.run.stopped_by", "weft.cancel.cause",
	// What the core emitted, the run row's events_emitted and
	// messages_emitted columns (migration 0013's restatement of the
	// traces view; span attributes only, so the logs view keeps 0011's).
	"weft.run.events", "weft.run.messages",
	// A destination's loss count on run_start / run_finish
	// (ingest health; migration 0014's restatement of the logs view).
	"weft.records.dropped",
	// The run row's problem counters and the call's badges
	// (migration 0015's restatement of both views).
	"weft.run.denied", "weft.tool.truncated_bytes", "weft.tool.input_error",
	"weft.panic.layer",
	// A fallback layer's attempt, the fallbacks counter's key
	// (migration 0017's restatement of the traces view; a span
	// attribute only, so the logs view keeps 0015's).
	"weft.attempt.layer",
	// A RETRY's count and budget, the run's observer panics
	// (migration 0018's restatement of both views).
	"weft.tool.retry", "weft.tool.retry_budget", "weft.tap.panics",
	// The approval link — the run row's resumed_from, a resume's
	// decisions per parked call, a denied call's span marks (migration
	// 0019's restatement of both views).
	"weft.resumed_from", "weft.resume.calls", "weft.tool.denied", "weft.tool.denied_kind",
	// The slog bridge's count — on the heartbeat (the logs view)
	// and a run's invoke_agent span (the traces view) — the logs route's
	// hint, never metadata (migration 0021's restatement of both views).
	"weft.logs.bridged",
	// The cards' facts — attempt, tool and run span attributes
	// (migration 0022's restatement of both views).
	"weft.attempt.wait_ms", "http.response.status_code", "weft.tool.pending.source",
	"weft.tool.timeout_ms", "weft.tool.queue_ms", "weft.subagent.pending", "weft.output.submitted",
	// The caller link of a run started on a tool call that is
	// no Subagent child — the run row's CallerRunID / CallerCallID
	// (migration 0023's restatement of both views).
	"weft.caller.run.id", "weft.caller.call.id",
	// weft/thread's summarizer chat spans' role, a span
	// attribute (migration 0024's restatement of the traces view).
	"weft.chat.role",
	// An approved call's provenance, span
	// attributes on execute_tool (the same restatement).
	"weft.tool.approved_by", "weft.grant.id",
	// The onion recorded — a tool layer's decisions on
	// execute_tool and a development detail layer span's names, span
	// attributes (migration 0029's restatement of the traces view).
	"weft.tool.denied_by", "weft.tool.error_masked", "weft.tool.args_repaired",
	"weft.layer.name", "weft.layer.kind", "weft.layer.index",
	// The tool's Origin on execute_tool (migration 0030's
	// restatement of the traces view).
	"weft.tool.origin",
	// A caller link from another process (core.WithCaller),
	// beside weft.caller.* — the run row's caller columns stay empty
	// (migration 0032's restatement of both views).
	"weft.caller.remote",
	// An attempt's give-up reason and an
	// Output run's type name (migration 0033's restatement of both
	// views).
	"weft.attempt.giveup_reason", "weft.output.type",
}

// unmarshalAttrs decodes a JSON column keeping integral numbers as
// int64, so a stored attribute map equals the OTLP-decoded one (plain
// json.Unmarshal would turn every number into float64) — the same rule
// the SQLite backend applies.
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
