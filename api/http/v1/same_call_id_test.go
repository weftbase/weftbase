package v1

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// Some model adapters begin again at call_1 in every step. The tests here
// give every call that id.
func call1(tool, args string) wefttest.Step {
	return wefttest.ToolCalls(wefttest.Call{Name: tool, ID: "call_1", Args: args})
}

// linesText is a page of steps in short: each call with its state, what it
// waited for and what it started.
func linesText(doc stepLines) string {
	var out []string
	for _, st := range doc.Steps {
		s := fmt.Sprint(st.Step)
		for _, c := range st.Calls {
			s += " " + c.Name + " " + c.Status
			if c.ResultLine != nil {
				s += fmt.Sprintf(" %q", *c.ResultLine)
			}
			for _, w := range c.Waits {
				s += " held:" + w.State
			}
			if c.Child != nil {
				s += " started:" + c.Child.Agent
				if c.Child.SessionID != "" {
					s += "a session"
				}
			}
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestSameCallIDInASession(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		// The clerk takes its time, as a model does: the record of the call
		// may be sent once the clerk is at work.
		child := obsdbtest.Define(t, "clerk", r.agent("clerk", []wefttest.Step{call1("look", `{}`), wefttest.Say("asked")},
			core.Tool("look", "Looks.", func(context.Context, struct{}) (string, error) {
				time.Sleep(50 * time.Millisecond)
				return "", nil
			}, core.NoApproval())))
		lead := obsdbtest.Define(t, "lead", r.agent("lead", []wefttest.Step{
			call1("email", `{"order_id":"A-1"}`), call1("clerk", `{"prompt":"ask"}`), call1("refund", `{"order_id":"A-1"}`),
			call1("email", `{"order_id":"A-2"}`), wefttest.Say("done")},
			core.Tool("email", "Mails.", func(_ context.Context, in struct {
				OrderID string `json:"order_id"`
			}) (string, error) {
				return "mailed " + in.OrderID, nil
			}, core.NoApproval()), heldTool("refund", core.RequireApproval())), thread.Subagent("clerk", "Ask the clerk.", child, thread.ToolPolicy(core.NoApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{lead})
		s := r.Start("", "s", lead)
		r.Send(s, "Refund it.")
		r.Idle()
		r.Must(r.Decide(s, "call_1").Deny(context.Background(), "no", thread.Actor("ann")))
		var turns turnsDoc
		r.get("/v1/sessions/s/turns", &turns)
		at := "/v1/sessions/s/turns/" + turns.Turns[0].Key + "/steps"
		var all, mails stepLines
		r.get(at, &all)
		r.get(at+"?tool=email", &mails)
		mail := `0 email ok "mailed A-1"; `
		want := mail + `1 clerk ok "asked" started:a session; 2 refund denied "DENIED: no" held:denied; 3 email ok "mailed A-2"; 4`
		if got := linesText(all); got != want {
			t.Errorf("steps\n%s\nwant\n%s", got, want)
		}
		if got := linesText(mails); got != mail+`3 email ok "mailed A-2"` {
			t.Errorf("steps that mail\n%s", got)
		}
	})
}

func TestSameCallIDInARun(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		ctx := context.Background()
		r := newRealSessions(t, db, &otel.ContentConfig{})
		says := func(name, text string) *core.Agent { return r.agent(name, []wefttest.Step{wefttest.Say(text)}) }
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{obsdbtest.Define(t, "idle", says("idle", ""))})
		inner := r.agent("inner", []wefttest.Step{wefttest.Say("nested"), wefttest.Say("nested")})
		agent := r.agent("lead", []wefttest.Step{
			call1("look", `{"prompt":"see"}`), call1("print", `{"page":"one"}`), call1("nest", `{}`), call1("print", `{"page":"two"}`),
			call1("refund", `{"prompt":"A-1"}`), call1("wipe", `{}`), call1("nest", `{}`), wefttest.Say("done")},
			core.Subagent("look", "Looks.", says("looker", "seen"), core.NoApproval()),
			core.Subagent("refund", "Refunds.", says("refunder", "refunded"), core.RequireApproval()),
			core.Tool("print", "Prints.", func(_ context.Context, in struct {
				Page string `json:"page"`
			}) (string, error) {
				return "", errors.New("no paper for page " + in.Page)
			}, core.NoApproval()),
			core.Tool("nest", "Asks another agent.", func(ctx context.Context, _ struct{}) (string, error) {
				if _, err := inner.Generate(ctx, core.Prompt("in")); err != nil {
					return "", err
				}
				return "nested", nil
			}, core.NoApproval()),
			core.Tool("wipe", "Wipes.", func(context.Context, struct{}) (string, error) { return "", nil },
				core.ApprovalRule(func(context.Context, core.ToolCallPart) core.Verdict { return core.AutoDeny("never") })))
		turn := core.Metadata(map[string]string{"weft.session.id": "s", "weft.turn": "1"})
		parked, err := agent.Generate(ctx, core.Prompt("go"), turn)
		r.Must(err)
		resumed, err := agent.Generate(ctx, parked.Resume(core.ApproveToolCall("call_1")), turn)
		r.Must(err)

		steps := func(of string) string {
			var doc stepLines
			r.get("/v1/"+of+"/steps", &doc)
			return linesText(doc)
		}
		want := `0 look ok "seen" started:looker; 1 print error "no paper for page one"; 2 nest ok "nested" started:inner; ` +
			`3 print error "no paper for page two"; 4 refund ok "refunded" held:approved started:refunder`
		if got := steps("runs/" + parked.ID); got != want {
			t.Errorf("the run that waited\n%s\nwant\n%s", got, want)
		}
		if got, want := steps("runs/"+resumed.ID), `0 wipe denied "DENIED: never"; 1 nest ok "nested" started:inner; 2`; got != want {
			t.Errorf("the run that went on\n%s\nwant\n%s", got, want)
		}
		var turns turnsDoc
		r.get("/v1/sessions/s/turns", &turns)
		want += `; 5 wipe denied "DENIED: never"; 6 nest ok "nested" started:inner; 7`
		if got := steps("sessions/s/turns/" + turns.Turns[0].Key); got != want {
			t.Errorf("their turn\n%s\nwant\n%s", got, want)
		}

		var issues issuesDoc
		r.get("/v1/runs/"+parked.ID+"/issues", &issues)
		var texts []string
		for _, i := range issues.Issues {
			texts = append(texts, fmt.Sprintf("%d %s", *i.Step, str(i.Text)))
		}
		if got := strings.Join(texts, "; "); got != "1 no paper for page one; 3 no paper for page two" {
			t.Errorf("issues: %s", got)
		}

		var page struct{ Decided decisionDoc }
		r.get("/v1/runs/"+parked.ID, &page)
		if c := page.Decided.Calls; len(c) != 1 || c[0].Name != "refund" || c[0].Outcome != "approved" {
			t.Errorf("decided: %+v", c)
		}
		for n, want := range []string{"looker", "", "", "", "refunder"} {
			var doc struct{ Children []struct{ Agent string } }
			r.get(fmt.Sprintf("/v1/runs/%s/steps/%d", parked.ID, n), &doc)
			var agents []string
			for _, k := range doc.Children {
				agents = append(agents, k.Agent)
			}
			if got := strings.Join(agents, " "); got != want {
				t.Errorf("step %d started %q, want %q", n, got, want)
			}
		}
		var first struct {
			ToolCalls []stepToolCall `json:"tool_calls"`
		}
		r.get("/v1/runs/"+resumed.ID+"/steps/0", &first)
		if len(first.ToolCalls) != 1 || first.ToolCalls[0].Name != "wipe" || first.ToolCalls[0].Span == nil {
			t.Errorf("the first step after the decision: %+v", first.ToolCalls)
		}
	})
}
