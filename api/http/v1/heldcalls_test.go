package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// realSessions runs weft sessions that export into a server over db.
type realSessions struct {
	*obsdbtest.Threads
	t *testing.T
	p *otel.Pipeline
	h http.Handler
}

func newRealSessions(t *testing.T, db obsdb.DB, content *otel.ContentConfig) *realSessions {
	t.Helper()
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	api := New(DB(db))
	t.Cleanup(func() { _ = api.Close() })
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	var opts []otel.DestOption
	if content != nil {
		opts = append(opts, otel.Content(*content))
	}
	p, err := exporter.Start(context.Background(), otel.NoGlobal(), otel.NoEnv(), otel.Service("app"), otel.OTLP(srv.URL+"/otlp", opts...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return &realSessions{t: t, p: p, h: api.Handler()}
}

func (r *realSessions) agent(name string, script []wefttest.Step, opts ...core.Option) *core.Agent {
	return core.New(wefttest.Script(script...), append(opts, core.Name(name), core.TracerProvider(r.p.TracerProvider()), core.LoggerProvider(r.p.LoggerProvider()))...)
}

func (r *realSessions) get(path string, doc any) string {
	r.t.Helper()
	r.Idle()
	r.Must(r.p.ForceFlush(context.Background()))
	code, _, body := get(r.t, r.h, "/weftbase"+path)
	if code != http.StatusOK {
		r.t.Fatalf("GET %s = %d %s", path, code, body)
	}
	if doc != nil {
		decode(r.t, body, doc)
	}
	return body
}

func heldTool(name string, opts ...core.ToolOption) *core.ToolDef {
	return core.Tool(name, "Does "+name+".", func(_ context.Context, in struct {
		OrderID string `json:"order_id"`
	}) (string, error) {
		return name + " " + in.OrderID, nil
	}, opts...)
}

func orderCall(name, id, order string) wefttest.Call {
	return wefttest.Call{Name: name, ID: id, Args: `{"order_id":"` + order + `"}`}
}

// heldStep is what of a step these tests read.
type heldStep struct {
	Status    string         `json:"status"`
	ToolCalls []stepToolCall `json:"tool_calls"`
	Children  []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"children"`
}

// line is a held call on one line: what it is, how it stands and every
// answer.
func (h heldCall) line() string {
	step := "?"
	if h.Step != nil {
		step = fmt.Sprint(*h.Step)
	}
	s := fmt.Sprintf("%s %s@%s %s %d/%d", h.Tool, h.CallID, step, h.State, h.ApproversCounted, h.ApproversNeeded)
	for _, d := range h.Decisions {
		s += fmt.Sprintf(" [%s via %s by %s", d.Outcome, d.Via, d.Who)
		for _, w := range []string{d.Reason, d.Result, d.Badge} {
			if w != "" {
				s += ": " + w
			}
		}
		if !d.Applied {
			s += " (not applied)"
		}
		s += "]"
	}
	return s
}

func heldLines(calls []heldCall) []string {
	out := []string{}
	for _, h := range calls {
		out = append(out, h.line())
	}
	return out
}

// TestHeldCalls: a session's held calls in the conversation, the turn,
// the step, the run page, the timeline and the export say the same, from
// the moment they wait to the last answer.
func TestHeldCalls(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		ctx := context.Background()
		r := newRealSessions(t, db, &otel.ContentConfig{})
		def := obsdbtest.Define(t, "support", r.agent("support", []wefttest.Step{
			wefttest.ToolCalls(orderCall("refund", "c1", "A-1"), orderCall("email", "c2", "A-1")), wefttest.Say("done"),
			wefttest.ToolCalls(orderCall("refund", "d1", "A-2"), orderCall("refund", "d2", "A-3")), wefttest.Say("done"),
			wefttest.ToolCalls(orderCall("email", "g1", "banned")), wefttest.Say("done"),
		}, heldTool("refund", core.RequireApproval()), heldTool("email", core.RequireApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := r.Start("", "s_held", def)
		ann := thread.Actor("ann")

		r.Ask(s, "two calls")
		var conv conversationDoc
		r.get("/v1/sessions/s_held/conversation", &conv)
		turn := conv.Turns[0]
		if got, want := heldLines(turn.Waits), []string{"refund c1@0 waiting 0/1", "email c2@0 waiting 0/1"}; !slices.Equal(got, want) {
			t.Fatalf("waits = %q, want %q", got, want)
		}
		weft := r.Approval(s, "c1")
		if w := turn.Waits[0]; string(w.Args) != string(weft.Call.Args) || w.WaitID == "" || !w.ExpiresAt.Equal(weft.ExpiresAt) ||
			w.Answer == nil || w.Answer.Here || w.Answer.Reason != answeredByApp || !slices.Equal(w.NotRecorded, []string{partReason, partDeciders}) {
			t.Errorf("the waiting call = %+v; weft has %+v", w, weft)
		}
		if turn.Status != "waiting" || turn.ApprovalsOutcome != approvalsPending || turn.WaitedMS != 0 || turn.DurationMS != nil {
			t.Errorf("the turn is %s, %s, waited %d ms", turn.Status, turn.ApprovalsOutcome, turn.WaitedMS)
		}
		stepPath := "/v1/sessions/s_held/turns/" + turn.Key + "/steps/0"
		var step heldStep
		r.get(stepPath, &step)
		if step.Status != "waiting" || len(step.ToolCalls) != 2 {
			t.Fatalf("the step is %s with %d calls, want waiting with 2", step.Status, len(step.ToolCalls))
		}
		for _, c := range step.ToolCalls {
			if !c.Pending || len(c.Approvals) != 1 || c.Approvals[0].State != "waiting" || c.Approvals[0].Answer == nil || string(c.Args) != `{"order_id":"A-1"}` {
				t.Errorf("a waiting call of the step = %+v", c)
			}
		}

		for _, q := range []string{"tool=refund", "q=email"} {
			var found struct{ Runs []runRow }
			r.get("/v1/runs?"+q, &found)
			if n := len(found.Runs); n != 1 {
				t.Errorf("the search %s finds %d runs, want the one whose call waits", q, n)
			}
		}

		r.Must(r.Decide(s, "c1").Approve(ctx, ann))
		r.Idle()
		r.Must(r.Decide(s, "c2").Deny(ctx, "no mail", thread.Actor("ben")))
		r.Ask(s, "resolve and edit")
		r.Must(r.Decide(s, "d1").Resolve(ctx, "by hand", ann))
		r.Must(r.Decide(s, "d2").Edit(ctx, json.RawMessage(`{"order_id":"A-3b"}`), ann))
		r.Idle()
		_, err := s.Grant(ctx, thread.Grant{Tool: "email", Deny: true, Reason: "never"}, ann, thread.IdempotencyKey("ban"))
		r.Must(err)
		r.Ask(s, "a banned one")

		want := map[int][]string{
			1: {"refund c1@0 approved 1/1 [approve via user by ann]", "email c2@0 denied 0/1 [deny via user by ben: no mail]"},
			2: {"refund d1@0 resolved 0/1 [resolve via user by ann: by hand]", "refund d2@0 edited 0/1 [edit via user by ann]", "refund d2@0 approved 1/1"},
			// The grant that denied it: weft 0.28.0 records its use as
			// "approved" (a gap of its export).
			3: {"email g1@0 denied 0/0 [deny via grant by ann: never]"},
		}
		conv = conversationDoc{}
		r.get("/v1/sessions/s_held/conversation", &conv)
		for _, turn := range conv.Turns {
			if got := heldLines(turn.Waits); !slices.Equal(got, want[turn.Turn]) {
				t.Errorf("turn %d waits = %q, want %q", turn.Turn, got, want[turn.Turn])
			}
			denied := 0
			for _, h := range turn.Waits {
				if h.State == "denied" {
					denied++
				}
				if h.Answer != nil || (h.Args == nil) != (h.RevisionOf != "") {
					t.Errorf("turn %d: %+v", turn.Turn, h)
				}
			}
			if int(turn.Denied) != denied {
				t.Errorf("turn %d counts %d denied calls, want %d", turn.Turn, turn.Denied, denied)
			}
			// The step has them on its calls, and the run page says who.
			step = heldStep{}
			r.get("/v1/sessions/s_held/turns/"+turn.Key+"/steps/0", &step)
			var onStep []string
			for _, c := range step.ToolCalls {
				if onStep = append(onStep, heldLines(c.Approvals)...); c.Pending {
					t.Errorf("turn %d: call %s still waits", turn.Turn, c.CallID)
				}
			}
			if turn.Turn == 1 { // it ran after its approval, in no run; its result is on the step that asked
				if a, b := step.ToolCalls[0], step.ToolCalls[1]; a.Result == nil || a.Result.Content != "refund A-1" || a.Span == nil || b.Result == nil || !b.Result.IsError || b.Span != nil {
					t.Errorf("the decided calls = %+v", step.ToolCalls)
				}
			}
			if !slices.Equal(onStep, want[turn.Turn]) || step.Status == "waiting" {
				t.Errorf("turn %d, step 0 is %s with %q, want %q", turn.Turn, step.Status, onStep, want[turn.Turn])
			}
		}
		var page struct{ Decided decisionDoc }
		r.get("/v1/runs/"+*conv.Turns[1].FirstRunID, &page)
		if d := page.Decided; d.Source != "session" || callLines(d) != "d1=resolved d2=approved" || d.Calls[0].Result != "by hand" || d.Calls[1].Who != "ann" || d.Calls[1].EditedArgsSHA256 == "" {
			t.Errorf("the run's decided = %+v", d)
		}

		// No surface says a denied call was approved.
		var tl timelineDoc
		r.get("/v1/sessions/s_held/timeline", &tl)
		var entries struct{ Entries []sessionEntry }
		r.get("/v1/sessions/s_held/entries?limit=100", &entries)
		export := r.get("/v1/sessions/s_held/export", nil)
		exported := map[string][]sessionEntry{}
		for _, l := range strings.Split(strings.TrimSpace(export), "\n") {
			var rec struct {
				Record string `json:"record"`
				Number int    `json:"number"`
				Turn   int    `json:"turn"`
				Waits  []heldCall
			}
			var m struct{ Mark sessionEntry }
			if err := json.Unmarshal([]byte(l), &rec); err != nil {
				t.Fatal(err)
			}
			if len(rec.Waits) > 0 && !slices.Equal(heldLines(rec.Waits), want[max(rec.Turn, rec.Number)]) {
				t.Errorf("the export's turn: %s", l)
			}
			if json.Unmarshal([]byte(l), &m) == nil && m.Mark.Kind != "" {
				exported["export"] = append(exported["export"], m.Mark)
			}
		}
		for where, marks := range map[string][]sessionEntry{"timeline": tl.Marks, "entries": entries.Entries, "export": exported["export"]} {
			uses := 0
			for _, m := range marks {
				if m.Kind == "grant.use" {
					if uses++; m.State != "denied" || m.Fields["outcome"] != "denied" {
						t.Errorf("%s: the deny grant's use reads %q, %v", where, m.State, m.Fields["outcome"])
					}
				}
			}
			if uses != 1 {
				t.Errorf("%s has %d uses of a grant, want 1", where, uses)
			}
		}
	})
}

// TestHeldCallsWithoutContent: with no content exported, what a decision
// said is not recorded, and neither are the arguments.
func TestHeldCallsWithoutContent(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, nil)
		def := obsdbtest.Define(t, "support", r.agent("support", []wefttest.Step{wefttest.ToolCalls(orderCall("refund", "c1", "A-1")), wefttest.Say("done")},
			heldTool("refund", core.RequireApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := r.Start("", "s_off", def)
		r.Ask(s, "refund it")
		r.Must(r.Decide(s, "c1").Deny(context.Background(), "no", thread.Actor("ann")))
		var conv conversationDoc
		r.get("/v1/sessions/s_off/conversation", &conv)
		w := conv.Turns[0].Waits
		if got := heldLines(w); !slices.Equal(got, []string{"refund c1@0 denied 0/1 [deny via user by : not_recorded]"}) {
			t.Fatalf("waits = %q", got)
		}
		if w[0].Args != nil || !slices.Contains(w[0].NotRecorded, partArgs) {
			t.Errorf("args = %s, not recorded %v", w[0].Args, w[0].NotRecorded)
		}
	})
}

// TestHeldCallOfAChildSession: a subagent session's open call is its parent's
// too, on the call that started the subagent.
func TestHeldCallOfAChildSession(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		child := obsdbtest.Define(t, "clerk", r.agent("clerk", []wefttest.Step{wefttest.ToolCalls(orderCall("refund", "r1", "A-1")), wefttest.Say("refunded")},
			heldTool("refund", core.RequireApproval())))
		lead := obsdbtest.Define(t, "lead", r.agent("lead", []wefttest.Step{
			wefttest.ToolCalls(wefttest.Call{Name: "clerk", ID: "h1", Args: `{"prompt":"refund A-1"}`}), wefttest.Say("all done")}),
			thread.Subagent("clerk", "Ask the clerk.", child, thread.ToolPolicy(core.NoApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{lead})
		s := r.Start("", "s_lead", lead)
		r.Send(s, "Refund it.")
		r.Idle()
		var conv conversationDoc
		r.get("/v1/sessions/s_lead/conversation", &conv)
		w := conv.Turns[0].Waits
		if len(w) != 1 || w[0].line() != "refund r1@0 waiting 0/1" || w[0].SubagentCallID != "h1" || w[0].SessionID != r.Child(s) || conv.Turns[0].Status != "waiting" {
			t.Fatalf("the parent's turn is %s with %+v", conv.Turns[0].Status, w)
		}
		var step heldStep
		r.get("/v1/sessions/s_lead/turns/"+conv.Turns[0].Key+"/steps/0", &step)
		if c := step.ToolCalls; len(c) != 1 || c[0].CallID != "h1" || !c[0].Pending || len(c[0].Approvals) != 1 || step.Status != "waiting" {
			t.Errorf("the parent's step is %s with %+v", step.Status, step.ToolCalls)
		}
	})
}

// TestHeldCallOfASubagent: a run inside a tool call has nobody to wait
// for it: its call is shown on its own step, as one nothing can answer.
func TestHeldCallOfASubagent(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		child := r.agent("research", []wefttest.Step{wefttest.ToolCalls(orderCall("refund", "r1", "A-1"))}, heldTool("refund", core.RequireApproval()))
		def := obsdbtest.Define(t, "lead", r.agent("lead", []wefttest.Step{
			wefttest.ToolCalls(wefttest.Call{Name: "research", ID: "h1", Args: `{"prompt":"look"}`}), wefttest.Say("it asked")},
			core.Subagent("research", "Research.", child, core.NoApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := r.Start("", "s_sub", def)
		r.Ask(s, "look")
		var conv conversationDoc
		r.get("/v1/sessions/s_sub/conversation", &conv)
		if turn := conv.Turns[0]; turn.Status != "succeeded" || len(turn.Waits) != 0 {
			t.Errorf("the turn is %s and waits for %+v, want it over", turn.Status, turn.Waits)
		}
		var step heldStep
		body := r.get("/v1/sessions/s_sub/turns/"+conv.Turns[0].Key+"/steps/0", &step)
		if len(step.ToolCalls) != 1 || step.ToolCalls[0].Pending || len(step.Children) != 1 || step.Children[0].Status != "waiting" {
			t.Fatalf("the parent's step = %s", body)
		}
		var inner heldStep
		r.get("/v1/runs/"+url.PathEscape(step.Children[0].ID)+"/steps/0", &inner)
		c := inner.ToolCalls
		if len(c) != 1 || !c[0].Pending || len(c[0].Approvals) != 1 || c[0].Approvals[0].Answer == nil || c[0].Approvals[0].Answer.Reason != answeredByNobody {
			t.Errorf("the subagent's step = %+v", c)
		}
	})
}

// TestHeldCallsEnded: a message that interrupts or rolls back a waiting
// turn ends its wait, as a turn after a canceled one does.
func TestHeldCallsEnded(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		var script []wefttest.Step
		for _, id := range []string{"a", "b", "c"} {
			script = append(script, wefttest.ToolCalls(orderCall("refund", id, "A-1")))
		}
		def := obsdbtest.Define(t, "support", r.agent("support", append(script, wefttest.Say("done")), heldTool("refund", core.RequireApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := r.Start("", "s_ended", def)
		r.Ask(s, "one")
		r.Send(s, "two", thread.BusyInterrupt)
		r.Idle()
		r.Send(s, "three", thread.BusyRollback)
		r.Idle()
		r.Must(s.Turn(r.Approval(s, "c").Turn).Cancel(context.Background(), thread.Actor("ann")))
		r.Ask(s, "four")
		var doc turnsDoc
		r.get("/v1/sessions/s_ended/turns", &doc)
		var got []string
		for _, turn := range doc.Turns {
			by := ""
			if turn.EndedBy != nil {
				by = fmt.Sprintf(" %s by %d", turn.EndedBy.Policy, turn.EndedBy.Turn)
			}
			for _, h := range turn.Waits {
				got = append(got, fmt.Sprintf("%d %s %v%s", turn.Turn, h.State, h.Answer != nil, by))
			}
			if turn.Status == "waiting" || turn.Waiting != nil {
				t.Errorf("turn %d waits", turn.Turn)
			}
		}
		if want := []string{"1 ended false interrupt by 2", "2 ended false rollback by 3", "3 ended false"}; !slices.Equal(got, want) {
			t.Errorf("waits = %q, want %q", got, want)
		}
	})
}
