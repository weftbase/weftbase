package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/internal/turns"
)

// queryPlan is EXPLAIN QUERY PLAN's detail column, joined.
func queryPlan(t *testing.T, d *DB, q string, args ...any) string {
	t.Helper()
	rs, err := d.reads.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rs.Close() }()
	var plan []string
	for rs.Next() {
		var id, parent, notused int
		var detail string
		if err := rs.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "; ")
}

func planDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db.(*DB)
}

// runListSQL is Runs' two statements over runWhere: the count and the
// first page.
func runListSQL(q obsdb.RunQuery) (count, page string, args []any) {
	where, args := runWhere(q, time.Now(), turns.Names{Run: q.ParentRunID}, turns.Names{Run: q.CallerRunID})
	return `SELECT COUNT(*) FROM runs WHERE ` + where,
		`SELECT run_id FROM runs WHERE ` + where + runOrder(q) + ` LIMIT 50`, args
}

// TestRunListsUseTheirIndexes: each run list is
// planned on the index made for it (migration 0014), never a scan of
// runs or of every top-level run:
//
//   - the public id's list and a session's runs on the
//     partial indexes runs_public and runs_session_turns (0021: a session's
//     runs by start, its own-turn rule a filter) — runWhere
//     states their own condition (<> ”) beside the equality, without
//     which sqlite never uses a partial index (both were once
//     planned on runs_started, every top-level run walked);
//   - the all-runs list (all=1) in runs_all's order, no temp B-tree;
//   - the top-level list in runs_started's whole order (run_id
//     included), no temp B-tree;
//   - the live backfill's LastSeenAfter window on runs_last_seen, the
//     page too: runOrder spells its order +started_ns so runs_all's
//     order cannot win, and the few matches sort in a temp B-tree (the
//     page once walked runs_all, testing every row
//     until the LIMIT filled).
//   - not under a public id or session equality: runOrder
//     keeps the plain spelling there and runs_public /
//     runs_session_started narrow the read, each in its order under a
//     parent equality (a session's runs with all=1 on
//     runs_session_turns, in its order too); with all=1 runs_public leads with parent_run_id before
//     started_ns, so the matches of one public id sort in a
//     temp B-tree whichever spelling (pinned on the index only).
//
// The status filter, honestly: statusExpr's CASE takes a bind parameter
// (the interrupted cutoff), so no index serves it as such. runWhere
// adds the condition each status implies where an index can use it —
// failed: failed = 1, the partial index runs_failed (top-level, under
// the parent equality it leads with) and runs_failed_all (0015, the
// all-runs page's whole order over the failed rows alone); running:
// last_seen_ns >= cutoff, runs_last_seen (the all-runs page through
// runOrder's +started_ns as for LastSeenAfter; the top-level running
// list stays on runs_started, testing the CASE per row in order). succeeded and interrupted are
// most rows and imply nothing narrower: their lists walk the order
// index (runs_all / runs_started) and test the CASE per row — no
// covering index helps a CASE over four columns, and their counts read
// every candidate row (pinned below so a change is seen). Tag (meta)
// filters scan through json_each; there is no tag table.
func TestRunListsUseTheirIndexes(t *testing.T) {
	d := planDB(t)
	for _, c := range []struct {
		name      string
		q         obsdb.RunQuery
		count     string // "" = not pinned
		page      string
		noTempBy  bool // the page's order is the index's: no temp B-tree
		countScan bool // the count reads every row (pinned honestly)
		search    bool // the page is a SEARCH on its index (a range, not a walk)
	}{
		{name: "public id", q: obsdb.RunQuery{PublicID: "pub_1"}, count: "runs_public", page: "runs_public", noTempBy: true},
		{name: "public id, all", q: obsdb.RunQuery{PublicID: "pub_1", ParentRunID: "*"}, count: "runs_public", page: "runs_public"},
		{name: "session", q: obsdb.RunQuery{Session: obsdb.SessionKey{ID: "s_1"}}, count: "runs_sessions", page: "runs_session_started", noTempBy: true},
		{name: "all runs", q: obsdb.RunQuery{ParentRunID: "*"}, page: "runs_all", noTempBy: true},
		{name: "top-level", q: obsdb.RunQuery{}, count: "runs_started", page: "runs_started", noTempBy: true},
		{name: "last seen after", q: obsdb.RunQuery{ParentRunID: "*", LastSeenAfter: time.Now()}, count: "runs_last_seen", page: "runs_last_seen", search: true},
		{name: "failed", q: obsdb.RunQuery{Status: obsdb.StatusFailed}, count: "runs_failed", page: "runs_failed", noTempBy: true},
		{name: "failed, all", q: obsdb.RunQuery{Status: obsdb.StatusFailed, ParentRunID: "*"}, count: "runs_failed_all", page: "runs_failed_all", noTempBy: true},
		{name: "running, all", q: obsdb.RunQuery{Status: obsdb.StatusRunning, ParentRunID: "*"}, count: "runs_last_seen", page: "runs_last_seen", search: true},
		{name: "running", q: obsdb.RunQuery{Status: obsdb.StatusRunning}, count: "runs_started", page: "runs_started", noTempBy: true},
		{name: "public id, all, last seen after", q: obsdb.RunQuery{PublicID: "pub_1", ParentRunID: "*", LastSeenAfter: time.Now()}, count: "runs_public", page: "runs_public"},
		{name: "public id, last seen after", q: obsdb.RunQuery{PublicID: "pub_1", LastSeenAfter: time.Now()}, count: "runs_public", page: "runs_public", noTempBy: true},
		{name: "session, all, running", q: obsdb.RunQuery{Session: obsdb.SessionKey{ID: "s_1"}, ParentRunID: "*", Status: obsdb.StatusRunning}, count: "runs_session_turns", page: "runs_session_turns", noTempBy: true},
		{name: "session, running", q: obsdb.RunQuery{Session: obsdb.SessionKey{ID: "s_1"}, Status: obsdb.StatusRunning}, count: "runs_sessions", page: "runs_sessions", search: true},
		{name: "succeeded, all", q: obsdb.RunQuery{Status: obsdb.StatusSucceeded, ParentRunID: "*"}, page: "runs_all", countScan: true},
	} {
		count, page, args := runListSQL(c.q)
		cp, pp := queryPlan(t, d, count, args...), queryPlan(t, d, page, args...)
		if c.count != "" && !usesIndex(cp, c.count) {
			t.Errorf("%s: count plan = %s, want the %s index", c.name, cp, c.count)
		}
		if c.page != "" && !usesIndex(pp, c.page) {
			t.Errorf("%s: page plan = %s, want the %s index", c.name, pp, c.page)
		}
		if c.search && !strings.HasPrefix(pp, "SEARCH runs USING INDEX "+c.page+" (") {
			t.Errorf("%s: page plan = %s, want a SEARCH on %s", c.name, pp, c.page)
		}
		if c.noTempBy && strings.Contains(pp, "TEMP B-TREE") {
			t.Errorf("%s: page plan = %s, want the index's order (no temp B-tree)", c.name, pp)
		}
		if c.countScan && cp != "SCAN runs" {
			t.Errorf("%s: count plan = %s; the pin says it reads every row — update the doc above if an index now serves it", c.name, cp)
		}
	}
}

// usesIndex reports whether plan names index whole — runs_failed is not
// runs_failed_all.
func usesIndex(plan, index string) bool {
	for _, step := range strings.Split(plan, "; ") {
		if strings.Contains(step+" ", "INDEX "+index+" ") {
			return true
		}
	}
	return false
}

// TestSessionReadsUseTheirIndexes: a page of the session list groups the
// sessions' own runs on runs_sessions alone (it covers the statement),
// scoped to a public id on runs_public; and what a session or a page of
// them is folded from — its runs, its calls and the runs of their
// traces, its events, the sessions it started — is read by key, never by
// a scan.
func TestSessionReadsUseTheirIndexes(t *testing.T) {
	d := planDB(t)
	from, args := sessionKeysSQL(obsdb.SessionQuery{Limit: 50})
	if p := queryPlan(t, d, from, args...); p != "SCAN runs USING COVERING INDEX runs_sessions" {
		t.Errorf("session list plan = %s, want runs_sessions alone", p)
	}
	from, args = sessionKeysSQL(obsdb.SessionQuery{PublicID: "pub_1"})
	if p := queryPlan(t, d, from, args...); !usesIndex(p, "runs_public") {
		t.Errorf("session list scoped to a public id: plan = %s, want runs_public", p)
	}
	keys := []obsdb.SessionKey{{ID: "s_1"}, {Namespace: "acme", ID: "s_2"}}
	of, ofArgs := keysIn("namespace, session_id", keys)
	started, startedArgs := startedBy(keys)
	narrow := `SELECT ` + narrowColumns + ` FROM runs WHERE `
	ids := jsonList([]string{"a", "b"})
	steps := `[{"Trace": "t", "Run": "a", "From": 1, "To": 2}]`
	for _, c := range []struct {
		name, sql string
		args      []any
		index     string
	}{
		{"runs", narrow + of + ` AND session_id <> ''`, ofArgs, "runs_session_turns"},
		{"sessions started", narrow + started, startedArgs, "runs_session_parent"},
		{"runs of steps", narrow + traceRunsWhere, []any{steps}, "runs_trace (trace_id=? AND first_step>? AND first_step<?)"},
		{"events", `SELECT body FROM session_events WHERE ` + of, ofArgs, "session_events_turn"},
		{"calls", callsSQL(`run_id = w.value AND run_id <> ''`), []any{ids}, "spans_run"},
		{"what waits for a person", askingSQL, []any{1}, "session_events_asking"},
		{"calls of steps", callsSQL(traceCallsWhere), []any{steps}, "spans_step (trace_id=? AND step>? AND step<?)"},
		{"calls with a problem", callsSQL(problemCallsWhere), []any{steps}, "spans_problem (trace_id=? AND step>? AND step<?)"},
		{"a step's spans", stepSpansSQL, []any{steps}, "spans_run (run_id=? AND step>? AND step<?)"},
		{"a step's messages", stepMessagesSQL, []any{steps}, "records_step (run_id=? AND kind=? AND step>? AND step<?)"},
		{"a step's start", stepEventsSQL, []any{steps}, "records_step (run_id=? AND kind=? AND step>? AND step<?)"},
		{"a step's events", stepEventsSQL, []any{steps}, "records_key (run_id=? AND kind=? AND pos>? AND pos<?)"},
		{"what issues are read from", issueSpansSQL, []any{ids, ids}, "spans_issue (run_id=?)"},
		{"attempts beside a failed one", issueSpansSQL, []any{ids, ids}, "spans_attempt (trace_id=? AND parent_span_id=?)"},
		{"failed results", failedResultsSQL, []any{ids}, "records_failed (run_id=?)"},
		{"steered messages", steeredSQL, []any{ids}, "records_steered (run_id=?)"},
		{"transcripts", transcriptsSQL, []any{ids, ids}, "records_key"},
		{"call spans", `SELECT ` + spanColumns + ` FROM spans ` + callSpansOf, []any{ids, "t"}, "spans_run"},
		{"a turn's markers", `SELECT body FROM session_events WHERE namespace = ? AND session_id = ? AND turn_key = ?`, []any{"", "s_1", "t"}, "session_events_turn"},
	} {
		p := queryPlan(t, d, c.sql, c.args...)
		if !usesIndex(p, c.index) || strings.Contains(p, "SCAN runs") || strings.Contains(p, "SCAN spans") || strings.Contains(p, "SCAN session_events") {
			t.Errorf("%s: plan = %s, want %s and no scan", c.name, p, c.index)
		}
	}
	if p := queryPlan(t, d, `SELECT session_id FROM runs WHERE public_id = ? AND public_id <> '' AND session_id <> ''
		ORDER BY turn DESC, started_ns DESC, run_id DESC LIMIT 1`, "pub_1"); !usesIndex(p, "runs_public") {
		t.Errorf("ResolvePublicID plan = %s, want runs_public", p)
	}
}

// TestTracesWindowUsesSpansStart: the traces list's
// Since window — the count and the page alike — narrows on spans_start
// (0001), a SEARCH over the range, each candidate trace's group then
// read on spans_key; without a window the list is one scan in trace
// order, pinned so a change is seen.
func TestTracesWindowUsesSpansStart(t *testing.T) {
	d := planDB(t)
	group, having, args := traceGroup(obsdb.TraceQuery{Since: time.Now().Add(-time.Hour)})
	for _, q := range []string{
		`SELECT COUNT(*) FROM (` + group + having + `)`,
		group + having + ` ORDER BY MIN(start_ns) DESC, trace_id DESC LIMIT 50`,
	} {
		p := queryPlan(t, d, q, args...)
		if !strings.Contains(p, "SEARCH spans USING COVERING INDEX spans_start (start_ns>?)") ||
			!strings.Contains(p, "SEARCH spans USING INDEX spans_key (trace_id=?)") {
			t.Errorf("plan of %q = %s, want a SEARCH on spans_start for the window and the groups on spans_key", q, p)
		}
	}
	group, having, args = traceGroup(obsdb.TraceQuery{})
	if p := queryPlan(t, d, `SELECT COUNT(*) FROM (`+group+having+`)`, args...); strings.Contains(p, "spans_start") {
		t.Errorf("unwindowed count plan = %s; the pin says one scan in trace order — update the doc above", p)
	}
}

// TestResumedByUsesItsIndex: the run row's resumed_by is a
// correlated lookup per row read — the latest resumer by start time —
// planned on runs_resumed_from (0018) by its equality, never a scan of
// runs per listed row. The few resumers the equality finds are sorted.
func TestResumedByUsesItsIndex(t *testing.T) {
	d := planDB(t)
	plan := queryPlan(t, d, `SELECT run_id, `+resumedByColumn+` FROM runs WHERE run_id = ?`, "r_1")
	if !usesIndex(plan, "runs_resumed_from") {
		t.Errorf("resumed_by lookup does not use runs_resumed_from: %s", plan)
	}
	if strings.Contains(plan, "SCAN rb") {
		t.Errorf("resumed_by lookup scans runs: %s", plan)
	}
}

// TestRunSpansUseTheirIndexes: a run's spans
// are planned on the partial index spans_run (0001) — runSpansWhere
// states its condition (run_id <> ”) beside the equality, without
// which sqlite scanned the whole spans table and sorted it — and a run
// tree's one read (treeSpansSQL, GET /v1/runs/{id}/spans?tree=1) on
// spans_trace_start (0020): the trace in start order, no temp B-tree,
// each span's run row by runs_id. Trace and a derived run's
// spans read the same trace order.
func TestRunSpansUseTheirIndexes(t *testing.T) {
	d := planDB(t)
	if p := queryPlan(t, d, `SELECT `+spanColumns+` FROM spans WHERE `+runSpansWhere, "r_1"); !strings.HasPrefix(p, "SEARCH spans USING INDEX spans_run (run_id=?)") {
		t.Errorf("RunSpans plan = %s, want a SEARCH on spans_run", p)
	}
	// The tree is found from the rows — the recursive walk on
	// runs_started, the id rule's range and each row on runs_id — and
	// its spans read by run id on spans_run, never by trace.
	rows := queryPlan(t, d, treeRowsSQL, "r_1", "r_1/", "r_10", 10_001, `["m1.q1"]`, "t")
	if !strings.Contains(rows, "runs_started (parent_run_id=?)") ||
		!strings.Contains(rows, "runs_id (run_id>? AND run_id<?)") ||
		strings.Contains(rows, "SCAN r") || strings.Contains(rows, "SCAN runs") {
		t.Errorf("RunTreeSpans rows plan = %s, want runs_started for the walk, runs_id for the id rule, no scan of runs", rows)
	}
	tree := queryPlan(t, d, treeSpansSQL, `["r_1","r_1/0/c"]`, `["m1.q1"]`, "t", 10001)
	if !strings.Contains(tree, "SEARCH spans USING INDEX spans_run (run_id=?)") ||
		strings.Contains(tree, "SCAN spans") || strings.Contains(tree, "trace_id") {
		t.Errorf("RunTreeSpans spans plan = %s, want spans_run by run id, no scan, no trace read", tree)
	}
	if p := queryPlan(t, d, `SELECT `+spanColumns+` FROM spans WHERE trace_id = ? ORDER BY start_ns, span_id`, "t"); !strings.Contains(p, "spans_trace_start") || strings.Contains(p, "TEMP B-TREE") {
		t.Errorf("Trace plan = %s, want spans_trace_start's order", p)
	}
}

// TestChildRunsUseTheIndex: the runs list's children —
// a page's parents in one statement — are planned on runs_started
// (0014: parent_run_id leads it), never a scan of runs.
func TestChildRunsUseTheIndex(t *testing.T) {
	d := planDB(t)
	p := queryPlan(t, d, `SELECT run_id FROM runs WHERE `+childRunsWhere(3), "a", "b", "c")
	if !usesIndex(p, "runs_started") || strings.Contains(p, "SCAN runs") {
		t.Errorf("ChildRuns plan = %s, want runs_started, no scan", p)
	}
}

// TestIDPrefixIsAClosedRange: an id prefix bounds the
// primary-key range on both sides — at or after the prefix, before its
// successor (prefixEnd) — so a one-character prefix never walks every
// id above it; an all-0xFF prefix has no upper bound.
func TestIDPrefixIsAClosedRange(t *testing.T) {
	d := planDB(t)
	_, page, args := runListSQL(obsdb.RunQuery{IDPrefix: "1", ParentRunID: "*"})
	if pp := queryPlan(t, d, page, args...); !strings.Contains(pp, "run_id>? AND run_id<?") {
		t.Errorf("id prefix page plan = %s, want a closed run_id range", pp)
	}
	for p, want := range map[string]string{"1": "2", "1c0z": "1c0{", "a\xff": "b", "\xff\xff": ""} {
		got, ok := prefixEnd(p)
		if got != want || ok != (want != "") {
			t.Errorf("prefixEnd(%q) = %q, %v; want %q", p, got, ok, want)
		}
	}
}
