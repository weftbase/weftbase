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
		Delegated      []struct{ ID string } `json:"delegated"`
		DelegatedMore  bool                  `json:"delegated_more"`
		DelegatedUsage core.Usage            `json:"delegated_usage"`
		CostUSD        *float64              `json:"delegated_sessions_cost_usd"`
		CostKnown      bool                  `json:"delegated_sessions_cost_known"`
		CostReason     string                `json:"delegated_sessions_cost_reason"`
	}
	var doc sessionDocBody
	getUntil(t, ts, "/v1/sessions/s_lead", &doc, func() bool { return true })
	if len(doc.Delegated) != delegatedCap || !doc.DelegatedMore {
		t.Errorf("delegated rows = %d, more %v; want %d and more", len(doc.Delegated), doc.DelegatedMore, delegatedCap)
	}
	if doc.DelegatedUsage.InputTokens != n+1 || !doc.CostKnown || doc.CostUSD == nil || *doc.CostUSD != 0 || strings.Contains(doc.CostReason, "too many") {
		t.Errorf("delegated figures: usage %+v, cost %v known %v reason %q; want %d in (every delegated session, the grandchild too), $0 known",
			doc.DelegatedUsage, doc.CostUSD, doc.CostKnown, doc.CostReason, n+1)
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
	wantCap := fmt.Sprintf("too many to price at read time; delegated_usage counts the first %d sessions", delegatedTreeCap)
	if capped.CostKnown || capped.CostUSD != nil || !strings.Contains(capped.CostReason, wantCap) {
		t.Errorf("past the tree cap: cost %v known %v reason %q; want unknown, the cap named and the usage a floor (%q)", capped.CostUSD, capped.CostKnown, capped.CostReason, wantCap)
	}
	if capped.DelegatedUsage.InputTokens != delegatedTreeCap {
		t.Errorf("past the tree cap: delegated usage %+v, want the first %d sessions' (the floor the reason names)", capped.DelegatedUsage, delegatedTreeCap)
	}

	// A level that cannot be read: the figures are not known, the
	// reason names the level and says the usage stops above it.
	fsrv := New(DB(failDeepSessions{DB: db, root: "s_lead"}))
	t.Cleanup(func() { _ = fsrv.Close() })
	fts := httptest.NewServer(fsrv.Handler())
	t.Cleanup(fts.Close)
	var failed sessionDocBody
	getUntil(t, fts, "/v1/sessions/s_lead", &failed, func() bool { return true })
	wantFail := "the sessions delegated 2 level(s) under this one could not be read; delegated_usage stops at the levels read"
	if failed.CostKnown || failed.CostUSD != nil || !strings.Contains(failed.CostReason, wantFail) {
		t.Errorf("a failed level: cost %v known %v reason %q; want unknown, %q", failed.CostUSD, failed.CostKnown, failed.CostReason, wantFail)
	}
	if failed.DelegatedUsage.InputTokens != n {
		t.Errorf("a failed level: delegated usage %+v, want the direct level's %d alone", failed.DelegatedUsage, n)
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

// TestDelegatedReadsPerLevel (P9-pre-go-fix): a session document prices
// its delegated tree with one Runs read per level (RunQuery.Sessions),
// never one per delegated session — a hundred and five sessions and a
// grandchild cost a handful of reads, the figures what they were.
func TestDelegatedReadsPerLevel(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/levels.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedRun(t, db, "s_lead-t1", "", "s_lead", "", nil)
	const n = delegatedCap + 5
	for i := range n {
		id := fmt.Sprintf("s_c%03d", i)
		seedRun(t, db, id+"-t1", "", id, "", map[string]any{"weft.session.parent": "s_lead"})
	}
	seedRun(t, db, "s_g-t1", "", "s_g", "", map[string]any{"weft.session.parent": "s_c000"})
	var reads atomic.Int64
	srv := New(DB(countRuns{DB: db, n: &reads}))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	var doc struct {
		DelegatedUsage core.Usage `json:"delegated_usage"`
		CostKnown      bool       `json:"delegated_sessions_cost_known"`
	}
	reads.Store(0)
	getUntil(t, ts, "/v1/sessions/s_lead", &doc, func() bool { return true })
	if doc.DelegatedUsage.InputTokens != n+1 || !doc.CostKnown {
		t.Errorf("delegated figures = %+v known %v, want %d in, known", doc.DelegatedUsage, doc.CostKnown, n+1)
	}
	if got := reads.Load(); got > 10 {
		t.Errorf("GET /v1/sessions/s_lead made %d Runs reads; want a few per tree level, not one per delegated session (%d)", got, n+1)
	}
	// P9-pre-go-fix2: a level past one batch's budget. 400 sessions × 30
	// turns, 12,000 runs: 8 batches of 50 × 1,500 runs, 4 pages each
	// (33 reads with the lead's own walk). 50 × 210, 10,500 runs in one
	// batch: past the bound on its first page's Total, then two halves
	// of 5,250 (11 pages each) — 23 reads of the level's budget of 40.
	t.Run("a level past one batch", func(t *testing.T) { delegatedWide(t, 400, 30, 40) })
	t.Run("an overflowing batch halves", func(t *testing.T) { delegatedWide(t, 50, 210, 50) })
	// P9-pre-go-fix3: a session of exactly 10,000 runs is whole, never
	// "more than 10000" (its 20th page reads the count out: no 21st);
	// the lead's walk, the level read, 20 pages.
	t.Run("exactly 10,000 runs is known", func(t *testing.T) { delegatedWide(t, 1, sessionCostPages*500, 25) })
	// P9-pre-go-fix3: every session past the bound. The reads stay in
	// sessionCosts' budget — 20 pages a batch and 20 for the halvings,
	// not 20 a session — and every session answers unknown.
	t.Run("every session past the bound", func(t *testing.T) {
		for _, n := range []int{50, 500} {
			delegatedHuge(t, n, int64(sessionCostReads(n)))
		}
	})
}

// hugeRuns answers every RunQuery.Sessions read as if each session
// held sessionCostPages × 500 + 1 runs: a Total past the bound, a full
// page of 500 and a cursor on every page.
type hugeRuns struct {
	obsdb.DB
	n *atomic.Int64
}

func (h hugeRuns) Runs(ctx context.Context, q obsdb.RunQuery) (obsdb.RunPage, error) {
	h.n.Add(1)
	if len(q.Sessions) == 0 {
		return h.DB.Runs(ctx, q)
	}
	at := time.Now().Add(-time.Hour)
	page := obsdb.RunPage{Total: len(q.Sessions) * (sessionCostPages*500 + 1), NextBefore: &at, NextBeforeID: "x"}
	for i := range 500 {
		key := q.Sessions[i%len(q.Sessions)]
		page.Runs = append(page.Runs, obsdb.RunRow{ID: fmt.Sprintf("%s-t%d", key.ID, i), SessionID: key.ID, Started: at, LastSeen: at})
	}
	return page, nil
}

// delegatedHuge prices n delegated sessions every one past the bound:
// at most maxReads Runs reads, every session unknown.
func delegatedHuge(t *testing.T, n int, maxReads int64) {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/huge.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var reads atomic.Int64
	srv := New(DB(hugeRuns{DB: db, n: &reads}))
	t.Cleanup(func() { _ = srv.Close() })
	keys := make([]obsdb.SessionKey, n)
	for i := range keys {
		keys[i] = obsdb.SessionKey{ID: fmt.Sprintf("s_h%03d", i)}
	}
	out := srv.sessionCosts(context.Background(), keys)
	if got := reads.Load(); got > maxReads {
		t.Errorf("%d sessions past the bound: %d Runs reads, want at most %d (the call's budget)", n, got, maxReads)
	}
	if len(out) != n {
		t.Fatalf("%d sessions priced, want every one of %d", len(out), n)
	}
	// P9-pre-go-fix4: the budget's reason names the pages the budget
	// read — 20 per batch and 20 more — never "more than 20".
	wantBudget := fmt.Sprintf("(%d pages of 500 read)", sessionCostReads(n))
	for _, id := range keys {
		c, ok := out[id]
		if !ok || c.known || c.badge != costUnknown || c.reason == "" {
			t.Errorf("session %s: %+v; want unknown with a reason", id, c)
		}
		if strings.Contains(c.reason, "pages of 500") && !strings.Contains(c.reason, wantBudget) {
			t.Errorf("session %s: reason %q, want the budget's figure %q", id, c.reason, wantBudget)
		}
	}
}

// shrinkingRuns answers a session's runs as a store that held 1,500
// runs when the first page was read and lost 500 of the runs that page
// returned before the second (a concurrent delete): pages of 500 under
// a cursor, the first counting 1,500, every later one 1,000 — so after
// two pages the runs read (1,000) reach the fresh count while a third
// page of 500 is still unread.
type shrinkingRuns struct {
	obsdb.DB
	n *atomic.Int64
}

func (s shrinkingRuns) Runs(ctx context.Context, q obsdb.RunQuery) (obsdb.RunPage, error) {
	s.n.Add(1)
	key := q.Session
	if len(q.Sessions) > 0 {
		key = q.Sessions[0]
	}
	page := 0
	if !q.Before.IsZero() {
		_, _ = fmt.Sscanf(q.BeforeID, "p%d", &page)
	}
	out := obsdb.RunPage{Total: 1000}
	if page == 0 {
		out.Total = 1500
	}
	if page >= 3 {
		return out, nil
	}
	at := time.Now().Add(-time.Duration(page+1) * time.Hour)
	for i := range 500 {
		out.Runs = append(out.Runs, obsdb.RunRow{ID: fmt.Sprintf("%s-p%d-%d", key.ID, page, i), SessionID: key.ID, Started: at, LastSeen: at})
	}
	cursor := fmt.Sprintf("p%d", page+1)
	out.NextBefore, out.NextBeforeID = &at, cursor
	return out, nil
}

// TestSessionCostSurvivesADeleteBetweenPages (P9-pre-go-fix4): the walk
// ends on the cursor or an empty page, never on a count that fell
// between pages: sessionCost reads all three pages (1,500 runs, then
// the empty fourth) and sessionCosts' batch reads them too, where a
// "read ≥ Total" end would have stopped after two and priced the
// session as known without its last 500 runs. The count only decides
// at the bound (exactly 10,000 runs known: TestDelegatedReadsPerLevel).
func TestSessionCostSurvivesADeleteBetweenPages(t *testing.T) {
	db, err := sqlite.Open(t.TempDir() + "/shrink.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var reads atomic.Int64
	srv := New(DB(shrinkingRuns{DB: db, n: &reads}))
	t.Cleanup(func() { _ = srv.Close() })
	_, _, runs := srv.sessionCost(context.Background(), obsdb.SessionKey{ID: "s_shrink"})
	if len(runs) != 1500 || reads.Load() != 4 {
		t.Errorf("sessionCost read %d runs in %d reads; want 1,500 in 4 (three pages, then the empty one)", len(runs), reads.Load())
	}
	reads.Store(0)
	out := srv.sessionCosts(context.Background(), []obsdb.SessionKey{{ID: "s_shrink"}})
	if _, ok := out[obsdb.SessionKey{ID: "s_shrink"}]; !ok || reads.Load() != 4 {
		t.Errorf("sessionCosts: %v in %d reads; want an answer after 4 reads", out, reads.Load())
	}
}

// delegatedWide (P9-pre-go-fix2): a level of sessions delegated
// sessions of turns turns each prices every session known — the level
// read in batches (sessionCostBatch), each within sessionCostPages × 500
// runs, a batch past it halved — and the Runs reads stay at most
// maxReads: a few per batch, never one per session.
func delegatedWide(t *testing.T, sessions, turns int, maxReads int64) {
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
	var doc struct {
		Delegated []struct {
			ID        string `json:"id"`
			CostKnown bool   `json:"cost_known"`
		} `json:"delegated"`
		DelegatedUsage core.Usage `json:"delegated_usage"`
		CostKnown      bool       `json:"delegated_sessions_cost_known"`
		CostReason     string     `json:"delegated_sessions_cost_reason"`
	}
	reads.Store(0)
	getUntil(t, ts, "/v1/sessions/s_lead", &doc, func() bool { return true })
	if !doc.CostKnown || doc.DelegatedUsage.InputTokens != int64(sessions*turns) {
		t.Errorf("delegated figures = usage %+v known %v reason %q; want %d in, known", doc.DelegatedUsage, doc.CostKnown, doc.CostReason, sessions*turns)
	}
	if len(doc.Delegated) == 0 {
		t.Fatal("no delegated rows")
	}
	for _, d := range doc.Delegated {
		if !d.CostKnown {
			t.Errorf("delegated session %s: cost unknown; want every session of the level priced", d.ID)
		}
	}
	if got := reads.Load(); got > maxReads {
		t.Errorf("GET /v1/sessions/s_lead made %d Runs reads; want a few per batch, not one per session (%d)", got, sessions)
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
		Delegated      []struct{ ID, Cache string } `json:"delegated"`
		DelegatedUsage core.Usage                   `json:"delegated_usage"`
		Cache          string                       `json:"delegated_sessions_cache"`
	}
	var mixed body
	getUntil(t, ts, "/v1/sessions/s_mixed", &mixed, func() bool { return true })
	if len(mixed.Delegated) != 2 || mixed.DelegatedUsage.CachedInputTokens != 4 || mixed.Cache != cacheNotReported {
		t.Errorf("one exact, one not_reported: rows %+v, usage %+v, cache %q; want 2 rows, the split summed, %q",
			mixed.Delegated, mixed.DelegatedUsage, mixed.Cache, cacheNotReported)
	}
	var clean body
	getUntil(t, ts, "/v1/sessions/s_clean", &clean, func() bool { return true })
	if clean.Cache != cacheExact {
		t.Errorf("every delegated session exact: cache %q, want %q", clean.Cache, cacheExact)
	}
}
