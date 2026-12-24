package obsdb_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/observe/local"
)

// asWeft drives a real session and compares, whenever it is asked to,
// what each store says of the session's approvals with what weft does.
type asWeft struct {
	*obsdbtest.Threads
	t   testing.TB
	ctx context.Context
	p   *otel.Pipeline
	c   *otlpCapture
	dbs map[string]obsdb.DB
}

func newAsWeft(t *testing.T) *asWeft {
	t.Helper()
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	h := &asWeft{t: t, ctx: context.Background(), c: &otlpCapture{}, dbs: map[string]obsdb.DB{"sqlite": openFreshSQLite(t)}}
	if os.Getenv("WEFT_CLICKHOUSE_DSN") != "" {
		h.dbs["clickhouse"] = openFreshClickHouse(t)
	}
	srv := httptest.NewServer(h.c)
	t.Cleanup(srv.Close)
	p, err := local.Start(h.ctx, otel.NoGlobal(), otel.NoEnv(), otel.Service("app"), otel.OTLP(srv.URL, otel.Content(otel.ContentConfig{})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(h.ctx) })
	h.p = p
	return h
}

func (h *asWeft) serve(def *thread.Definition, opts ...thread.StorageOption) {
	h.Threads = obsdbtest.NewThreads(h.t, []*thread.Definition{def}, opts...)
}

// store hands the stores what was exported so far.
func (h *asWeft) store() {
	h.t.Helper()
	h.Idle()
	h.Must(h.p.ForceFlush(h.ctx))
	tr, lg := h.c.merged()
	for _, db := range h.dbs {
		h.Must(db.Write(h.ctx, obsdb.Batch{Spans: obsdb.FromOTLPTraces(tr), Records: obsdb.FromOTLPLogs(lg)}))
	}
}

// turns are the session's turns as each store has them, once stored.
func (h *asWeft) turns(s *thread.Session, check func(store string, ts []obsdb.Turn)) {
	h.t.Helper()
	h.store()
	for name, db := range h.dbs {
		p, err := db.Turns(h.ctx, obsdb.TurnQuery{Session: obsdb.SessionKey(s.Key()), Limit: 100})
		h.Must(err)
		check(name, p.Turns)
	}
}

var weftStates = map[core.Outcome]obsdb.ApprovalState{core.OutcomeApprove: obsdb.ApprovalApproved, core.OutcomeDeny: obsdb.ApprovalDenied,
	core.OutcomeEdit: obsdb.ApprovalEdited, core.OutcomeResolve: obsdb.ApprovalResolved, core.OutcomeResolveError: obsdb.ApprovalResolveError,
	core.OutcomeExpired: obsdb.ApprovalExpired, core.OutcomeCanceled: obsdb.ApprovalEnded}

// weftSays is the session's own history: a line per approval opened, per
// answer kept as evidence and per use of a grant.
func (h *asWeft) weftSays(s *thread.Session) (approvals, evidence, grants []string) {
	at := map[string]int{}
	for e, err := range s.ApprovalAudit(h.ctx) {
		h.Must(err)
		switch e.Kind {
		case thread.AuditRequested:
			at[e.ApprovalID] = len(approvals)
			approvals = append(approvals, e.Tool+" "+string(obsdb.ApprovalWaiting)+" by ")
		case thread.AuditClosed:
			approvals[at[e.ApprovalID]] = fmt.Sprintf("%s %s by %s", e.Tool, weftStates[e.Outcome], e.Actor)
		case thread.AuditDecision:
			if !e.Applied {
				evidence = append(evidence, fmt.Sprintf("%s %s refused:%v", e.Outcome, e.Actor, e.Refused != nil))
			}
		case thread.AuditGrantUse:
			grants = append(grants, fmt.Sprintf("%s deny:%v", e.Tool, e.Deny))
		}
	}
	slices.Sort(grants) // a turn lists what had a request first
	return approvals, evidence, grants
}

func storeSays(ts []obsdb.Turn) (approvals, evidence, grants []string) {
	for _, tn := range ts {
		by := map[string]string{} // by approval
		for _, a := range tn.Approvals {
			if a.Subagent != "" {
				continue
			}
			who := ""
			if a.Revises != "" && a.State == obsdb.ApprovalApproved {
				who = by[a.Revises] // who edits it approves it
			}
			for _, d := range a.Decisions {
				switch {
				case d.Via == "grant":
					grants = append(grants, fmt.Sprintf("%s deny:%v", a.Tool, d.Outcome == "deny"))
				case !d.Applied:
					evidence = append(evidence, fmt.Sprintf("%s %s refused:%v", d.Outcome, d.Who, d.Refused != ""))
				case a.State != obsdb.ApprovalWaiting:
					who = d.Who
				}
			}
			if by[a.ID] = who; a.ID != "" {
				approvals = append(approvals, fmt.Sprintf("%s %s by %s", a.Tool, a.State, who))
			}
		}
	}
	slices.Sort(grants) // a turn lists what had a request first
	return approvals, evidence, grants
}

// agree fails unless the stores tell the session's history as weft does,
// and its open approvals as Session.ToolApprovals does.
func (h *asWeft) agree(s *thread.Session, when string) {
	h.t.Helper()
	h.Idle()
	open, err := s.ToolApprovals(h.ctx)
	h.Must(err)
	var waits []string
	for _, a := range open {
		waits = append(waits, fmt.Sprintf("%s/%s %s %d/%d %d", a.Session.ID, a.Call.ID, a.Call.Name, len(a.Approved), a.Approvers, a.ExpiresAt.Unix()))
	}
	st, err := s.Status(h.ctx)
	h.Must(err)
	asked := slices.DeleteFunc(slices.Clone(open), func(a thread.ToolApproval) bool { return a.Session.ID != s.Key().ID })
	approvals, evidence, grants := h.weftSays(s)
	want := map[string][]string{"approvals": approvals, "evidence": evidence, "grant uses": grants, "waiting": waits}
	h.turns(s, func(store string, ts []obsdb.Turn) {
		h.t.Helper()
		got := map[string][]string{}
		got["approvals"], got["evidence"], got["grant uses"] = storeSays(ts)
		for _, tn := range ts {
			for _, a := range tn.Approvals {
				if a.State == obsdb.ApprovalWaiting {
					got["waiting"] = append(got["waiting"], fmt.Sprintf("%s/%s %s %d/%d %d", a.Session.ID, a.CallID, a.Tool, a.Approved, a.Needed, a.Expires.Unix()))
				}
				if a.Step < 0 || a.Run == "" {
					h.t.Errorf("%s, %s: no step for %+v", when, store, a)
				}
			}
		}
		for what, w := range want {
			if !slices.Equal(got[what], w) {
				h.t.Errorf("%s, %s: %s = %q; weft says %q", when, store, what, got[what], w)
			}
		}
		all, err := h.dbs[store].OpenWaits(h.ctx, obsdb.OpenWaitQuery{Limit: 100})
		h.Must(err)
		var own []string
		for _, w := range all.Waits {
			if w.Session == obsdb.SessionKey(s.Key()) {
				own = append(own, w.CallID)
			}
			if last := ts[len(ts)-1]; w.Session == last.Session && (w.Turn != last.Key || w.Position != last.Position || w.Agent != last.Agent() ||
				w.Service != "app" || !slices.ContainsFunc(last.Approvals, func(a obsdb.Approval) bool { return reflect.DeepEqual(a, w.Approval) })) {
				h.t.Errorf("%s, %s: the open wait %+v is not as its turn has it: %+v", when, store, w, last.Approvals)
			}
		}
		slices.Sort(own)
		wantOwn := make([]string, len(asked))
		for i, a := range asked {
			wantOwn[i] = a.Call.ID
		}
		slices.Sort(wantOwn)
		if !slices.Equal(own, wantOwn) || all.More {
			h.t.Errorf("%s, %s: open waits %q (more: %v); weft says %q", when, store, own, all.More, wantOwn)
		}
		last := ts[len(ts)-1]
		if n := len(waits); (last.Status == obsdb.TurnWaiting) != (n > 0) || n > 0 && last.Waiting.Count != n {
			h.t.Errorf("%s, %s: the turn is %s for %+v; weft has %d open (%+v)", when, store, last.Status, last.Waiting, n, st)
		}
	})
}

// TestApprovalsAsWeft: every way an approval closes.
func TestApprovalsAsWeft(t *testing.T) {
	alice := thread.ApproverKey{ID: "k_alice", Secret: []byte("alice-secret-alice-secret-alice!")}
	bob := thread.ApproverKey{ID: "k_bob", Secret: []byte("bob-secret-bob-secret-bob-secret")}
	ring, err := thread.NewKeyring(alice, bob)
	if err != nil {
		t.Fatal(err)
	}
	h := newAsWeft(t)
	call := func(name, id, order string) wefttest.Call {
		return wefttest.Call{Name: name, ID: id, Args: `{"order_id":"` + order + `"}`}
	}
	ruled := core.ApprovalRule(func(_ context.Context, c core.ToolCallPart) core.Verdict {
		switch {
		case strings.Contains(string(c.Args), "small"):
			return core.AutoApprove()
		case strings.Contains(string(c.Args), "never"):
			return core.AutoDeny("not that one")
		}
		return core.AskApprover()
	})
	def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(
		// Two calls of one step, and the next step repeats an id.
		wefttest.ToolCalls(call("refund", "c1", "A-1"), call("email", "c2", "A-1")),
		wefttest.ToolCalls(call("refund", "c1", "A-2")), wefttest.Say("done 1"),
		wefttest.ToolCalls(call("refund", "d1", "A-3"), call("refund", "d2", "A-4"), call("refund", "d3", "A-5")), wefttest.Say("done 2"),
		wefttest.ToolCalls(call("wipe", "q1", "A-6")), wefttest.Say("done 3"),
		wefttest.ToolCalls(call("wipe", "q2", "A-7")), wefttest.Say("done 4"),
		wefttest.ToolCalls(call("ruled", "r1", "small"), call("ruled", "r2", "never"), call("ruled", "r3", "A-8")), wefttest.Say("done 5"),
		wefttest.ToolCalls(call("email", "g1", "banned"), call("ruled", "g2", "granted")), wefttest.Say("done 6"),
		wefttest.ToolCalls(call("email", "g3", "A-9")), wefttest.Say("done 7"),
	), asks("refund", core.RequireApproval()), asks("email", core.RequireApproval()), asks("wipe", core.RequireApprovers(2)), asks("ruled", ruled, core.AllowAlways())))
	h.serve(def, thread.ApproverKeys(ring))
	s := h.Start("acme", "s_all", def)
	ann, ben := thread.Actor("ann"), thread.Actor("ben")
	sign := func(k thread.ApproverKey, id string, d core.Decision) {
		t.Helper()
		signed, err := k.Sign(h.Approval(s, id), d)
		h.Must(err)
		h.Must(h.Decide(s, id).Submit(h.ctx, signed))
		h.Idle()
	}

	h.Ask(s, "two calls")
	h.agree(s, "both wait")
	first := h.Approval(s, "c1")
	h.Must(h.Decide(s, "c1").Approve(h.ctx, ann))
	// Refused, or kept as evidence when no worker had read the first.
	if err := h.ToolApproval(first.ID).Deny(h.ctx, "too late", ben); err != nil && !errors.Is(err, thread.ErrApprovalClosed) {
		t.Fatal(err)
	}
	h.agree(s, "one approved") // it ran, in a wake of its own, while the other waits
	h.Must(h.Decide(s, "c2").Deny(h.ctx, "no mail", ben))
	h.Idle()
	h.agree(s, "the next step asks under the same id")
	h.turns(s, func(store string, ts []obsdb.Turn) {
		var steps []string
		for _, a := range ts[0].Approvals {
			steps = append(steps, fmt.Sprint(a.CallID, "@", a.Step))
		}
		if got := strings.Join(steps, " "); got != "c1@0 c2@0 c1@1" {
			t.Errorf("%s: approvals of %s, want c1@0 c2@0 c1@1", store, got)
		}
	})
	h.Must(h.Decide(s, "c1").Approve(h.ctx, ann))
	h.Idle()
	h.agree(s, "answered")

	h.Ask(s, "three answers")
	h.Must(h.Decide(s, "d1").Resolve(h.ctx, "by hand", ann))
	h.Must(h.Decide(s, "d2").ResolveError(h.ctx, "it broke", ann))
	h.Must(h.Decide(s, "d3").Edit(h.ctx, json.RawMessage(`{"order_id":"A-5b"}`), ben))
	h.Idle()
	h.agree(s, "resolved and edited")

	h.Ask(s, "two people")
	sign(alice, "q1", core.ApproveToolCall("q1"))
	h.agree(s, "one of two")
	if err := h.Decide(s, "q1").Approve(h.ctx, ben); !errors.Is(err, thread.ErrSignatureRequired) {
		t.Fatalf("an unsigned approval under a quorum: %v", err)
	}
	sign(bob, "q1", core.ApproveToolCall("q1"))
	h.agree(s, "two of two")
	h.Ask(s, "two people, one edits")
	sign(alice, "q2", core.EditToolCall("q2", json.RawMessage(`{"order_id":"A-7b"}`)))
	h.agree(s, "the editor counts")
	sign(bob, "q2", core.ApproveToolCall("q2"))
	h.agree(s, "edited under a quorum")

	h.Ask(s, "a rule")
	h.agree(s, "a rule asks for one of three")
	h.Must(h.Decide(s, "r3").ApproveAlways(h.ctx, ann))
	h.Idle()
	h.agree(s, "approved always")

	_, err = s.Grant(h.ctx, thread.Grant{Tool: "email", Args: []thread.Arg{thread.ArgGlob("/order_id", "banned*")}, Deny: true, Reason: "never"}, ann, thread.IdempotencyKey("ban"))
	h.Must(err)
	_, err = s.Grant(h.ctx, thread.Grant{Tool: "ruled", Args: []thread.Arg{thread.ArgGlob("/order_id", "granted")}}, ann, thread.IdempotencyKey("allow"))
	h.Must(err)
	h.Ask(s, "grants")
	// weft 0.28.0 exports the use of the deny grant as "approved" (a gap
	// of its record; 0.28.1 says denied): the mint tells.
	h.agree(s, "granted and banned")
	h.turns(s, func(store string, ts []obsdb.Turn) {
		for _, a := range ts[len(ts)-1].Approvals {
			if a.CallID == "g1" && (a.State != obsdb.ApprovalDenied || a.Tool != "email" || a.Step != 0) {
				t.Errorf("%s: the banned call reads %+v", store, a)
			}
		}
	})
	h.Ask(s, "edit into a banned one")
	h.Must(h.Decide(s, "g3").Edit(h.ctx, json.RawMessage(`{"order_id":"banned-2"}`), ann))
	h.Idle()
	h.agree(s, "edited into what a grant denies")
}

// TestSameCallIDAsWeft: some model adapters begin again at call_1 in every
// step. What a step was asked, granted or refused is not another's.
func TestSameCallIDAsWeft(t *testing.T) {
	h := newAsWeft(t)
	call := func(name, order string) wefttest.Step {
		return wefttest.ToolCalls(wefttest.Call{Name: name, ID: "call_1", Args: `{"order_id":"` + order + `"}`})
	}
	type order struct {
		OrderID string `json:"order_id"`
	}
	def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(
		call("refund", "small"), call("refund", "A-1"), call("look", "A-1"), call("refund", "A-2"), call("refund", "small"), call("refund", "A-3"), wefttest.Say("done")),
		core.Tool("refund", "Refunds.", func(context.Context, order) (string, error) {
			time.Sleep(2 * time.Millisecond) // a session's events have milliseconds: the next step begins in another
			return "refunded", nil
		}, core.RequireApproval(), core.AllowAlways()),
		core.Tool("look", "Looks.", func(context.Context, order) (string, error) { return "found", nil }, core.NoApproval())))
	h.serve(def)
	s := h.Start("acme", "s_same", def)
	ann := thread.Actor("ann")
	_, err := s.Grant(h.ctx, thread.Grant{Tool: "refund", Args: []thread.Arg{thread.ArgGlob("/order_id", "small")}}, ann, thread.IdempotencyKey("small"))
	h.Must(err)
	placed := func(want string) {
		t.Helper()
		h.turns(s, func(store string, ts []obsdb.Turn) {
			var got []string
			for _, a := range ts[0].Approvals {
				got = append(got, fmt.Sprintf("%s@%d", a.State, a.Step))
			}
			slices.Sort(got)
			if g := strings.Join(got, " "); g != want {
				t.Errorf("%s: %s, want %s", store, g, want)
			}
		})
	}
	h.Ask(s, "refund them")
	h.agree(s, "a granted call, then one that waits")
	placed("approved@0 waiting@1")
	h.Must(h.Decide(s, "call_1").Approve(h.ctx, ann))
	h.Idle()
	h.agree(s, "the fourth step waits")
	placed("approved@0 approved@1 waiting@3")
	h.Must(h.Decide(s, "call_1").Deny(h.ctx, "no", ann))
	h.Idle()
	h.agree(s, "granted again, and it waits again")
	placed("approved@0 approved@1 approved@4 denied@3 waiting@5")
	h.Must(h.Decide(s, "call_1").Approve(h.ctx, ann))
	h.Idle()
	h.agree(s, "answered")
	placed("approved@0 approved@1 approved@4 approved@5 denied@3")
}

// TestSubagentApprovalAsWeft: a call of a subagent session waits on its
// parent too, until it is decided.
func TestSubagentApprovalAsWeft(t *testing.T) {
	h := newAsWeft(t)
	child := obsdbtest.Define(t, "clerk", pipelineAgent(h.p, "clerk", wefttest.Script(
		wefttest.ToolCalls(callOrder("refund", "r1")), wefttest.Say("refunded")), asks("refund", core.RequireApproval())))
	lead := obsdbtest.Define(t, "lead", pipelineAgent(h.p, "lead", wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "clerk", ID: "h1", Args: `{"prompt":"refund A-1002"}`}), wefttest.Say("all done"))),
		thread.Subagent("clerk", "Ask the clerk.", child, thread.ToolPolicy(core.NoApproval())))
	h.serve(lead)
	s := h.Start("acme", "s_lead", lead)
	h.Send(s, "Refund it.")
	h.Idle()
	h.agree(s, "the subagent waits")
	h.turns(s, func(store string, ts []obsdb.Turn) {
		if a := ts[0].Approvals; len(a) != 1 || a[0].Subagent != "h1" || a[0].Session.ID != h.Child(s) || a[0].Step != 0 {
			t.Errorf("%s: the parent's approvals = %+v", store, a)
		}
		page, err := h.dbs[store].Sessions(h.ctx, obsdb.SessionQuery{Awaiting: true})
		h.Must(err)
		if len(page.Sessions) != 2 {
			t.Errorf("%s: %d sessions wait, want the parent and its subagent", store, len(page.Sessions))
		}
	})
	kid := h.Session(thread.SessionKey{Namespace: "acme", ID: h.Child(s)})
	h.agree(kid, "the subagent itself")
	h.Must(h.Decide(s, "r1").Approve(h.ctx, thread.Actor("ann")))
	h.Idle()
	h.agree(s, "answered")
	h.agree(kid, "the subagent itself, answered")
	h.turns(s, func(store string, ts []obsdb.Turn) {
		if ts[0].Status != obsdb.TurnSucceeded || len(ts[0].Approvals) != 0 {
			t.Errorf("%s: %s with %+v, want it succeeded", store, ts[0].Status, ts[0].Approvals)
		}
	})
}

// TestEndedApprovals: a message that interrupts or rolls back a waiting
// turn ends its approval, and so does the turn after a canceled one.
func TestEndedApprovals(t *testing.T) {
	h := newAsWeft(t)
	var script []wefttest.Step
	for i := range 3 {
		script = append(script, wefttest.ToolCalls(callOrder("refund", fmt.Sprint("r", i))))
	}
	def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(append(script, wefttest.Say("stopped"))...),
		asks("refund", core.RequireApproval())))
	h.serve(def)
	s := h.Start("", "s_ended", def)
	h.Ask(s, "one")
	h.Send(s, "two", thread.BusyInterrupt)
	h.agree(s, "interrupted")
	h.Send(s, "three", thread.BusyRollback)
	h.agree(s, "rolled back")
	open, err := s.ToolApprovals(h.ctx)
	h.Must(err)
	h.Must(s.Turn(open[0].Turn).Cancel(h.ctx, thread.Actor("ann")))
	h.Idle()
	h.agree(s, "canceled")
	h.Ask(s, "four")
	h.agree(s, "canceled, and a later turn")
	h.turns(s, func(store string, ts []obsdb.Turn) {
		var got []string
		for _, tn := range ts {
			state := ""
			if len(tn.Approvals) > 0 {
				state = string(tn.Approvals[0].State)
			}
			got = append(got, cmp.Or(state, string(tn.Status)))
		}
		if want := []string{"ended", "ended", "ended", "succeeded"}; !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", store, got, want)
		}
	})
}

// TestApprovalsClosedByWeft: the approvals weft 0.28.1 closes itself, each
// with a record of its own: canceled when an interrupt is read with the
// answer, denied with nobody's name when a deploy changed the tool.
func TestApprovalsClosedByWeft(t *testing.T) {
	pay := func(name string) core.Option {
		return core.Tool("refund", "Asks a person first.", func(_ context.Context, in struct {
			OrderID string  `json:"order_id"`
			Amount  float64 `json:"amount,omitempty"`
		}) (string, error) {
			return name + " paid", nil
		}, core.RequireApproval())
	}
	last := func(t testing.TB, h *asWeft, s *thread.Session, want string) {
		h.turns(s, func(store string, ts []obsdb.Turn) {
			a := ts[0].Approvals
			if len(a) == 0 {
				t.Fatalf("%s: no approval", store)
			}
			got := fmt.Sprintf("%s %s", ts[0].Status, a[0].State)
			for _, d := range a[0].Decisions {
				if d.Applied {
					got += fmt.Sprintf(" %s/%s/%s", d.Outcome, d.Via, d.Who)
				}
			}
			if got != want {
				t.Errorf("%s: %s, want %s (%+v)", store, got, want, a[0].Decisions)
			}
		})
	}
	for _, busy := range []thread.BusyPolicy{thread.BusyInterrupt, thread.BusyRollback} {
		for _, approveFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%v, approval first %v", busy, approveFirst), func(t *testing.T) {
				h := newAsWeft(t)
				def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(wefttest.ToolCalls(callOrder("refund", "c1")), wefttest.Say("ok")), pay("a")))
				h.Threads = obsdbtest.NewIdleThreads(t, []*thread.Definition{def})
				s := h.Start("", "s_together", def)
				wake := func() {
					if _, err := h.Worker.Wake(h.ctx, s.Key()); err != nil {
						t.Fatal(err)
					}
				}
				h.Send(s, "refund it")
				wake()
				answer := h.Decide(s, "c1")
				if approveFirst {
					h.Must(answer.Approve(h.ctx, thread.Actor("ann")))
				}
				h.Send(s, "stop", busy)
				if !approveFirst {
					h.Must(answer.Approve(h.ctx, thread.Actor("ann")))
				}
				wake()
				h.Run()
				last(t, h, s, "ended ended canceled/cancel/")
			})
		}
	}
	t.Run("a changed tool", func(t *testing.T) {
		h := newAsWeft(t)
		def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(wefttest.ToolCalls(callOrder("refund", "c1"))), asks("refund", core.RequireApproval())))
		h.Threads = obsdbtest.NewIdleThreads(t, []*thread.Definition{def})
		s := h.Start("", "s_changed", def)
		turn := h.Send(s, "refund it")
		if _, err := h.Worker.Wake(h.ctx, s.Key()); err != nil {
			t.Fatal(err)
		}
		wider := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(wefttest.Say("done")), pay("b")))
		w, err := thread.NewWorker(h.Storage, wider)
		h.Must(err)
		h.Worker = w
		h.Must(turn.Steer(h.ctx, core.User("news?")))
		_, err = w.Wake(h.ctx, s.Key())
		h.Must(err)
		h.Run()
		last(t, h, s, "succeeded denied deny/tool_changed/")
	})
	t.Run("an edit with decimals", func(t *testing.T) {
		h := newAsWeft(t)
		def := obsdbtest.Define(t, "support", pipelineAgent(h.p, "support", wefttest.Script(wefttest.ToolCalls(callOrder("refund", "c1")), wefttest.Say("ok")), pay("a")))
		h.serve(def)
		s := h.Start("", "s_decimals", def)
		h.Ask(s, "refund it")
		h.Must(h.Decide(s, "c1").Edit(h.ctx, json.RawMessage(`{"order_id":"A-1","amount":7.50}`), thread.Actor("ann")))
		h.Idle()
		h.agree(s, "edited")
		last(t, h, s, "succeeded edited edit/user/ann")
	})
}
