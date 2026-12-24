package obsdb_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weft/thread/threadtest"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// The session cases (weft's record contract §2, §4 kind thread): real
// weft/thread sessions under the pipeline. The session clock stands
// still at fixtureEpoch unless a case moves it, the Storage's secret and
// every message's idempotency key are fixed (obsdbtest.Threads), so the
// ids weft derives — turns, steps, child sessions, forks, and the trace
// of a turn — are the same on every regeneration and are never renumbered.

// sessions is a case's harness: Threads on a clock the case may move.
type sessions struct {
	*obsdbtest.Threads
	clock *threadtest.Clock
	ctx   context.Context
}

func newSessions(t *testing.T, ctx context.Context, start time.Time, defs []*thread.Definition, opts ...thread.StorageOption) sessions {
	clock := threadtest.NewClock(start)
	return sessions{obsdbtest.NewThreads(t, defs, append(opts, thread.WithClock(clock))...), clock, ctx}
}

// farOff is the clock of a session whose approval must still be open
// when the fixture is read: weft caps an approval's life at 90 days, so
// the session lives in 2100.
var farOff = time.Date(2100, 1, 1, 9, 0, 0, 0, time.UTC)

// asks is a tool of one order whose every call a person approves.
func asks(name string, opts ...core.ToolOption) *core.ToolDef {
	return core.Tool(name, "Asks a person first.", func(_ context.Context, in lookupIn) (string, error) {
		return name + " done for " + in.OrderID, nil
	}, opts...)
}

func callOrder(name, id string) wefttest.Call {
	return wefttest.Call{Name: name, ID: id, Args: `{"order_id":"A-1002"}`}
}

// approvalsCase closes one wait each way a wait closes: denied, approved
// by signature, edited then approved, answered by hand, answered by hand
// with an error, expired, and always approved (mints a grant).
func approvalsCase(id string) func(*testing.T, context.Context, *otel.Pipeline, *otlpCapture) []string {
	return func(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
		var script []wefttest.Step
		for i, say := range []string{"I need a photo first.", "Refunded.", "Refunded in part.", "It arrives on Friday.",
			"The carrier is down.", "Nobody answered in time.", "Refunded, and I will not ask again."} {
			script = append(script, wefttest.ToolCalls(callOrder("issue_refund", fmt.Sprintf("r%d", i+1))), wefttest.Say(say))
		}
		alice := thread.ApproverKey{ID: "k_alice", Secret: []byte("alice-secret-alice-secret-alice!")}
		ring, err := thread.NewKeyring(alice)
		if err != nil {
			t.Fatal(err)
		}
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(script...),
			core.Instructions("You are a support agent."), asks("issue_refund", core.RequireApproval(), core.AllowAlways())))
		h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def}, thread.ApproverKeys(ring))
		s := h.Start("", id, def, thread.PublicID("pub_"+id), thread.Metadata(map[string]string{"arena.batch": "b_contract"}))
		who := thread.Actor("agent-7")
		h.Ask(s, "Refund A-1002, please.")
		h.Must(h.Decide(s, "r1").Deny(ctx, "need a photo of the damage", who))
		h.Idle()
		h.Ask(s, "Here is the photo.")
		signed, err := alice.Sign(h.Approval(s, "r2"), core.ApproveToolCall("r2"))
		h.Must(err)
		h.Must(h.Decide(s, "r2").Submit(ctx, signed))
		h.Idle()
		h.Must(s.SetInfo(ctx, thread.Title("Refund desk")))
		h.Ask(s, "Refund half of it.")
		h.Must(h.Decide(s, "r3").Edit(ctx, json.RawMessage(`{"order_id":"A-1002-half"}`), who))
		h.Idle()
		h.Ask(s, "Where is the replacement?")
		h.Must(h.Decide(s, "r4").Resolve(ctx, "in transit, arriving Friday", who))
		h.Idle()
		h.Ask(s, "And the second one?")
		h.Must(h.Decide(s, "r5").ResolveError(ctx, "the carrier did not answer", who))
		h.Idle()
		h.Ask(s, "Then refund that too.")
		h.clock.Advance(25 * time.Hour) // past the 24 h an approval lives by default
		h.Idle()
		h.Ask(s, "I was away. Refund it now.")
		h.Must(h.Decide(s, "r7").ApproveAlways(ctx, who))
		h.Idle()
		return nil
	}
}

// runSessionTurns: a turn of one run, then a turn of two (a tool call,
// then the answer over its result).
func runSessionTurns(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.Say("Hello! How can I help?"),
		wefttest.ToolCalls(callOrder("lookup_order", "l1")), wefttest.Say("Order A-1002 has shipped.")),
		core.Instructions("You are a support agent."), lookupTool()))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_turns", def, thread.PublicID("pub_contract"))
	h.Ask(s, "hi")
	h.Ask(s, "Where is order A-1002?")
	return nil
}

func runSessionTitle(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.Say("Hello! How can I help?"), wefttest.Say("Order 1234 has shipped.")),
		core.Instructions("You are a support agent.")))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_title", def, thread.PublicID("pub_title"))
	h.Ask(s, "hi")
	h.Must(s.SetInfo(ctx, thread.Title("Order desk")))
	h.Ask(s, "Where is order 1234?")
	return nil
}

// runWaitOpen: a turn that waits on two calls, one of them approved
// already, in a session whose approvals are still open; and a session
// whose approval ran out with nothing recorded (its Worker is gone).
func runWaitOpen(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	for _, c := range []struct {
		id    string
		start time.Time
	}{{"s_open", farOff}, {"s_lapsed", fixtureEpoch}} {
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
			wefttest.ToolCalls(callOrder("issue_refund", "r1"), callOrder("send_email", "e1"))),
			core.Instructions("You are a support agent."), asks("issue_refund", core.RequireApproval()), asks("send_email", core.RequireApproval())))
		h := newSessions(t, ctx, c.start, []*thread.Definition{def})
		s := h.Start("", c.id, def)
		h.Ask(s, "Refund A-1002 and email me.")
		h.Must(h.Decide(s, "r1").Approve(ctx, thread.Actor("agent-7")))
		h.Idle()
	}
	return nil
}

// runWaitCanceled: a waiting turn that is canceled, and one a later
// message interrupts. weft writes no closing record for either wait.
func runWaitCanceled(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(callOrder("issue_refund", "r1")), wefttest.ToolCalls(callOrder("issue_refund", "r2")),
		wefttest.Say("Nothing was refunded.")),
		core.Instructions("You are a support agent."), asks("issue_refund", core.RequireApproval())))
	h := newSessions(t, ctx, farOff, []*thread.Definition{def})
	s := h.Start("", "s_canceled", def)
	turn := h.Send(s, "Refund A-1002.")
	h.Idle()
	h.Must(turn.Cancel(ctx, thread.Actor("agent-7")))
	h.Idle()
	h.Ask(s, "Refund it after all.")
	h.Ask(s, "Stop. What was refunded?", thread.BusyInterrupt)
	return nil
}

// runWaitQuorum: a call two of three people must approve: the first
// one's two approvals run it, the second one has one of two.
func runWaitQuorum(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	alice := thread.ApproverKey{ID: "k_alice", Secret: []byte("alice-secret-alice-secret-alice!")}
	bob := thread.ApproverKey{ID: "k_bob", Secret: []byte("bob-secret-bob-secret-bob-secret")}
	ring, err := thread.NewKeyring(alice, bob)
	if err != nil {
		t.Fatal(err)
	}
	def := obsdbtest.Define(t, "ops", pipelineAgent(p, "ops", wefttest.Script(
		wefttest.ToolCalls(callOrder("delete_order", "d1")), wefttest.Say("Deleted."),
		wefttest.ToolCalls(callOrder("delete_order", "d2"))),
		core.Instructions("You run operations."), asks("delete_order", core.RequireApprovers(2))))
	h := newSessions(t, ctx, farOff, []*thread.Definition{def}, thread.ApproverKeys(ring))
	s := h.Start("", "s_quorum", def)
	approve := func(k thread.ApproverKey, call string) {
		signed, err := k.Sign(h.Approval(s, call), core.ApproveToolCall(call))
		h.Must(err)
		h.Must(h.Decide(s, call).Submit(ctx, signed))
		h.Idle()
	}
	h.Ask(s, "Delete A-1002.")
	approve(alice, "d1")
	approve(bob, "d1")
	h.Ask(s, "Delete the next one.")
	approve(alice, "d2")
	return nil
}

// runSubagentChild: a turn that delegates to a child session.
func runSubagentChild(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	analyst := obsdbtest.Define(t, "market-analyst", pipelineAgent(p, "market-analyst",
		wefttest.Script(wefttest.Say("ACME: P/E 18.2, momentum +12%.").WithUsage(core.Usage{InputTokens: 300, OutputTokens: 30})),
		core.Instructions("You analyse markets.")))
	lead := obsdbtest.Define(t, "investment-lead", pipelineAgent(p, "investment-lead", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "market_analyst", ID: "d1", Args: `{"prompt":"Analyse ACME"}`}),
		wefttest.Say("Recommend ACME.")), core.Instructions("You lead investments.")),
		thread.Subagent("market_analyst", "Delegate a market analysis.", analyst, thread.ToolPolicy(core.NoApproval())))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{lead})
	s := h.Start("", "s_lead", lead, thread.PublicID("pub_lead"))
	h.Ask(s, "Analyse ACME and recommend.")
	return nil
}

// runSessionNested: a session step whose model calls a Subagent and a
// tool that calls Generate itself.
func runSessionNested(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	child := pipelineAgent(p, "researcher", wefttest.Script(
		wefttest.Say("It left on Monday.").WithUsage(core.Usage{InputTokens: 100, OutputTokens: 7})), core.Instructions("You research orders."))
	translator := pipelineAgent(p, "translator", wefttest.Script(
		wefttest.Say("Il est parti lundi.").WithUsage(core.Usage{InputTokens: 1000, OutputTokens: 70})), core.Instructions("You translate."))
	translate := core.Tool("translate", "Translate a text.", func(ctx context.Context, in struct {
		Text string `json:"text" jsonschema:"the text"`
	}) (string, error) {
		res, err := translator.Generate(ctx, core.Prompt(in.Text))
		if err != nil {
			return "", err
		}
		return res.Text(), nil
	}, core.NoApproval())
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "research", ID: "q1", Args: `{"prompt":"When did A-1002 ship?"}`}),
		wefttest.ToolCalls(wefttest.Call{Name: "translate", ID: "f1", Args: `{"text":"It left on Monday."}`}),
		wefttest.Say("Il est parti lundi.")),
		core.Instructions("You are a support agent."), translate, core.Subagent("research", "Research an order.", child, core.NoApproval())))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	h.Ask(h.Start("", "s_nested", def), "When did A-1002 ship? In French.")
	return nil
}

// runStepRetried: the first wake is cut off inside the model call, the
// second makes the call again.
func runStepRetried(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	started := make(chan struct{})
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.Hang(), wefttest.Say("Hello again.")), core.Instructions("You are a support agent."),
		core.Tap(func(_ context.Context, ev core.Event) {
			if _, ok := ev.(core.StepStart); ok && started != nil {
				close(started)
				started = nil
			}
		})))
	h := sessions{Threads: obsdbtest.NewIdleThreads(t, []*thread.Definition{def}, thread.WithClock(threadtest.NewClock(fixtureEpoch)))}
	s := h.Start("", "s_retried", def)
	turn := h.Send(s, "hi")
	cut, cancel := context.WithCancel(ctx)
	first := started
	go func() { <-first; cancel() }()
	if _, err := h.Worker.Wake(cut, s.Key()); err == nil {
		t.Fatal("the cut wake ended without an error")
	}
	h.Run()
	if _, err := turn.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	h.Idle()
	return nil
}

// runSessionForked: a fork at the first turn's end, one turn in each.
func runSessionForked(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "trip", pipelineAgent(p, "trip", wefttest.Script(
		wefttest.Say("Lisbon: three days."), wefttest.Say("Porto: two days."), wefttest.Say("Seville: two days.")),
		core.Instructions("You plan trips.")))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_trip", def, thread.PublicID("pub_trip"))
	h.Ask(s, "Plan Lisbon.")
	f, err := s.Fork(ctx, h.leaf(t, s), thread.IdempotencyKey("fork"))
	h.Must(err)
	h.Ask(s, "Add Porto.")
	h.Ask(f, "Add Seville.")
	return nil
}

func (h sessions) leaf(t *testing.T, s *thread.Session) string {
	st, err := s.Status(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st.Leaf
}

// runSessionNamespaces: one session id in two namespaces.
func runSessionNamespaces(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.Say("Hello, Acme."), wefttest.Say("Hello, Globex."), wefttest.Say("Bye, Globex.")),
		core.Instructions("You are a support agent.")))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	a, g := h.Start("acme", "s_same", def), h.Start("globex", "s_same", def)
	h.Ask(a, "hi from acme")
	h.Ask(g, "hi from globex")
	h.Ask(g, "bye")
	return nil
}

// runSessionRestarted: a session deleted and started again under its id:
// turn 1 happens twice.
func runSessionRestarted(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.Say("Hello, first."), wefttest.Say("Hello, second.")), core.Instructions("You are a support agent.")))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	h.Ask(h.Start("", "s_again", def), "hi, first")
	h.Must(h.Session(thread.SessionKey{ID: "s_again"}).Delete(ctx))
	h.Ask(h.Start("", "s_again", def), "hi, second")
	return nil
}

// runStockSession: a weft agent under the app's own OpenTelemetry SDK
// (no weft pipeline, so no weft.record.v on the resource and no log
// record), the app naming the session itself and no turn.
func runStockSession(t *testing.T, ctx context.Context, _ *otel.Pipeline, c *otlpCapture) []string {
	exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(c.url+"/v1/traces"))
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "contract-app"))))
	agt := core.New(wefttest.Script(wefttest.Say("Hello!"),
		wefttest.ToolCalls(callOrder("lookup_order", "l1")), wefttest.Say("It has shipped.")),
		core.Name("support"), core.TracerProvider(tp), core.Instructions("You are a support agent."), lookupTool())
	session := core.Metadata(map[string]string{"weft.session.id": "chat-7"})
	ids := []string{mustRun(t, ctx, agt, core.Prompt("hi"), session).ID,
		mustRun(t, ctx, agt, core.Prompt("Where is A-1002?"), session).ID}
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	return ids
}

// runLedgerTurn: a session kept by Weftbase's own ledger: core runs that
// carry weft.session.id and weft.turn. The first turn waits and is
// resumed by a second run under the same turn number.
func runLedgerTurn(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	agt := pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(callOrder("issue_refund", "r1")), wefttest.Say("Refunded."), wefttest.Say("Anything else?")),
		core.Instructions("You are a support agent."), asks("issue_refund", core.RequireApproval()))
	meta := func(turn string) core.RunOption {
		return core.Metadata(map[string]string{"weft.session.id": "ses_ledger", "weft.turn": turn})
	}
	first := mustRun(t, ctx, agt, core.Prompt("Refund A-1002."), meta("1"))
	second := mustRun(t, ctx, agt, first.Resume(core.ApproveToolCall("r1")), meta("1"))
	third := mustRun(t, ctx, agt, core.Prompt("Thanks."), meta("2"))
	return []string{first.ID, second.ID, third.ID}
}

// runThreadGrants: standing answers of a session: an allow grant used, a
// tool's own rule (approve and refuse), a deny grant, a grant spent
// after two uses, a revocation.
func runThreadGrants(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	command := func(id, c string) wefttest.Step {
		return wefttest.ToolCalls(wefttest.Call{Name: "run_command", ID: id, Args: `{"command":"` + c + `"}`})
	}
	run := core.Tool("run_command", "Run a shell command.", func(_ context.Context, in struct {
		Command string `json:"command" jsonschema:"the command"`
	}) (string, error) {
		return "ran " + in.Command, nil
	}, core.ApprovalRule(func(_ context.Context, c core.ToolCallPart) core.Verdict {
		switch {
		case strings.Contains(string(c.Args), `"ls"`):
			return core.AutoApprove()
		case strings.Contains(string(c.Args), "mkfs"):
			return core.AutoDeny("never from chat")
		}
		return core.AskApprover()
	}), core.AllowAlways())
	def := obsdbtest.Define(t, "sre", pipelineAgent(p, "sre", wefttest.Script(
		command("c1", "kubectl get pods"), command("c2", "ls"), command("c3", "rm -rf /srv/old"), command("c4", "mkfs /dev/sda"),
		wefttest.Say("Pods and the directory listed; the rest was refused."),
		command("x1", "systemctl restart checkout"), command("x2", "systemctl restart checkout"),
		wefttest.Say("Restarted twice."),
	), core.Instructions("You are an SRE shell."), run))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_grants", def)
	var ids []string
	for i, g := range []thread.Grant{
		{Args: []thread.Arg{thread.ArgGlob("/command", "kubectl get *")}},
		{Args: []thread.Arg{thread.ArgGlob("/command", "rm -rf *")}, Deny: true, Reason: "destructive commands are never run from chat"},
		{Args: []thread.Arg{thread.ArgGlob("/command", "systemctl restart *")}, MaxUses: 2},
	} {
		g.Tool = "run_command"
		id, err := s.Grant(ctx, g, thread.Actor("agent-7"), thread.IdempotencyKey(fmt.Sprintf("g%d", i+1)))
		h.Must(err)
		ids = append(ids, id)
		h.Idle()
	}
	h.Ask(s, "List the pods, list the dir, free some space.")
	h.Ask(s, "Restart checkout twice.")
	h.Must(s.Revoke(ctx, ids[0], thread.Actor("agent-7")))
	h.Idle()
	return nil
}

// runThreadBusy: messages sent into a busy session: steered in, queued,
// dropped from the queue, interrupting, rolling back.
func runThreadBusy(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	entered, release := make(chan struct{}, 8), make(chan struct{}, 8)
	metric := core.Tool("check_metric", "Read a metric.", func(context.Context, lookupIn) (string, error) {
		entered <- struct{}{}
		<-release
		return "4120", nil
	}, core.Idempotent(), core.NoApproval())
	check := wefttest.ToolCalls(callOrder("check_metric", "m1"))
	def := obsdbtest.Define(t, "warroom", pipelineAgent(p, "warroom", wefttest.Script(
		check, wefttest.Say("EU only: rps 4120."), // turn 1, steered
		wefttest.Say("In one line: all is well."), // turn 2, queued
		check, wefttest.Say("p99 is 1880 ms."), // turn 4 interrupted, turn 5
		check, wefttest.Say("error rate 2.3%."), // turn 6 rolled back, turn 7
	), core.Instructions("You are the incident analyst."), metric))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_busy", def)
	h.Send(s, "Check the current rps.")
	<-entered
	h.Send(s, "Focus only on the EU region.", thread.BusySteer)
	h.Send(s, "After that, summarise in one line.")
	dropped := h.Send(s, "Never mind this one.")
	h.Must(dropped.Cancel(ctx))
	release <- struct{}{}
	h.Idle()
	for _, c := range []struct {
		first, then string
		busy        thread.BusyPolicy
	}{{"Run a deep analysis.", "Stop, just tell me the p99.", thread.BusyInterrupt},
		{"Run another deep analysis.", "Forget that. What is the error rate?", thread.BusyRollback}} {
		h.Send(s, c.first)
		<-entered
		h.Send(s, c.then, c.busy)
		release <- struct{}{}
		h.Idle()
	}
	return nil
}

// summaryNamed is a summarizer model with a name and prices of its own.
type summaryNamed struct{ core.Model }

func (summaryNamed) Info() core.ModelInfo {
	return core.ModelInfo{Provider: "xai", Name: "summary-mini"}
}

// runThreadCompaction: a pin, a compaction with a summary model of its
// own, an uncompact, a branch that leaves turns behind, a label.
func runThreadCompaction(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	fetch := core.Tool("fetch_doc", "Fetch a document.", func(_ context.Context, in lookupIn) (string, error) {
		return strings.Repeat(in.OrderID+" notes. ", 400), nil
	}, core.NoApproval())
	def := obsdbtest.Define(t, "research", pipelineAgent(p, "research", wefttest.Script(
		wefttest.ToolCalls(callOrder("fetch_doc", "f1")), wefttest.Say("Read raft."),
		wefttest.ToolCalls(callOrder("fetch_doc", "f2")), wefttest.Say("Read crdt."), wefttest.Say("Back at raft.")),
		core.Instructions("You are a research assistant."), fetch),
		thread.Compaction(thread.CompactionConfig{KeepRecent: 200, SummaryModel: summaryNamed{wefttest.Script(
			wefttest.Say("SUMMARY: raft and CRDTs read.").WithUsage(core.Usage{InputTokens: 1800, OutputTokens: 60}))}}))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_compact", def, thread.PublicID("pub_compact"))
	h.Ask(s, "Fetch the raft document.")
	raft := h.leaf(t, s)
	for e, err := range s.Entries(ctx) {
		h.Must(err)
		if e.Kind == thread.KindTurn { // the first message
			h.Must(s.Pin(ctx, e.ID))
			break
		}
	}
	h.Idle()
	h.Ask(s, "Fetch the crdt document.")
	if _, err := h.Worker.Compact(ctx, s.Key()); err != nil {
		t.Fatal(err)
	}
	h.Idle()
	h.Must(s.Uncompact(ctx))
	h.Idle()
	h.Must(s.Branch(ctx, raft))
	h.Must(s.Label(ctx, raft, "after-raft"))
	h.Idle()
	h.Ask(s, "What about raft again?")
	return nil
}

// runThreadHeld: a session with a grant and no turn: its record names no
// turn.
func runThreadHeld(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	def := obsdbtest.Define(t, "sre", pipelineAgent(p, "sre", wefttest.Script(), core.Instructions("You are an SRE shell.")))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_held", def, thread.PublicID("pub_held"))
	_, err := s.Grant(ctx, thread.Grant{Tool: "run_command", Args: []thread.Arg{thread.ArgGlob("/command", "kubectl get *")}}, thread.IdempotencyKey("g1"))
	h.Must(err)
	h.Idle()
	return nil
}

// runCallResolved: a refund whose outcome nobody knew, a person who says it
// was done, and a turn whose model reads that as weft's own message.
func runCallResolved(t *testing.T, ctx context.Context, p *otel.Pipeline, _ *otlpCapture) []string {
	refund := core.Tool("issue_refund", "Refund an order.", func(context.Context, lookupIn) (string, error) {
		return "", fmt.Errorf("%w: the bank did not answer", core.ErrOutcomeUnknown)
	}, core.NoApproval())
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(callOrder("issue_refund", "r1")), wefttest.Say("I could not confirm the refund."), wefttest.Say("It is paid.")),
		core.Instructions("You are a support agent."), refund))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	s := h.Start("", "s_resolved", def)
	h.Ask(s, "Refund A-1002, please.")
	calls, err := s.UnknownCalls(ctx)
	h.Must(err)
	if len(calls) != 1 {
		t.Fatalf("%d unknown calls, want one", len(calls))
	}
	h.Must(h.Storage.UnknownCall(calls[0].ID).Done(ctx, "refund re_123, 40 EUR", thread.Actor("lea")))
	h.Idle()
	h.Ask(s, "Is it paid now?")
	return nil
}

// sessionGenCases are the session cases; their fixture minutes follow
// genCases' own.
func sessionGenCases() []genCase {
	content := []otel.DestOption{otel.Content(otel.ContentConfig{})}
	return []genCase{
		{name: "session_turns", session: true, dest: content, run: runSessionTurns},
		{name: "session_title", session: true, run: runSessionTitle},
		{name: "wait_closed", session: true, dest: content, run: approvalsCase("s_closed")},
		{name: "wait_closed_content_off", session: true, run: approvalsCase("s_closed_off")},
		{name: "wait_open", session: true, dest: content, run: runWaitOpen},
		{name: "wait_canceled", session: true, dest: content, run: runWaitCanceled},
		{name: "wait_quorum", session: true, dest: content, run: runWaitQuorum},
		{name: "subagent_child", session: true, dest: content, run: runSubagentChild},
		{name: "session_nested", session: true, dest: content, run: runSessionNested},
		{name: "step_retried", session: true, dest: content, run: runStepRetried},
		{name: "session_forked", session: true, dest: content, run: runSessionForked},
		{name: "session_namespaces", session: true, dest: content, run: runSessionNamespaces},
		{name: "session_restarted", session: true, dest: content, run: runSessionRestarted},
		{name: "stock_session", run: runStockSession},
		{name: "ledger_turn", dest: content, run: runLedgerTurn},
		{name: "thread_grants", session: true, dest: content, run: runThreadGrants},
		{name: "thread_busy", session: true, dest: content, run: runThreadBusy},
		{name: "thread_compaction", session: true, dest: content, run: runThreadCompaction},
		{name: "thread_held", session: true, dest: content, run: runThreadHeld},
		{name: "call_resolved", session: true, dest: content, run: runCallResolved},
	}
}

// threadLine is one session record as checkSessionEvents compares it:
// "<run id> <kind> <weft.content> <body without at and kind>", the run
// id empty (the line starts with a space) for a record filed under none.
type threadLine struct {
	session obsdb.SessionKey
	time    uint64
	text    string
}

// newThreadLine builds a threadLine from a stored or exported record.
func newThreadLine(t testing.TB, where string, ns uint64, session obsdb.SessionKey, runID, content, body string) (threadLine, string) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s: a thread record's body is not JSON: %v", where, err)
	}
	delete(m, "at")
	kind := fmt.Sprint(m["kind"])
	delete(m, "kind")
	bb, _ := json.Marshal(m)
	return threadLine{session, ns, fmt.Sprintf("%s %v %s %s", runID, kind, content, bb)}, kind
}

// sortThreadLines orders a case's thread records by time, a tie by the
// line itself: the same order from logs.json and from either backend.
func sortThreadLines(lines []threadLine) []threadLine {
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].time != lines[j].time {
			return lines[i].time < lines[j].time
		}
		return lines[i].text < lines[j].text
	})
	return lines
}

// threadRecordsOf reads a case's thread records from its logs.json:
// "<run id> <kind> <weft.content> <body without at>", in arrival order.
func threadRecordsOf(t testing.TB, dir string) []threadLine {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "logs.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var req collogspb.ExportLogsServiceRequest
	if err := protojson.Unmarshal(b, &req); err != nil {
		t.Fatalf("%s/logs.json: %v", dir, err)
	}
	var lines []threadLine
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, r := range sl.GetLogRecords() {
				if kvString(r.Attributes, "weft.record") != "thread" {
					continue
				}
				l, kind := newThreadLine(t, dir, r.GetTimeUnixNano(),
					obsdb.SessionKey{Namespace: kvString(r.Attributes, "weft.session.namespace"), ID: kvString(r.Attributes, "weft.session.id")}, kvString(r.Attributes, "weft.run.id"),
					kvString(r.Attributes, "weft.content"), r.GetBody().GetStringValue())
				if want := "weft.thread." + kind; r.GetEventName() != want {
					t.Errorf("%s: a thread record of kind %v has event name %q", dir, kind, r.GetEventName())
				}
				lines = append(lines, l)
			}
		}
	}
	return sortThreadLines(lines)
}

// TestThreadRecordKindsHaveFixtures: every session record kind weft
// writes appears in some case, and no case holds another.
func TestThreadRecordKindsHaveFixtures(t *testing.T) {
	kinds := threadKinds(t)
	seen := map[string]bool{}
	dirs, err := os.ReadDir(contractDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		for _, l := range threadRecordsOf(t, filepath.Join(contractDir, d.Name())) {
			f := strings.SplitN(l.text, " ", 3) // run id ("" for a record filed under none), kind, …
			seen[f[1]] = true
			if !slices.Contains(kinds, f[1]) {
				t.Errorf("%s holds session record kind %q, which weft does not write", d.Name(), f[1])
			}
		}
	}
	for _, k := range kinds {
		if !seen[k] {
			t.Errorf("no contract fixture holds a session record of kind %s", k)
		}
	}
}
