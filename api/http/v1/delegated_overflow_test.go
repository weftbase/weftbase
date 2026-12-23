package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// TestDelegatedOverflow (U14-fix): a session delegating more sessions
// than a document lists. The rows stop at delegatedCap with
// delegated_more, but the delegated figures are the whole tree's — the
// direct level paged whole, a deeper level read once (Parents IN) —
// so the cost stays known over every one of them, never over the
// listed hundred alone. The lead turn's caller_linked rows are the
// oldest callerLinkedCap, in start order, with caller_linked_more.
// Past delegatedTreeCap the figures are not known and the reason says
// why.
func TestDelegatedOverflow(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/overflow.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedRun(t, db, "s_lead-t1", "", "s_lead", "", nil)
	const n = delegatedCap + 5
	for i := range n {
		id := fmt.Sprintf("s_c%03d", i)
		seedRun(t, db, id+"-t1", "", id, "", map[string]any{
			"weft.session.parent": "s_lead", "weft.session.parent_call": fmt.Sprintf("d%d", i),
		})
	}
	// The lead's tools each run another agent too: a caller link.
	for i := range callerLinkedCap + 5 {
		seedRun(t, db, fmt.Sprintf("r_n%03d", i), "", "s_lead", "", map[string]any{
			"weft.caller.run.id": "s_lead-t1", "weft.caller.call.id": fmt.Sprintf("n%d", i),
		})
	}
	seedRun(t, db, "s_g-t1", "", "s_g", "", map[string]any{
		"weft.session.parent": "s_c000", "weft.session.parent_call": "g1",
	})
	srv := New(DB(db))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	type sessionDocBody struct {
		Delegated     []struct{ ID string } `json:"delegated"`
		DelegatedMore bool                  `json:"delegated_more"`
		TreeUsage     core.Usage            `json:"delegated_sessions_usage"`
		CostUSD       *float64              `json:"delegated_sessions_cost_usd"`
		CostKnown     bool                  `json:"delegated_sessions_cost_known"`
		CostReason    string                `json:"delegated_sessions_cost_reason"`
	}
	var doc sessionDocBody
	getUntil(t, ts, "/v1/sessions/s_lead", &doc, func() bool { return true })
	if len(doc.Delegated) != delegatedCap || !doc.DelegatedMore {
		t.Errorf("delegated rows = %d, more %v; want %d and more", len(doc.Delegated), doc.DelegatedMore, delegatedCap)
	}
	if doc.TreeUsage.InputTokens != n+1 || !doc.CostKnown || doc.CostUSD == nil || *doc.CostUSD != 0 || strings.Contains(doc.CostReason, "too many") {
		t.Errorf("delegated figures: usage %+v, cost %v known %v reason %q; want %d in (every delegated session, the grandchild too), $0 known",
			doc.TreeUsage, doc.CostUSD, doc.CostKnown, doc.CostReason, n+1)
	}

	var run struct {
		CallerLinked     []struct{ ID string } `json:"caller_linked"`
		CallerLinkedMore bool                  `json:"caller_linked_more"`
	}
	getUntil(t, ts, "/v1/runs/s_lead-t1", &run, func() bool { return true })
	if len(run.CallerLinked) != callerLinkedCap || !run.CallerLinkedMore ||
		run.CallerLinked[0].ID != "r_n000" || run.CallerLinked[callerLinkedCap-1].ID != fmt.Sprintf("r_n%03d", callerLinkedCap-1) {
		t.Errorf("caller_linked = %d rows (more %v); want the oldest %d in start order, r_n000 first", len(run.CallerLinked), run.CallerLinkedMore, callerLinkedCap)
	}

	// The tree cap: past delegatedTreeCap sessions the figures are not
	// known, the reason names the cap.
	for i := range delegatedTreeCap {
		id := fmt.Sprintf("s_x%03d", i)
		seedRun(t, db, id+"-t1", "", id, "", map[string]any{
			"weft.session.parent": "s_c001",
		})
	}
	var capped sessionDocBody
	getUntil(t, ts, "/v1/sessions/s_lead", &capped, func() bool { return true })
	wantCap := fmt.Sprintf("too many to price at read time; delegated_sessions_usage counts the first %d sessions", delegatedTreeCap)
	if capped.CostKnown || capped.CostUSD != nil || !strings.Contains(capped.CostReason, wantCap) {
		t.Errorf("past the tree cap: cost %v known %v reason %q; want unknown, the cap named and the usage a floor (%q)", capped.CostUSD, capped.CostKnown, capped.CostReason, wantCap)
	}
	if capped.TreeUsage.InputTokens != delegatedTreeCap {
		t.Errorf("past the tree cap: delegated usage %+v, want the first %d sessions' (the floor the reason names)", capped.TreeUsage, delegatedTreeCap)
	}

	// A level that cannot be read: the figures are not known, the
	// reason names the level and says the usage stops above it.
	fsrv := New(DB(failDeepSessions{DB: db, root: "s_lead"}))
	t.Cleanup(func() { _ = fsrv.Close() })
	fts := httptest.NewServer(fsrv.Handler())
	t.Cleanup(fts.Close)
	var failed sessionDocBody
	getUntil(t, fts, "/v1/sessions/s_lead", &failed, func() bool { return true })
	wantFail := "the sessions delegated 2 level(s) under this one could not be read; delegated_sessions_usage stops at the levels read"
	if failed.CostKnown || failed.CostUSD != nil || !strings.Contains(failed.CostReason, wantFail) {
		t.Errorf("a failed level: cost %v known %v reason %q; want unknown, %q", failed.CostUSD, failed.CostKnown, failed.CostReason, wantFail)
	}
	if failed.TreeUsage.InputTokens != n {
		t.Errorf("a failed level: delegated usage %+v, want the direct level's %d alone", failed.TreeUsage, n)
	}
}

// countRuns counts the Runs reads a page makes.
type countRuns struct {
	obsdb.DB
	n *atomic.Int64
}

func (c countRuns) Runs(ctx context.Context, q obsdb.RunQuery) (obsdb.RunPage, error) {
	c.n.Add(1)
	return c.DB.Runs(ctx, q)
}

// TestSessionCostReadsNoRuns: a session, its delegated tree and a list
// are priced from the store's own count of each session, however many
// runs they hold: no page of runs is read for it.
func TestSessionCostReadsNoRuns(t *testing.T) {
	for _, c := range []struct{ sessions, turns int }{{400, 30}, {1, 10_001}} {
		t.Run(fmt.Sprintf("%d of %d turns", c.sessions, c.turns), func(t *testing.T) { delegatedWide(t, c.sessions, c.turns) })
	}
}

func delegatedWide(t *testing.T, sessions, turns int) {
	db, err := sqlite.Open(t.TempDir() + "/wide.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedRun(t, db, "s_lead-t1", "", "s_lead", "", nil)
	now := time.Now().UTC().Add(-time.Hour)
	var recs []obsdb.Record
	for i := range sessions {
		sid := fmt.Sprintf("s_w%03d", i)
		for k := 1; k <= turns; k++ {
			id := fmt.Sprintf("%s-t%d", sid, k)
			at := now.Add(time.Duration(i*turns+k) * time.Millisecond)
			attrs := func(ev string, pos int64) map[string]any {
				return map[string]any{"weft.record": "event", "weft.run.id": id, "gen_ai.agent.name": "acme-support",
					"weft.session.id": sid, "weft.turn": int64(k), "weft.session.parent": "s_lead",
					"weft.event.type": ev, "weft.event.pos": pos}
			}
			recs = append(recs,
				obsdb.Record{Time: at, EventName: "weft.event", Severity: 9, Service: "svc", Attrs: attrs("run_start", 0),
					Body: `{"type":"run_start","id":"` + id + `","model":{"provider":"wefttest","name":"script"},"agent":"acme-support"}`},
				obsdb.Record{Time: at, EventName: "weft.event", Severity: 9, Service: "svc", Attrs: attrs("run_finish", 1),
					Body: `{"type":"run_finish","run_id":"` + id + `","usage":{"input_tokens":1,"output_tokens":1},"steps":1}`})
		}
	}
	if err := db.Write(context.Background(), obsdb.Batch{Records: recs}); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	srv := New(DB(countRuns{DB: db, n: &reads}))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	type row struct {
		ID        string `json:"session_id"`
		CostKnown bool   `json:"cost_known"`
	}
	var doc struct {
		Delegated []row      `json:"delegated"`
		TreeUsage core.Usage `json:"delegated_sessions_usage"`
		CostKnown bool       `json:"delegated_sessions_cost_known"`
	}
	getUntil(t, ts, "/v1/sessions/s_lead", &doc, func() bool { return true })
	if !doc.CostKnown || doc.TreeUsage.InputTokens != int64(sessions*turns) {
		t.Errorf("delegated figures = usage %+v known %v; want %d in, known", doc.TreeUsage, doc.CostKnown, sessions*turns)
	}
	var list struct {
		Sessions []row `json:"sessions"`
	}
	getUntil(t, ts, "/v1/sessions", &list, func() bool { return true })
	for _, rows := range [][]row{doc.Delegated, list.Sessions} {
		if len(rows) < min(sessions, 50) {
			t.Fatalf("%d rows, want %d", len(rows), min(sessions, 50))
		}
		for _, d := range rows {
			if !d.CostKnown {
				t.Errorf("session %s: cost unknown", d.ID)
			}
		}
	}
	if got := reads.Load(); got != 0 {
		t.Errorf("%d pages of runs read", got)
	}
}

// failDeepSessions fails every delegated read below root's own level.
type failDeepSessions struct {
	obsdb.DB
	root string
}

func (f failDeepSessions) Sessions(ctx context.Context, q obsdb.SessionQuery) (obsdb.SessionPage, error) {
	if len(q.Parents) > 0 && !slices.Equal(q.Parents, []obsdb.SessionKey{{ID: f.root}}) {
		return obsdb.SessionPage{}, errors.New("deep level unreadable")
	}
	return f.DB.Sessions(ctx, q)
}

// TestDelegatedCache (U14-fix2): delegated_sessions_cache is kept from
// each delegated session's own cost, never from the summed usage — one
// session with a cache split and one without read not_reported, though
// the sum carries a split; only an all-exact set reads exact.
func TestDelegatedCache(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/cache.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// A real model's turns (seedRun's scripted model reads exact $0
	// whatever its usage): one with a cache split, one without.
	at := time.Now().UTC()
	turn := func(session, parent string, cached int) {
		t.Helper()
		run := session + "-t1"
		attrs := func(evType string, pos int64) map[string]any {
			a := map[string]any{"weft.record": "event", "weft.run.id": run, "gen_ai.agent.name": "acme-support",
				"weft.session.id": session, "weft.turn": "1", "weft.event.type": evType, "weft.event.pos": pos}
			if parent != "" {
				a["weft.session.parent"] = parent
			}
			return a
		}
		rec := func(evType string, pos int64, body string) obsdb.Record {
			return obsdb.Record{Time: at.Add(time.Duration(pos) * time.Millisecond), EventName: "weft.event", Severity: 9,
				Body: body, Service: "svc", Attrs: attrs(evType, pos), Resource: map[string]any{"service.name": "svc"}}
		}
		if err := db.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{
			rec("run_start", 0, `{"type":"run_start","id":"`+run+`","model":{"provider":"openai","name":"gpt-5"},"agent":"acme-support"}`),
			rec("run_finish", 1, fmt.Sprintf(`{"type":"run_finish","run_id":%q,"usage":{"input_tokens":10,"output_tokens":1,"cached_input_tokens":%d},"steps":1}`, run, cached)),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	turn("s_mixed", "", 0)
	turn("s_exact", "s_mixed", 4)
	turn("s_plain", "s_mixed", 0)
	turn("s_clean", "", 0)
	turn("s_e2", "s_clean", 4)
	srv := New(DB(db))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	type body struct {
		Delegated []struct{ ID, Cache string } `json:"delegated"`
		TreeUsage core.Usage                   `json:"delegated_sessions_usage"`
		Cache     string                       `json:"delegated_sessions_cache"`
	}
	var mixed body
	getUntil(t, ts, "/v1/sessions/s_mixed", &mixed, func() bool { return true })
	if len(mixed.Delegated) != 2 || mixed.TreeUsage.CachedInputTokens != 4 || mixed.Cache != cacheNotReported {
		t.Errorf("one exact, one not_reported: rows %+v, usage %+v, cache %q; want 2 rows, the split summed, %q",
			mixed.Delegated, mixed.TreeUsage, mixed.Cache, cacheNotReported)
	}
	var clean body
	getUntil(t, ts, "/v1/sessions/s_clean", &clean, func() bool { return true })
	if clean.Cache != cacheExact {
		t.Errorf("every delegated session exact: cache %q, want %q", clean.Cache, cacheExact)
	}
}
