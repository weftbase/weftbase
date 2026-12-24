package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weftbase/client/exporter"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/tenant/keys"
)

// heldAgent is a real agent whose runs the ledger holds: it runs them as
// a worker would, and exports into the fixture's server.
type heldAgent struct {
	*ledgerFixture
	t     *testing.T
	p     *otel.Pipeline
	agent *core.Agent
	last  *core.RunResult
}

func newHeldAgent(t *testing.T, db obsdb.DB, content *otel.ContentConfig, script ...wefttest.Step) *heldAgent {
	t.Helper()
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	f := ledgerOver(t, db)
	srv := httptest.NewServer(f.h)
	t.Cleanup(srv.Close)
	var opts []otel.DestOption
	if content != nil {
		opts = append(opts, otel.Content(*content))
	}
	p, err := exporter.Start(context.Background(), otel.NoGlobal(), otel.NoEnv(), otel.Service("shop"), otel.OTLP(srv.URL+"/otlp", opts...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	free := core.Tool("look", "Looks an order up.", func(context.Context, struct{}) (string, error) { return "found\nmore", nil }, core.NoApproval())
	return &heldAgent{ledgerFixture: f, t: t, p: p, agent: core.New(wefttest.Script(script...), core.Name("support"),
		core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider()), core.MaxSteps(50),
		free, heldTool("refund", core.RequireApproval()), heldTool("email", core.RequireApproval()))}
}

// ask admits a run under sc and runs it; what it stops to wait for is
// parked.
func (a *heldAgent) ask(sc tenant.Scope, session, prompt string) string {
	a.t.Helper()
	run, err := a.ledger.Admit(context.Background(), sc, events.System,
		sessions.AdmitRequest{Agent: "support", SessionID: session, Input: wire.Input{Prompt: prompt}})
	if err != nil {
		a.t.Fatal(err)
	}
	a.exec(run, core.Prompt(prompt))
	return run.ID
}

func (a *heldAgent) exec(run sessions.Run, in ...core.RunOption) {
	a.t.Helper()
	res, err := a.agent.Generate(context.Background(), append(in, core.RunID(run.ID), core.Metadata(run.Metadata))...)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := a.p.ForceFlush(context.Background()); err != nil {
		a.t.Fatal(err)
	}
	a.last = res
	ack := wire.Ack{Status: wire.StatusSucceeded}
	for _, p := range res.ToolApprovals {
		ack.Status, ack.Checkpoint = wire.StatusParked, json.RawMessage(`{}`)
		ack.Pending = append(ack.Pending, wire.PendingCall{CallID: p.Call.ID, Tool: p.Call.Name, Args: p.Call.Args})
	}
	if id := a.run(a.t, ack); id != run.ID {
		a.t.Fatalf("ran %s, want %s", id, run.ID)
	}
}

// pending are the approvals the run waits for, by call.
func (a *heldAgent) pending(run string) map[string]sessions.Approval {
	a.t.Helper()
	as, err := a.ledger.RunApprovals(context.Background(), a.s, run)
	if err != nil {
		a.t.Fatal(err)
	}
	out := map[string]sessions.Approval{}
	for _, ap := range as[run] {
		out[ap.CallID] = ap
	}
	return out
}

// decide approves the run's calls, as who, and runs what goes on.
func (a *heldAgent) decide(run string, who events.Actor) (resumed string) {
	a.t.Helper()
	var with []core.Decision
	for id, ap := range a.pending(run) {
		got, err := a.ledger.Decide(context.Background(), a.s, who, ap.ID, "approve", "", "", ap.ArgsSHA256)
		if err != nil {
			a.t.Fatal(err)
		}
		with, resumed = append(with, core.ApproveToolCall(id)), got.ResumedBy
	}
	next, err := a.ledger.Get(context.Background(), a.s, resumed)
	if err != nil {
		a.t.Fatal(err)
	}
	a.exec(next, a.last.Resume(with...))
	return resumed
}

// as answers GET path as a key of the scope.
func (f *ledgerFixture) as(t *testing.T, sc tenant.Scope, path string, doc any) int {
	t.Helper()
	mux := http.NewServeMux()
	for _, r := range f.srv.Routes() {
		mux.Handle(r.Method+" "+r.Pattern, r.Handler)
	}
	p := authz.Principal{Kind: authz.Key, KeyKind: keys.Secret, ID: "key_reader", AllTenants: sc.ProjectLevel()}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil).WithContext(authz.With(context.Background(), p, sc)))
	if doc != nil && rec.Code == http.StatusOK {
		decode(t, rec.Body.String(), doc)
	}
	return rec.Code
}

func str(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

// refundAndEmail is a step that says what it will do and asks for both.
var refundAndEmail = wefttest.Raw(core.ModelTextDelta{Text: "I will refund it."},
	core.ModelToolCall{ID: "c1", Name: "refund", Args: json.RawMessage(`{"order_id":"A-1"}`)},
	core.ModelToolCall{ID: "c2", Name: "email", Args: json.RawMessage(`{"order_id":"A-1"}`)},
	core.ModelFinish{Reason: core.StopToolCalls})

func sqliteDB(t *testing.T) obsdb.DB {
	t.Helper()
	db, err := sqlite.Open(t.TempDir() + "/weft.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// One read has what a person decides by: the user's words, what the agent
// did and said, what the tool is, the other call that waits, and once it
// went on what came of it.
func TestAnApprovalHasItsContext(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		look := func(id string) wefttest.Step {
			return wefttest.ToolCalls(wefttest.Call{Name: "look", ID: id, Args: `{}`})
		}
		a := newHeldAgent(t, db, &otel.ContentConfig{}, wefttest.Say("Hello."), look("l1"), look("l2"), refundAndEmail, wefttest.Say("Refunded."))
		acme, _ := a.s.Within("ten_acme")
		a.ask(acme, "s1", "Hi.")
		run := a.ask(acme, "s1", "My order A-1 is broken.")
		calls := a.pending(run)

		var doc approvalDetail
		if code := a.as(t, a.s, "/v1/approvals/"+calls["c1"].ID, &doc); code != http.StatusOK {
			t.Fatalf("GET = %d", code)
		}
		c := doc.Context
		if doc.ID != calls["c1"].ID || doc.Tool != "refund" || c.SessionID != "s1" || c.TurnKey == "" || c.Position == nil || *c.Position != 2 || c.Step == nil || *c.Step != 2 {
			t.Errorf("the approval is %s (%s) of %s, turn %q at %v, step %v; want c1's of s1, turn 2, step 2", doc.ID, doc.Tool, c.SessionID, c.TurnKey, c.Position, c.Step)
		}
		if str(c.Input) != "My order A-1 is broken." || str(c.Text) != "I will refund it." || str(c.ToolDescription) != "Does refund." {
			t.Errorf("input %q, text %q, tool %q", str(c.Input), str(c.Text), str(c.ToolDescription))
		}
		var before []string
		for _, st := range c.Before {
			before = append(before, fmt.Sprintf("%d %s %s", st.Step, st.Calls[0].Name, str(st.Calls[0].ResultLine)))
		}
		if got := strings.Join(before, "; "); got != "0 look found; 1 look found" || c.BeforeMore != 0 {
			t.Errorf("before: %s and %d more", got, c.BeforeMore)
		}
		if len(c.Others) != 1 || c.Others[0] != (otherCall{calls["c2"].ID, "email", "pending"}) || c.After != nil {
			t.Errorf("others %+v, after %+v; want the email, null", c.Others, c.After)
		}
		// Its own tenant's key reads it, but not the place, which counts
		// what other tenants may have in a session of that name.
		var own approvalDetail
		if code := a.as(t, acme, "/v1/approvals/"+calls["c2"].ID, &own); code != http.StatusOK || len(own.Context.Others) != 1 ||
			own.Context.Others[0].Tool != "refund" || len(own.Context.Before) != 2 || own.Context.Position != nil {
			t.Errorf("as its tenant: %d, %+v", code, own.Context)
		}
		other, _ := a.s.Within("ten_other")
		if code := a.as(t, other, "/v1/approvals/"+calls["c1"].ID, nil); code != http.StatusNotFound {
			t.Errorf("as another tenant: %d, want 404", code)
		}
		// Never in the list.
		if row := rowsOf(a.ok(t, "/v1/approvals"), "approvals")[0]; row["context"] != nil {
			t.Error("the list has a context")
		}

		resumed := a.decide(run, events.Actor{Kind: "operator", ID: "operator"})
		if code := a.as(t, a.s, "/v1/approvals/"+calls["c1"].ID, &doc); code != http.StatusOK {
			t.Fatalf("GET = %d", code)
		}
		if af := doc.Context.After; af == nil || af.RunID != resumed || af.Call == nil || af.Call.Status != "ok" || str(af.Call.ResultLine) != "refund A-1" {
			t.Errorf("after = %+v", af)
		}
		if c := doc.Context; c.Step == nil || *c.Step != 2 || len(c.Before) != 2 {
			t.Errorf("once decided: step %v after %d", c.Step, len(c.Before))
		}
	})
}

// A run of no session has no turn: what came before it asked again is in
// the runs before it.
func TestAnApprovalOfNoSession(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		a := newHeldAgent(t, db, &otel.ContentConfig{}, wefttest.ToolCalls(wefttest.Call{Name: "look", ID: "l1", Args: `{}`}),
			wefttest.ToolCalls(orderCall("refund", "c1", "A-1")), wefttest.ToolCalls(orderCall("email", "c2", "A-1")), wefttest.Say("Done."))
		first := a.ask(a.s, "", "Refund it.")
		second := a.decide(first, events.System)
		var doc approvalDetail
		a.as(t, a.s, "/v1/approvals/"+a.pending(second)["c2"].ID, &doc)
		c := doc.Context
		var before []string
		for _, st := range c.Before {
			run := map[string]string{first: "first", second: "second"}[st.RunID]
			before = append(before, fmt.Sprintf("%s %d %s %s", run, st.Step, st.Calls[0].Name, str(st.Calls[0].ResultLine)))
		}
		if got := strings.Join(before, "; "); got != "first 0 look found; first 1 refund refund A-1" || c.BeforeMore != 0 {
			t.Errorf("before: %s and %d more", got, c.BeforeMore)
		}
		if c.SessionID != "" || c.TurnKey != "" || c.Position != nil || c.Step == nil || *c.Step != 0 || str(c.Input) != "Refund it." || len(c.Others) != 0 {
			t.Errorf("context = %+v; want no session, step 0", c)
		}
	})
}

// Until the run that goes on has done it, an approved call may still run,
// whether or not a turn holds the two runs together.
func TestAnApprovedCallMayStillRun(t *testing.T) {
	for _, session := range []string{"s1", ""} {
		a := newHeldAgent(t, sqliteDB(t), &otel.ContentConfig{}, wefttest.ToolCalls(orderCall("refund", "c1", "A-1")))
		ap := a.pending(a.ask(a.s, session, "Refund it."))["c1"]
		decided, err := a.ledger.Decide(context.Background(), a.s, events.System, ap.ID, "approve", "", "", ap.ArgsSHA256)
		if err != nil {
			t.Fatal(err)
		}
		var doc approvalDetail
		a.as(t, a.s, "/v1/approvals/"+ap.ID, &doc)
		if af := doc.Context.After; af == nil || af.RunID != decided.ResumedBy || af.Call == nil || af.Call.Status != "running" || af.Call.Started != nil {
			t.Errorf("session %q: after = %+v; want the call running, not started", session, af)
		}
	}
}

// What is not recorded is null, and what only the ledger knows is there
// all the same.
func TestAnApprovalNothingIsRecordedOf(t *testing.T) {
	f := newHeldAgent(t, sqliteDB(t), nil, refundAndEmail) // no content is exported
	run := f.ask(f.s, "s1", "My order is broken.")
	var doc approvalDetail
	f.as(t, f.s, "/v1/approvals/"+f.pending(run)["c1"].ID, &doc)
	if c := doc.Context; c.Step == nil || *c.Step != 0 || str(c.Input) != "My order is broken." || c.Text != nil || c.ToolDescription != nil || len(c.Others) != 1 {
		t.Errorf("without content: %+v", c)
	}
	// Nothing of the run has arrived.
	f.admit(t, "s2", "Mine too.", 0)
	run = f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`), Pending: []wire.PendingCall{
		{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}, {CallID: "c2", Tool: "email", Args: json.RawMessage(`{}`)}}})
	id := f.pending(run)["c1"].ID
	doc = approvalDetail{}
	if code := f.as(t, f.s, "/v1/approvals/"+id, &doc); code != http.StatusOK {
		t.Fatalf("GET = %d", code)
	}
	if c := doc.Context; c.SessionID != "" || c.Step != nil || c.Text != nil || str(c.Input) != "Mine too." || len(c.Before) != 0 || len(c.Others) != 1 || c.After != nil {
		t.Errorf("before its trace arrives: %+v", c)
	}
}

// The newest 20 steps before the asking one are read, and the rest are
// counted.
func TestAnApprovalAfterManySteps(t *testing.T) {
	var script []wefttest.Step
	for i := range 24 {
		script = append(script, wefttest.ToolCalls(wefttest.Call{Name: "look", ID: fmt.Sprintf("l%d", i), Args: `{}`}))
	}
	a := newHeldAgent(t, sqliteDB(t), &otel.ContentConfig{}, append(script, wefttest.ToolCalls(orderCall("refund", "c1", "A-1")))...)
	for _, session := range []string{"s1", ""} {
		if session == "" {
			a = newHeldAgent(t, sqliteDB(t), &otel.ContentConfig{}, append(script, wefttest.ToolCalls(orderCall("refund", "c1", "A-1")))...)
		}
		run := a.ask(a.s, session, "Look hard.")
		var doc approvalDetail
		a.as(t, a.s, "/v1/approvals/"+a.pending(run)["c1"].ID, &doc)
		if c := doc.Context; len(c.Before) != 20 || c.Before[0].Step != 4 || c.Before[19].Step != 23 || c.BeforeMore != 4 || *c.Step != 24 {
			t.Errorf("session %q: %d before and %d more", session, len(c.Before), c.BeforeMore)
		}
	}
}

// Who decided is named when it is a key the reader's own covers; an
// operator is not.
func TestAnApprovalNamesTheKey(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	acme, _ := f.s.Within("ten_acme")
	mint := func(sc tenant.Scope, name string) events.Actor {
		k, _, err := f.keys.Mint(ctx, sc, keys.Secret, name, events.System)
		if err != nil {
			t.Fatal(err)
		}
		return events.Actor{Kind: "key", ID: k.ID}
	}
	ci, desk := mint(f.s, "ci"), mint(acme, "acme desk")
	if err := f.keys.Revoke(ctx, f.s, ci.ID, events.System); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{} // by approval: what the project's key reads, and acme's
	var chains []string
	for _, c := range []struct {
		who           events.Actor
		project, acme string
	}{{ci, "ci", ""}, {desk, "acme desk", "acme desk"}, {events.Actor{Kind: "operator", ID: ci.ID}, "", ""}} {
		if _, err := f.ledger.Admit(ctx, acme, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "hi"}}); err != nil {
			t.Fatal(err)
		}
		run := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`), Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
		as, _ := f.ledger.RunApprovals(ctx, f.s, run)
		if _, err := f.ledger.Decide(ctx, f.s, c.who, as[run][0].ID, "deny", "", "", as[run][0].ArgsSHA256); err != nil {
			t.Fatal(err)
		}
		f.run(t, wire.Ack{Status: wire.StatusSucceeded})
		want[as[run][0].ID] = [2]string{c.project, c.acme}
		chains = append(chains, run)
	}
	for i, sc := range []tenant.Scope{f.s, acme} {
		var page approvalsPage
		f.as(t, sc, "/v1/approvals", &page)
		if len(page.Approvals) != 3 {
			t.Fatalf("%s: %d approvals", sc, len(page.Approvals))
		}
		for _, a := range page.Approvals {
			var one approvalDetail
			f.as(t, sc, "/v1/approvals/"+a.ID, &one)
			if a.ActorName != want[a.ID][i] || one.ActorName != a.ActorName {
				t.Errorf("%s: decided by %q, alone %q; want %q", sc, a.ActorName, one.ActorName, want[a.ID][i])
			}
		}
	}
	// The run's own page names them too.
	row := f.ok(t, "/v1/runs/"+chains[1])
	waits := rowsOf(row["chain"].(map[string]any), "waits")
	if as := rowsOf(waits[0], "approvals"); as[0]["actor_name"] != "acme desk" {
		t.Errorf("the chain's approval = %v", as[0])
	}
}

// What waits in the apps' own sessions is a list beside the ledger's,
// for whoever reads the whole project and asks for it.
func TestAppWaits(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		app := newRealSessions(t, db, &otel.ContentConfig{})
		def := obsdbtest.Define(t, "support", app.agent("support", []wefttest.Step{wefttest.Say("Hello."),
			wefttest.ToolCalls(orderCall("refund", "c1", "A-1"), orderCall("email", "c2", "A-1"))},
			heldTool("refund", core.RequireApproval()), heldTool("email", core.RequireApproval())))
		app.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := app.Start("acme", "s_app", def)
		app.Ask(s, "Hi.")
		app.Ask(s, "Refund it.")
		app.get("/v1/runs", nil) // stored

		// A run Weftbase holds waits too, and is in the first list alone.
		a := newHeldAgent(t, db, &otel.ContentConfig{}, refundAndEmail)
		a.ask(a.s, "s_here", "Mine.")
		var page approvalsPage
		if code := a.as(t, a.s, "/v1/approvals?include=app", &page); code != http.StatusOK {
			t.Fatalf("GET = %d", code)
		}
		if page.AppWaits == nil || len(*page.AppWaits) != 2 || page.AppWaitsMore || page.Total != 2 || page.Pending != 2 {
			t.Fatalf("page = %+v; want two waits of the app beside the ledger's two", page)
		}
		for _, w := range *page.AppWaits {
			if w.SessionID != "s_app" || w.Namespace != "acme" || w.TurnKey == "" || w.Position != 2 || w.Agent != "support" || w.Service != "app" ||
				w.Wait.State != "waiting" || w.Wait.Step == nil || *w.Wait.Step != 0 || w.Wait.Answer == nil || w.Wait.Answer.Here {
				t.Errorf("wait = %+v", w)
			}
		}
		for path, want := range map[string]int{"?include=app&tool=email": 1, "?include=app&agent=none": 0, "?include=app&status=decided": 0,
			"?include=app&run=run_x": 0, "?include=app&offset=1": -1, "": -1} {
			page = approvalsPage{}
			a.as(t, a.s, "/v1/approvals"+path, &page)
			got := -1
			if page.AppWaits != nil {
				got = len(*page.AppWaits)
			}
			if got != want {
				t.Errorf("%q: %d waits, want %d (-1: no list)", path, got, want)
			}
		}
		acme, _ := a.s.Within("ten_acme")
		if code := a.as(t, acme, "/v1/approvals?include=app", nil); code != http.StatusForbidden {
			t.Errorf("as a tenant: %d, want 403", code)
		}
		if code := a.as(t, a.s, "/v1/approvals?include=all", nil); code != http.StatusBadRequest {
			t.Errorf("include=all: %d, want 400", code)
		}
	})
}

// The decisions a turn and its steps carry name the key too, by the same
// rule.
func TestADecisionOfATurnNamesTheKey(t *testing.T) {
	a := newHeldAgent(t, sqliteDB(t), &otel.ContentConfig{}, refundAndEmail)
	ctx := context.Background()
	acme, _ := a.s.Within("ten_acme")
	run := a.ask(acme, "s1", "Refund A-1.")
	for call, sc := range map[string]tenant.Scope{"c1": a.s, "c2": acme} {
		k, _, err := a.keys.Mint(ctx, sc, keys.Secret, "key of "+call, events.System)
		if err != nil {
			t.Fatal(err)
		}
		h := a.pending(run)[call]
		if _, err := a.ledger.Decide(ctx, a.s, events.Actor{Kind: "key", ID: k.ID}, h.ID, "deny", "", "", h.ArgsSHA256); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/v1/sessions/s1/conversation", "/v1/sessions/s1/timeline", "/v1/sessions/s1/turns/" + run + "/steps",
		"/v1/runs/" + run + "/steps", "/v1/runs/" + run + "/steps/0"} {
		for sc, want := range map[tenant.Scope]string{a.s: "c1=key of c1 c2=key of c2", acme: "c1= c2=key of c2"} {
			var doc any
			if code := a.as(t, sc, path, &doc); code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, code)
			}
			names := map[string]string{}
			var walk func(any)
			walk = func(v any) {
				switch v := v.(type) {
				case []any:
					for _, e := range v {
						walk(e)
					}
				case map[string]any:
					if ds, ok := v["decisions"].([]any); ok && len(ds) == 1 {
						name, _ := ds[0].(map[string]any)["actor_name"].(string)
						names[v["call_id"].(string)] = name
					}
					for _, e := range v {
						walk(e)
					}
				}
			}
			walk(doc)
			if got := "c1=" + names["c1"] + " c2=" + names["c2"]; len(names) != 2 || got != want {
				t.Errorf("%s for %s: %s (%d calls), want %s", path, sc, got, len(names), want)
			}
		}
	}
}

// A message sent into a running run Weftbase holds is a mark of its turn,
// as one steered into a session of an app is.
func TestASteeredMessageIsAMark(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		look := wefttest.ToolCalls(wefttest.Call{Name: "look", ID: "l1", Args: `{}`})
		a := newHeldAgent(t, db, &otel.ContentConfig{}, look, wefttest.Say("Done."))
		run, err := a.ledger.Admit(context.Background(), a.s, events.System,
			sessions.AdmitRequest{Agent: "support", SessionID: "s1", Input: wire.Input{Prompt: "Look."}})
		if err != nil {
			t.Fatal(err)
		}
		a.exec(run, core.Prompt("Look."), wefttest.SteerAt(0, core.User("Only March."), core.User("In euros.")))
		var conv conversationDoc
		a.as(t, a.s, "/v1/sessions/s1/conversation", &conv)
		var line timelineDoc
		a.as(t, a.s, "/v1/sessions/s1/timeline", &line)
		if len(conv.Turns) != 1 || line.MarksTotal != 2 || line.Turns[0].Marks != 2 {
			t.Fatalf("%d turns, the timeline has %d marks, want 1 and 2", len(conv.Turns), line.MarksTotal)
		}
		for where, marks := range map[string][]sessionEntry{"conversation": conv.Turns[0].Marks, "timeline": line.Marks} {
			if len(marks) != 2 {
				t.Fatalf("%s: %d marks, want one a message", where, len(marks))
			}
			for i, text := range []string{"Only March.", "In euros."} {
				m := marks[i]
				if m.Kind != "receipt" || m.Record != "event" || m.Event != "steered" || m.Lane != laneSteerQueue || m.TurnKey == nil || *m.TurnKey != conv.Turns[0].Key ||
					m.Fields["input"] != "steer" || m.Fields["state"] != "delivered" || m.Fields["step"] != float64(0) || m.Content["text"] != text || m.At.IsZero() {
					t.Errorf("%s: mark %d = %+v", where, i, m)
				}
			}
		}
	})
	t.Run("no content", func(t *testing.T) {
		a := newHeldAgent(t, sqliteDB(t), nil, wefttest.Say("Hm."), wefttest.Say("Done."))
		run, err := a.ledger.Admit(context.Background(), a.s, events.System,
			sessions.AdmitRequest{Agent: "support", SessionID: "s1", Input: wire.Input{Prompt: "Look."}})
		if err != nil {
			t.Fatal(err)
		}
		a.exec(run, core.Prompt("Look."), wefttest.SteerAt(0, core.User("Only March.")))
		var conv conversationDoc
		a.as(t, a.s, "/v1/sessions/s1/conversation", &conv)
		if ms := conv.Turns[0].Marks; len(ms) != 1 || ms[0].Fields["state"] != "delivered" || ms[0].Content != nil || ms[0].ContentMark != "stripped" {
			t.Errorf("marks = %+v, want one that says its text was left out", ms)
		}
	})
}
