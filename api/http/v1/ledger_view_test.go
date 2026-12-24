package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	obsqlite "github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/store/sqlite"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/tenant/keys"
)

// The run views over a real ledger: how many times a page asks each
// store, and what a page answers when the control store fails.

// countingRunner counts the control store's reads and transactions,
// and fails every one of them while fail is set.
type countingRunner struct {
	store.Runner
	calls    atomic.Int64
	fail     atomic.Bool
	failRead atomic.Bool // the reads alone: what is written is kept
}

var errControlDown = errors.New("control store down (test)")

func (c *countingRunner) InTx(ctx context.Context, fn func(store.Tx) error) error {
	c.calls.Add(1)
	if c.fail.Load() {
		return errControlDown
	}
	return c.Runner.InTx(ctx, fn)
}

func (c *countingRunner) Read(ctx context.Context, fn func(store.Tx) error) error {
	c.calls.Add(1)
	if c.fail.Load() || c.failRead.Load() {
		return errControlDown
	}
	return c.Runner.Read(ctx, fn)
}

// runCountingDB counts the trace store's run reads, and fails its
// session reads while failSession is set.
type runCountingDB struct {
	obsdb.DB
	runs        atomic.Int64
	failSession atomic.Bool
}

func (c *runCountingDB) Session(ctx context.Context, key obsdb.SessionKey) (obsdb.SessionRow, error) {
	if c.failSession.Load() {
		return obsdb.SessionRow{}, errors.New("trace store down (test)")
	}
	return c.DB.Session(ctx, key)
}

func (c *runCountingDB) Turns(ctx context.Context, q obsdb.TurnQuery) (obsdb.TurnPage, error) {
	if c.failSession.Load() {
		return obsdb.TurnPage{}, errors.New("trace store down (test)")
	}
	return c.DB.Turns(ctx, q)
}

func (c *runCountingDB) Runs(ctx context.Context, q obsdb.RunQuery) (obsdb.RunPage, error) {
	c.runs.Add(1)
	return c.DB.Runs(ctx, q)
}

func (c *runCountingDB) Run(ctx context.Context, id string) (obsdb.RunDetail, error) {
	c.runs.Add(1)
	return c.DB.Run(ctx, id)
}

// The trace store's tree and aggregate reads, passed through (the
// children read the cost makes per page counts as a read).
func (c *runCountingDB) ChildRuns(ctx context.Context, parents []string) (map[string][]obsdb.RunRow, error) {
	c.runs.Add(1)
	return c.DB.(obsdb.TreeReader).ChildRuns(ctx, parents)
}

func (c *runCountingDB) RunTreeSpans(ctx context.Context, q obsdb.TreeQuery) (obsdb.RunTree, error) {
	return c.DB.(obsdb.TreeReader).RunTreeSpans(ctx, q)
}

func (c *runCountingDB) Stats(ctx context.Context, q obsdb.StatsQuery) (obsdb.StatsPage, error) {
	return c.DB.(obsdb.Aggregator).Stats(ctx, q)
}

func (c *runCountingDB) ErrorCounts(ctx context.Context, q obsdb.SearchQuery) ([]obsdb.ErrorCount, bool, error) {
	return c.DB.(obsdb.Aggregator).ErrorCounts(ctx, q)
}

func (c *runCountingDB) Search(ctx context.Context, q obsdb.SearchQuery) (obsdb.RunPage, error) {
	return c.DB.(obsdb.Searcher).Search(ctx, q)
}

func (c *runCountingDB) SessionEvents(ctx context.Context, q obsdb.SessionEventQuery) (obsdb.SessionEventPage, error) {
	return c.DB.(obsdb.SessionEventReader).SessionEvents(ctx, q)
}

type ledgerFixture struct {
	reg     *registry.Registry
	keys    *keys.Service
	srv     *Server
	control *countingRunner
	traces  *runCountingDB
	ledger  *sessions.Ledger
	q       *queue.Queue
	h       http.Handler
	s       tenant.Scope
	at      time.Time
}

func newLedgerFixture(t *testing.T, opts ...sessions.Option) *ledgerFixture {
	t.Helper()
	tdb, err := obsqlite.Open(filepath.Join(t.TempDir(), "traces.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tdb.Close() })
	return ledgerOver(t, tdb, opts...)
}

// ledgerOver is a fresh ledger beside the trace store tdb.
func ledgerOver(t testing.TB, tdb obsdb.DB, opts ...sessions.Option) *ledgerFixture {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &ledgerFixture{control: &countingRunner{Runner: db}, traces: &runCountingDB{DB: tdb}, s: tenant.Default(),
		at: time.Now().Add(-time.Hour).Truncate(time.Second)}
	log := events.New(f.control)
	reg := registry.New(f.control, log)
	f.q = queue.New(f.control)
	f.reg = reg
	f.ledger = sessions.New(f.control, log, reg, f.q, opts...)
	body := []byte(`{"weft":1,"agents":[{"name":"support"}]}`)
	if _, err := reg.RegisterIn(ctx, f.s, "sha256:aaa", "binary", []registry.AgentSpec{{Name: "support", Manifest: body, ManifestHash: registry.ManifestHash(body)}}); err != nil {
		t.Fatal(err)
	}
	f.keys = keys.New(f.control, log)
	f.srv = New(DB(f.traces), Ledger(f.ledger), Registry(reg), Keys(f.keys))
	f.h = f.srv.Handler()
	return f
}

// run dispatches the next queued item and ends it with ack, as the hub
// would.
func (f *ledgerFixture) run(t testing.TB, ack wire.Ack) string {
	t.Helper()
	return f.runWith(t, ack, nil)
}

// runWith is run with what happens before the run's end.
func (f *ledgerFixture) runWith(t testing.TB, ack wire.Ack, meanwhile func(id string)) string {
	t.Helper()
	ctx := context.Background()
	l, err := f.q.Claim(ctx, queue.ClaimFilter{Owner: "test"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := sessions.ItemRunID(l.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.control.InTx(ctx, func(tx store.Tx) error {
		if _, _, err := f.ledger.Prepare(tx, l.Scope, l.Payload, wire.NewCommandID(), "wk_test"); err != nil {
			return err
		}
		return f.ledger.Started(tx, l.Scope, runID)
	}); err != nil {
		t.Fatal(err)
	}
	if meanwhile != nil {
		meanwhile(runID)
	}
	if err := f.control.InTx(ctx, func(tx store.Tx) error {
		if err := f.ledger.Finished(tx, l.Scope, runID, ack); err != nil {
			return err
		}
		return f.q.Done(tx, l)
	}); err != nil {
		t.Fatal(err)
	}
	return runID
}

// trace writes a run's start to the trace store, as its worker's
// exporter would (a resume names the run it resumes).
func (f *ledgerFixture) trace(t *testing.T, id, resumedFrom string) {
	t.Helper()
	f.at = f.at.Add(time.Second)
	attrs := map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": "run_start", "weft.event.pos": int64(0),
		"gen_ai.agent.name": "support"}
	if resumedFrom != "" {
		attrs["weft.resumed_from"] = resumedFrom
	}
	rec := obsdb.Record{Time: f.at, EventName: "weft.event", TraceID: fmt.Sprintf("%032x", f.at.UnixNano()), SpanID: "0102030405060708",
		Severity: 9, Body: `{"type":"run_start","id":"` + id + `"}`, Service: "support", Attrs: attrs, Resource: map[string]any{"service.name": "support"}}
	if err := f.traces.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{rec}}); err != nil {
		t.Fatal(err)
	}
}

// chain admits a run, parks it on one call, decides it and runs the
// resume to its end: a chain of two runs, both traced.
func (f *ledgerFixture) chain(t *testing.T) (head, resume string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "refund"}}); err != nil {
		t.Fatal(err)
	}
	head = f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{"order":1}`)}}})
	page, err := f.ledger.Approvals(ctx, f.s, sessions.ApprovalQuery{RunID: head})
	if err != nil || len(page.Approvals) != 1 {
		t.Fatalf("approvals of %s = %+v, %v", head, page, err)
	}
	a := page.Approvals[0]
	decided, err := f.ledger.Decide(ctx, f.s, events.Actor{Kind: "operator", ID: "alice"}, a.ID, "approve", "", "", a.ArgsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	resume = f.run(t, wire.Ack{Status: wire.StatusSucceeded})
	if resume != decided.ResumedBy {
		t.Fatalf("ran %s, want the resume %s", resume, decided.ResumedBy)
	}
	f.trace(t, head, "")
	f.trace(t, resume, head)
	return head, resume
}

func (f *ledgerFixture) get(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// A 50-row page of 2-run chains asks each store a bounded number of
// times, not a few per row.
func TestChainPageReadsAreBounded(t *testing.T) {
	f := newLedgerFixture(t)
	const chains = 50
	for range chains {
		f.chain(t)
	}
	f.control.calls.Store(0)
	f.traces.runs.Store(0)
	code, page := f.get(t, "/v1/runs?limit=50")
	rows, _ := page["runs"].([]any)
	if code != http.StatusOK || len(rows) != chains {
		t.Fatalf("GET /v1/runs: %d, %d rows; want %d", code, len(rows), chains)
	}
	for _, r := range rows {
		ch, _ := r.(map[string]any)["chain"].(map[string]any)
		if runs, _ := ch["runs"].([]any); len(runs) != 2 {
			t.Fatalf("a row without its chain of two: %v", r)
		}
	}
	// The trace store: the page, then one read for the chains' other
	// runs. The control store: the page's ledger rows with their
	// chains, the approvals, the registry (versions, placements).
	control, traces := f.control.calls.Load(), f.traces.runs.Load()
	t.Logf("a %d-row page: %d control-store reads, %d trace-store run reads", chains, control, traces)
	if traces > 4 || control > 8 {
		t.Errorf("a %d-row page made %d trace and %d control reads; want a bound that does not grow with the rows", chains, traces, control)
	}
}

// The statistics count the window's runs by status without a page of
// whole rows: those cost seconds at 10,000 sessions.
func TestStatsReadNoRunPages(t *testing.T) {
	f := newLedgerFixture(t)
	f.chain(t)
	f.traces.runs.Store(0)
	for _, by := range []string{"total", "agent"} {
		if code, page := f.get(t, "/v1/stats?by="+by); code != http.StatusOK {
			t.Fatalf("by=%s: %d %v", by, code, page)
		}
		if n := f.traces.runs.Load(); n != 0 {
			t.Errorf("by=%s read %d pages of runs, want none", by, n)
		}
	}
}

// A control store that cannot be read is never guessed around: the
// run views answer 503 unavailable rather than the trace store's word.
func TestControlStoreDownIsUnavailable(t *testing.T) {
	f := newLedgerFixture(t)
	head, _ := f.chain(t)
	ctx := context.Background()
	queued, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "wait"}})
	if err != nil {
		t.Fatal(err)
	}
	f.control.fail.Store(true)
	for _, path := range []string{
		"/v1/runs",
		"/v1/runs?status=queued",
		"/v1/runs/" + head,
		"/v1/runs/" + queued.ID,
		"/v1/stats?by=total",
	} {
		code, body := f.get(t, path)
		e, _ := body["error"].(map[string]any)
		if code != http.StatusServiceUnavailable || e["code"] != "unavailable" {
			t.Errorf("GET %s with the control store down: %d %v, want 503 unavailable", path, code, body)
		}
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest("DELETE", "/v1/runs/"+head, nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("DELETE with the control store down: %d %s", rec.Code, rec.Body)
	}
	f.control.fail.Store(false)
	if code, doc := f.get(t, "/v1/runs/"+head); code != 200 || doc["chain"] == nil {
		t.Errorf("after the store is back: %d %v", code, doc)
	}
}

// What was written is answered as written, though the names and labels
// around it cannot be read after it.
func TestAWriteIsAnsweredWithoutItsReads(t *testing.T) {
	f := newLedgerFixture(t)
	post := func(path, body string, want int) map[string]any {
		t.Helper()
		f.control.failRead.Store(true)
		defer f.control.failRead.Store(false)
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		var doc map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != want {
			t.Errorf("POST %s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		return doc
	}
	vs, err := f.reg.Versions(context.Background(), f.s, "support")
	if err != nil {
		t.Fatal(err)
	}
	if doc := post("/v1/agents/support/labels/prod", `{"version":"`+vs[0].ID+`"}`, http.StatusOK); doc["id"] != vs[0].ID || fmt.Sprint(doc["labels"]) != "[prod]" {
		t.Errorf("the labelled version = %v", doc)
	}
	if doc := post("/v1/runs", `{"agent":"support","input":{"prompt":"hi"}}`, http.StatusAccepted); doc["status"] != "queued" {
		t.Errorf("the admitted run = %v", doc)
	}
	head := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	as, err := f.ledger.RunApprovals(context.Background(), f.s, head)
	if err != nil {
		t.Fatal(err)
	}
	a := as[head][0]
	if doc := post("/v1/approvals/"+a.ID+"/decision", `{"decision":"approve","args_sha256":"`+a.ArgsSHA256+`"}`, http.StatusOK); doc["status"] != "approved" || doc["resumed_by"] == "" {
		t.Errorf("the decided approval = %v", doc)
	} else if doc := post("/v1/runs/"+fmt.Sprint(doc["resumed_by"])+"/cancel", `{}`, http.StatusAccepted); doc["status"] != "cancelled" {
		t.Errorf("the cancelled run = %v", doc)
	}
}

// Each run-state conflict has its own code and a stable message.
func TestStateConflictCodes(t *testing.T) {
	f := newLedgerFixture(t)
	head, resume := f.chain(t)
	post := func(path, body string) (int, string, string) {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		var out struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Error.Code, out.Error.Message
	}
	for _, c := range []struct{ path, body, code string }{
		{"/v1/runs/" + resume + "/cancel", "", "already_finished"},
		{"/v1/runs/" + head + "/cancel", "", "already_resumed"},
		{"/v1/runs/" + resume + "/steer", `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`, "not_running"},
	} {
		status, code, msg := post(c.path, c.body)
		if status != http.StatusConflict || code != c.code || strings.Contains(msg, "run_") {
			t.Errorf("POST %s: %d %s %q, want 409 %s with a stable message", c.path, status, code, msg, c.code)
		}
	}
	if status, _, _ := post("/v1/runs/"+head+"/resume", ""); status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		t.Errorf("POST /resume: %d, want no such route", status)
	}
	// status is the ledger's own row, with the one agent_version shape.
	code, doc := f.get(t, "/v1/runs/"+resume+"/status")
	v, _ := doc["agent_version"].(map[string]any)
	if code != 200 || doc["status"] != "succeeded" || doc["chain_id"] != head || v["number"] != float64(1) || v["labels"] == nil {
		t.Errorf("GET status: %d %v", code, doc)
	}
}

// Queued runs page with the trace store's rows, merged by start,
// limit honoured, a real cursor both ways, counted exactly.
func TestQueuedRowsPage(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.chain(t) // one traced logical run, older than every queued one
	var queued []string
	for range 25 {
		run, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "wait"}})
		if err != nil {
			t.Fatal(err)
		}
		queued = append(queued, run.ID)
	}
	for _, oldest := range []bool{false, true} {
		seen := map[string]bool{}
		var order []string
		path := fmt.Sprintf("/v1/runs?limit=10&oldest=%v", oldest)
		for pages := 0; ; pages++ {
			code, page := f.get(t, path)
			rows, _ := page["runs"].([]any)
			if code != 200 || len(rows) > 10 || pages > 6 {
				t.Fatalf("GET %s: %d, %d rows", path, code, len(rows))
			}
			// The trace store's two runs (an upper bound: they fold into
			// one) and the 25 queued.
			if pages == 0 && (page["total"] != float64(27) || page["total_exact"] != false) {
				t.Errorf("first page: total %v exact %v, want 27 (an upper bound)", page["total"], page["total_exact"])
			}
			for _, r := range rows {
				id := r.(map[string]any)["id"].(string)
				if seen[id] {
					t.Fatalf("%s listed twice", id)
				}
				seen[id] = true
				order = append(order, id)
			}
			next, _ := page["next_before"].(string)
			if next == "" {
				break
			}
			nextID, _ := page["next_before_id"].(string)
			path = fmt.Sprintf("/v1/runs?limit=10&oldest=%v&before=%s&before_id=%s", oldest, next, nextID)
		}
		if len(order) != 26 {
			t.Fatalf("oldest=%v: %d rows over the pages, want 26", oldest, len(order))
		}
		newest := queued[len(queued)-1]
		if oldest && order[len(order)-1] != newest {
			t.Errorf("oldest=1 ends with %s, want the newest queued run %s", order[len(order)-1], newest)
		}
		if !oldest && order[0] != newest {
			t.Errorf("newest first starts with %s, want %s", order[0], newest)
		}
	}
	code, page := f.get(t, "/v1/runs?status=queued&limit=10")
	if rows, _ := page["runs"].([]any); code != 200 || len(rows) != 10 || page["total"] != float64(25) || page["total_exact"] != true || page["next_before"] == nil {
		t.Errorf("status=queued&limit=10: %d %d rows, total %v exact %v", code, len(rows), page["total"], page["total_exact"])
	}
}

// A chain whose current run is a queued resume (no trace yet) is
// still one row: at its first run in the list, under queued, and in the
// statistics.
func TestQueuedResumeKeepsItsChain(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	if _, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "refund"}}); err != nil {
		t.Fatal(err)
	}
	head := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	f.trace(t, head, "")
	page, _ := f.ledger.Approvals(ctx, f.s, sessions.ApprovalQuery{RunID: head})
	a := page.Approvals[0]
	decided, err := f.ledger.Decide(ctx, f.s, events.System, a.ID, "approve", "", "", a.ArgsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	// status= is the trace store's word (the parked run's trace has its
	// start only, long ago: interrupted): a mapped read, where the chain
	// shows at its last traced run.
	for _, path := range []string{"/v1/runs", "/v1/runs?status=queued"} {
		code, page := f.get(t, path)
		rows, _ := page["runs"].([]any)
		if code != 200 || len(rows) != 1 {
			t.Errorf("GET %s: %d %v, want the chain's one row", path, code, page)
			continue
		}
		row := rows[0].(map[string]any)
		ch, _ := row["chain"].(map[string]any)
		runs, _ := ch["runs"].([]any)
		if row["id"] != head || row["status"] != "queued" || len(runs) != 2 || runs[1].(map[string]any)["id"] != decided.ResumedBy {
			t.Errorf("GET %s row = %v", path, row)
		}
	}
	_, stats := f.get(t, "/v1/stats?by=total&since=48h")
	total, _ := stats["total"].(map[string]any)
	if total["runs"] != float64(1) || total["queued"] != float64(1) {
		t.Errorf("stats total = %v, want the one chain, queued", total)
	}
}

// A search cursor never points past the deepest offset the search
// accepts; the page says partial instead.
func TestSearchCursorStopsAtItsMaximum(t *testing.T) {
	if next, cut := searchCursor(obsdb.MaxSearchOffset+5, false); next != nil || !cut {
		t.Errorf("past the maximum: next %v, cut %v; want none, cut", next, cut)
	}
	if next, cut := searchCursor(obsdb.MaxSearchOffset, false); next == nil || *next != obsdb.MaxSearchOffset || cut {
		t.Errorf("at the maximum: next %v, cut %v", next, cut)
	}
	if next, cut := searchCursor(40, true); next != nil || cut {
		t.Errorf("exhausted: next %v, cut %v", next, cut)
	}
}

// Without runs.content a row's prompt preview and session title,
// and the spans' content attributes, are left out.
func TestContentRedaction(t *testing.T) {
	c := &control{content: false}
	r := runRow{PromptPreview: "refund order 42", Meta: map[string]string{obsdb.SessionTitleKey: "Refunds", "plan": "pro"}}
	c.redact(&r)
	if r.PromptPreview != "" || r.Meta[obsdb.SessionTitleKey] != "" || r.Meta["plan"] != "pro" {
		t.Errorf("redacted row = %+v", r)
	}
	for k, want := range map[string]bool{"weft.content.text": true, "gen_ai.input.messages": true, "gen_ai.prompt.0.content": true,
		"gen_ai.tool.call.arguments": true, "gen_ai.request.model": false, "weft.run.id": false} {
		if contentAttr(k) != want {
			t.Errorf("contentAttr(%s) = %v", k, !want)
		}
	}
	c.content = true
	r = runRow{PromptPreview: "kept"}
	if c.redact(&r); r.PromptPreview != "kept" {
		t.Error("a caller with runs.content lost the preview")
	}
}

// A live stream reads the ledger once per controlTTL, not once per
// run frame.
func TestLiveFramesShareOneControl(t *testing.T) {
	f := newLedgerFixture(t)
	head, _ := f.chain(t)
	srv := New(DB(f.traces), Ledger(f.ledger))
	det, err := f.traces.Run(context.Background(), head)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/v1/runs/stream", nil).WithContext(authzContext())
	ctl := srv.control(req)
	rec := httptest.NewRecorder()
	sw := &sseWriter{w: rec, rc: http.NewResponseController(rec)}
	f.control.calls.Store(0)
	for range 20 {
		ctl.fresh()
		writeFrame(sw, obsdb.Frame{Kind: obsdb.FrameRun, Run: &det.RunRow}, srv.coster(req.Context()), ctl)
	}
	if n := f.control.calls.Load(); n > 1 {
		t.Errorf("20 run frames read the control store %d times, want once per %s", n, controlTTL)
	}
	if !strings.Contains(rec.Body.String(), `"agent_version"`) {
		t.Errorf("the frames carry no ledger fields: %.300s", rec.Body)
	}
}

// authzContext is a request context as the router leaves it: the Local
// principal in the default scope.
func authzContext() context.Context {
	return authz.With(context.Background(), localPrincipal, tenant.Default())
}

// A session's next turn over HTTP — refused while the previous one
// is queued (the ledger knows; no trace does), refused with
// session_settling while the turn that just ended has no trace yet
// (its history would lose it), and 503 when the trace store cannot be
// read, never admitted on a guess.
func TestSessionTurnAdmission(t *testing.T) {
	f := newLedgerFixture(t)
	post := func(body string) (int, string) {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/runs", strings.NewReader(body)))
		var out struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Error.Code
	}
	turn := `{"agent":"support","session_id":"s1","input":{"prompt":"hi"}}`
	if code, _ := post(turn); code != http.StatusAccepted {
		t.Fatalf("the first turn: %d", code)
	}
	if code, ec := post(turn); code != http.StatusConflict || ec != "session_busy" {
		t.Errorf("a turn while the first is queued: %d %s, want 409 session_busy", code, ec)
	}
	f.run(t, wire.Ack{Status: wire.StatusSucceeded}) // it ran and ended; its trace has not arrived
	if code, ec := post(turn); code != http.StatusConflict || ec != "session_settling" {
		t.Errorf("a prompt-only turn before the last one's trace: %d %s, want 409 session_settling", code, ec)
	}
	withMessages := `{"agent":"support","session_id":"s1","input":{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}}`
	f.traces.failSession.Store(true)
	if code, ec := post(withMessages); code != http.StatusServiceUnavailable || ec != "unavailable" {
		t.Errorf("a turn with the trace store down: %d %s, want 503 unavailable", code, ec)
	}
	f.traces.failSession.Store(false)
	if code, ec := post(withMessages); code != http.StatusAccepted {
		t.Errorf("a turn that carries its own history: %d %s, want 202", code, ec)
	}
}

// A run cancelled while it waited on a person: the logical run lasted
// until the cancel, the wait with it — not the trace's own end (the
// park), which would make five minutes of waiting read as seconds.
func TestCancelledWhileParkedKeepsItsWait(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	if _, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "refund"}}); err != nil {
		t.Fatal(err)
	}
	head := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	f.trace(t, head, "") // its trace: the start, an hour ago
	if _, err := f.ledger.Cancel(ctx, f.s, events.System, head, ""); err != nil {
		t.Fatal(err)
	}
	lr, _ := f.ledger.Get(ctx, f.s, head)
	code, doc := f.get(t, "/v1/runs/"+head)
	ch, _ := doc["chain"].(map[string]any)
	waits, _ := ch["waits"].([]any)
	if code != 200 || doc["status"] != "cancelled" || ch == nil || len(waits) != 1 {
		t.Fatalf("the cancelled parked run: %d %v", code, doc)
	}
	w := waits[0].(map[string]any)
	finished, _ := time.Parse(time.RFC3339Nano, ch["finished"].(string))
	to, _ := time.Parse(time.RFC3339Nano, w["to"].(string))
	from, _ := time.Parse(time.RFC3339Nano, w["from"].(string))
	// The trace started an hour before the cancel: the logical run's
	// duration runs to the cancel, the wait from the park to it.
	if !finished.Equal(*lr.FinishedAt) || !to.Equal(*lr.FinishedAt) || lr.ParkedAt == nil || !from.Equal(*lr.ParkedAt) ||
		ch["duration_ms"].(float64) < float64((59*time.Minute).Milliseconds()) {
		t.Errorf("chain = finished %v, wait %v → %v, duration_ms %v; want the wait from the park (%v) to the cancel (%v)",
			ch["finished"], w["from"], w["to"], ch["duration_ms"], lr.ParkedAt, lr.FinishedAt)
	}
	// One run alone: the row carries the chain on the list too.
	_, page := f.get(t, "/v1/runs")
	if rows, _ := page["runs"].([]any); len(rows) != 1 || rows[0].(map[string]any)["chain"] == nil {
		t.Errorf("the list's row = %v", page)
	}
}

// A session whose waiting turn is cancelled reads cancelled — the
// sessions list row, the session document and the conversation's
// session alike — as the turn itself does: the ledger ended the turn
// after the trace store last heard of it, so the ledger's word wins.
func TestSessionReadsItsCancelledTurn(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	if _, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", SessionID: "s1", Input: wire.Input{Prompt: "refund"}}); err != nil {
		t.Fatal(err)
	}
	head := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	attrs := map[string]any{"weft.record": "event", "weft.run.id": head, "weft.event.type": "run_start", "weft.event.pos": int64(0),
		"gen_ai.agent.name": "support", "weft.session.id": "s1", "weft.turn": int64(1)}
	if err := f.traces.Write(ctx, obsdb.Batch{Records: []obsdb.Record{{Time: time.Now(), EventName: "weft.event",
		TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "0102030405060708", Severity: 9, Body: `{"type":"run_start","id":"` + head + `"}`,
		Service: "support", Attrs: attrs, Resource: map[string]any{"service.name": "support"}}}}); err != nil {
		t.Fatal(err)
	}
	if w := f.waits(t); len(w) != 1 || w[0].State != "waiting" || w[0].ApprovalID == "" || string(w[0].Args) != `{}` || w[0].Answer == nil || !w[0].Answer.Here {
		t.Errorf("the open approval = %+v, want it answered here", w)
	}
	if _, err := f.ledger.Cancel(ctx, f.s, events.System, head, ""); err != nil {
		t.Fatal(err)
	}
	if w := f.waits(t); len(w) != 1 || w[0].State != "ended" || w[0].Answer != nil || len(w[0].Decisions) != 0 {
		t.Errorf("after the cancel = %+v, want it ended", w)
	}
	_, list := f.get(t, "/v1/sessions")
	rows, _ := list["sessions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["status"] != "cancelled" {
		t.Errorf("the sessions list = %v, want the session cancelled", list)
	}
	if _, doc := f.get(t, "/v1/sessions/s1"); doc["status"] != "cancelled" {
		t.Errorf("the session = %v, want cancelled", doc["status"])
	}
	_, conv := f.get(t, "/v1/sessions/s1/conversation")
	turns, _ := conv["turns"].([]any)
	if conv["status"] != "cancelled" || len(turns) != 1 || turns[0].(map[string]any)["status"] != "cancelled" {
		t.Errorf("the conversation: session %v, turns %v; want both cancelled", conv["status"], turns)
	}
}

// waits are what the first turn of session s1 waited for.
func (f *ledgerFixture) waits(t *testing.T) []heldCall {
	t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sessions/s1/conversation", nil))
	var doc conversationDoc
	decode(t, rec.Body.String(), &doc)
	if len(doc.Turns) == 0 {
		t.Fatalf("no turn: %s", rec.Body)
	}
	return doc.Turns[0].Waits
}

// A decided approval of the ledger is the same shape as a session's, with
// who answered and why.
func TestLedgerDecisionsAreHeldCalls(t *testing.T) {
	f := newLedgerFixture(t)
	if _, err := f.ledger.Admit(context.Background(), f.s, events.System, sessions.AdmitRequest{Agent: "support", SessionID: "s1", Input: wire.Input{Prompt: "refund"}}); err != nil {
		t.Fatal(err)
	}
	f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	open := f.waits(t)[0]
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/approvals/"+open.ApprovalID+"/decision",
		strings.NewReader(`{"decision":"deny","reason":"over the limit","args_sha256":"`+open.ArgsSHA256+`"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", rec.Code, rec.Body)
	}
	w := f.waits(t)
	if len(w) != 1 || w[0].State != "denied" || w[0].Answer != nil || w[0].ClosedAt.IsZero() || len(w[0].Decisions) != 1 {
		t.Fatalf("decided = %+v", w)
	}
	if d := w[0].Decisions[0]; d.Outcome != "deny" || d.Reason != "over the limit" || d.Who == "" || d.Via == "" || !d.Applied {
		t.Errorf("the decision = %+v", d)
	}
}

// finish writes the end of a run traced before: what it used, on a
// priced model.
func (f *ledgerFixture) finish(t *testing.T, id, parent, resumedFrom string, in int64) {
	t.Helper()
	f.at = f.at.Add(time.Second)
	attrs := map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.record.v": int64(2), "weft.run.id": id, "gen_ai.agent.name": "support",
		"gen_ai.provider.name": "anthropic", "gen_ai.request.model": "claude-fable-5-1", "gen_ai.usage.input_tokens": in, "gen_ai.usage.output_tokens": int64(0)}
	if parent != "" {
		attrs["weft.parent.run.id"] = parent
	}
	if resumedFrom != "" {
		attrs["weft.resumed_from"] = resumedFrom
	}
	n := fmt.Sprintf("%032x", f.at.UnixNano())
	span := obsdb.Span{TraceID: n, SpanID: n[16:], Name: "invoke_agent support", Start: f.at, End: f.at.Add(time.Second), Attrs: attrs, Resource: map[string]any{}}
	if err := f.traces.Write(context.Background(), obsdb.Batch{Spans: []obsdb.Span{span}}); err != nil {
		t.Fatal(err)
	}
}

// A chain costs what its runs and their Subagents came to; while a part
// is not known it is null beside the known part, never a sum that leaves
// something out.
func TestChainCost(t *testing.T) {
	f := newLedgerFixture(t)
	head, resume := f.chain(t)
	chain := func() map[string]any {
		t.Helper()
		_, page := f.get(t, "/v1/runs")
		return page["runs"].([]any)[0].(map[string]any)["chain"].(map[string]any)
	}
	if c := chain(); c["cost_usd"] != nil || c["cost_known"] != false || c["cost_partial"] != nil || c["cost_reason"] == nil {
		t.Errorf("a chain nobody reported the usage of: cost %v known %v partial %v", c["cost_usd"], c["cost_known"], c["cost_partial"])
	}
	f.finish(t, head, "", "", 1_000_000)
	_, doc := f.get(t, "/v1/runs/"+head)
	first, _ := doc["cost_usd"].(float64)
	if first <= 0 {
		t.Fatalf("the first run's cost = %v (%v)", doc["cost_usd"], doc["cost_reason"])
	}
	c := chain()
	part, _ := c["cost_partial"].(map[string]any)
	if c["cost_usd"] != nil || part["usd"] != first || part["priced"] != 1.0 || part["of"] != 2.0 {
		t.Errorf("one of two runs known: cost %v, partial %v, want %v of 1 in 2", c["cost_usd"], part, first)
	}
	// The resume used 3M tokens, 2M of them its Subagent's.
	f.finish(t, resume, "", head, 3_000_000)
	f.finish(t, resume+"/0/c9", resume, "", 2_000_000)
	if c = chain(); c["cost_usd"] != 4*first || c["cost_known"] != true || c["cost_partial"] != nil {
		t.Errorf("4M tokens cost %v (known %v), want %v", c["cost_usd"], c["cost_known"], 4*first)
	}
}

// What a run nothing was traced of has spent is not known: neither its
// turn nor its session says $0. A queued one has spent nothing.
func TestUntracedRunHasNoCost(t *testing.T) {
	f := newLedgerFixture(t)
	if _, err := f.ledger.Admit(context.Background(), f.s, events.System, sessions.AdmitRequest{Agent: "support", SessionID: "s1", Input: wire.Input{Prompt: "hi"}}); err != nil {
		t.Fatal(err)
	}
	costs := func() map[string]map[string]any {
		_, list := f.get(t, "/v1/sessions")
		_, page := f.get(t, "/v1/sessions/s1")
		_, turns := f.get(t, "/v1/sessions/s1/turns")
		_, runs := f.get(t, "/v1/runs?status=queued")
		out := map[string]map[string]any{"the list": list["sessions"].([]any)[0].(map[string]any), "the session": page, "the turn": turns["turns"].([]any)[0].(map[string]any)}
		if rows, _ := runs["runs"].([]any); len(rows) == 1 {
			out["the run"] = rows[0].(map[string]any)
		}
		return out
	}
	queued := costs()
	if len(queued) != 4 {
		t.Errorf("a queued run is not listed")
	}
	for what, c := range queued {
		if c["cost_usd"] != 0.0 || c["cost_known"] != true {
			t.Errorf("queued: %s costs %v (known %v), want an exact 0", what, c["cost_usd"], c["cost_known"])
		}
	}
	id := f.run(t, wire.Ack{Status: wire.StatusSucceeded})
	after := costs()
	_, after["the run"] = f.get(t, "/v1/runs/"+id)
	for what, c := range after {
		if c["cost_usd"] != nil || c["cost_known"] != false || c["cost_reason"] == nil {
			t.Errorf("ended, untraced: %s costs %v (known %v, %v), want unknown", what, c["cost_usd"], c["cost_known"], c["cost_reason"])
		}
	}
}

// A body with a field the route does not have does nothing: whoever
// edits a call's arguments that way must not have approved the original.
func TestUnknownBodyFieldsAreRefused(t *testing.T) {
	f := newLedgerFixture(t)
	post := func(path, body string) (int, string) {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	for _, body := range []string{
		`{"agent":"support","input":{"prompt":"hi"},"sesion_id":"s1"}`,
		`{"agent":"support","input":{"prompt":"hi","promt":"x"}}`,
		`{"agent":"support","input":{"prompt":"hi"}} {}`,
	} {
		if code, out := post("/v1/runs", body); code != http.StatusBadRequest {
			t.Errorf("POST /v1/runs %s = %d %s, want 400", body, code, out)
		}
	}
	if runs, _, err := f.ledger.Admitted(context.Background(), f.s, sessions.AdmittedQuery{}); err != nil || len(runs) != 0 {
		t.Errorf("%d runs were started, %v", len(runs), err)
	}
	if code, out := post("/v1/runs", `{"agent":"support","session_id":"s1","input":{"prompt":"hi"}}`); code != http.StatusAccepted {
		t.Fatalf("a right body: %d %s", code, out)
	}
	f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{"amount":9}`)}}})
	w := f.waits(t)[0]
	for _, more := range []string{`"args":{"amount":1}`, `"content":"x"`} {
		code, out := post("/v1/approvals/"+w.ApprovalID+"/decision", `{"decision":"approve","args_sha256":"`+w.ArgsSHA256+`",`+more+`}`)
		if code != http.StatusBadRequest {
			t.Errorf("approve with %s = %d %s, want 400", more, code, out)
		}
	}
	if a, err := f.ledger.Approval(context.Background(), f.s, w.ApprovalID); err != nil || a.Status != sessions.ApprovalPending {
		t.Errorf("the approval = %+v, %v; want it still pending", a, err)
	}
}

// A run that ended before a worker started it left no trace: the lists
// and the statistics show it all the same, a resume at its chain.
func TestUnstartedRunsAreListed(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	admit := func(agent string) string {
		run, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: agent, Input: wire.Input{Prompt: "hi"}})
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	fail := func(id string) {
		if err := f.control.InTx(ctx, func(tx store.Tx) error {
			return f.ledger.Finished(tx, f.s, id, wire.Ack{Status: wire.StatusFailed, Error: "worker_lost: no worker"})
		}); err != nil {
			t.Fatal(err)
		}
	}
	head := admit("support")
	f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	f.trace(t, head, "")
	page, _ := f.ledger.Approvals(ctx, f.s, sessions.ApprovalQuery{RunID: head})
	decided, err := f.ledger.Decide(ctx, f.s, events.System, page.Approvals[0].ID, "approve", "", "", page.Approvals[0].ArgsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	fail(decided.ResumedBy)
	failed, cancelled, queued := admit("support"), admit("support"), admit("support")
	fail(failed)
	if _, err := f.ledger.Cancel(ctx, f.s, events.System, cancelled, "not needed"); err != nil {
		t.Fatal(err)
	}
	// A worker lost before it said it had the run: the trace store has it.
	traced := admit("support")
	fail(traced)
	f.trace(t, traced, "")

	for path, want := range map[string][]string{
		"/v1/runs":                         {head, failed, cancelled, queued, traced},
		"/v1/runs?limit=2":                 {head, failed, cancelled, queued, traced},
		"/v1/runs?status=failed":           {head, failed, traced},
		"/v1/runs?status=failed&limit=1":   {head, failed, traced},
		"/v1/runs?status=cancelled":        {cancelled},
		"/v1/runs?status=queued":           {queued},
		"/v1/runs?status=succeeded":        {},
		"/v1/runs?chains=0&status=failed":  {decided.ResumedBy, failed, traced},
		"/v1/runs?status=failed&agent=foo": {},
	} {
		got := []string{}
		for next := path; next != ""; {
			code, page := f.get(t, next)
			if code != 200 || len(got) > 10 {
				t.Fatalf("GET %s: %d, %v", next, code, got)
			}
			for _, r := range page["runs"].([]any) {
				got = append(got, r.(map[string]any)["id"].(string))
			}
			next = ""
			if at, _ := page["next_before"].(string); at != "" {
				sep := "?"
				if strings.Contains(path, "?") {
					sep = "&"
				}
				next = path + sep + "before=" + at
				if id, _ := page["next_before_id"].(string); id != "" {
					next += "&before_id=" + id
				}
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("GET %s = %v, want %v", path, got, want)
		}
	}

	manifest := []byte(`{"weft":1,"agents":[{"name":"alone"}]}`)
	if _, err := f.reg.RegisterIn(ctx, f.s, "sha256:bbb", "binary", []registry.AgentSpec{{Name: "alone", Manifest: manifest, ManifestHash: registry.ManifestHash(manifest)}}); err != nil {
		t.Fatal(err)
	}
	alone := admit("alone")
	fail(alone)
	_, total := f.get(t, "/v1/stats?by=total&since=48h")
	if n := total["total"].(map[string]any); n["runs"] != 6.0 || n["failed"] != 4.0 || n["cancelled"] != 1.0 || n["queued"] != 1.0 || n["duration_ms"].(map[string]any)["n"] != 1.0 || n["approvals_denied"] != 0.0 {
		t.Errorf("by=total = %v, want 6 runs: 4 failed, 1 cancelled, 1 queued, one with a duration", n)
	}
	_, agents := f.get(t, "/v1/stats?by=agent&since=48h")
	got := map[string]any{}
	for _, g := range agents["groups"].([]any) {
		g := g.(map[string]any)
		o := g["outcomes"].(map[string]any)
		got[g["key"].(string)] = []any{o["runs"], o["failed"], o["failure_rate"], g["failure_rate"], o["approvals_denied"]}
	}
	if want := map[string]any{"support": []any{5.0, 3.0, 1.0, nil, nil}, "alone": []any{1.0, 1.0, 1.0, nil, nil}}; !reflect.DeepEqual(got, want) {
		t.Errorf("by=agent [runs failed rate group_rate denied] = %v, want %v", got, want)
	}
}
