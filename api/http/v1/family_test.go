package v1

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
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
)

// tree is the family drawn: each node indented under its parent, with
// what it was asked, what it answered and the call that started it.
func (d familyDoc) tree(t *testing.T) string {
	t.Helper()
	depth := map[string]int{}
	var out []string
	for i, n := range d.Nodes {
		line := fmt.Sprintf("%s (%s) %s: %s -> %s", n.Agent, n.Kind, n.Status, str(n.Asked), str(n.Answered))
		if n.Parent == nil {
			if i > 0 || n.From != nil {
				t.Errorf("node %d, %s, has no parent; from %+v", i, n.ID, n.From)
			}
		} else {
			above, ok := depth[*n.Parent]
			if !ok || n.From == nil {
				t.Fatalf("node %d, %s: parent %q is not before it, or no from", i, n.ID, *n.Parent)
			}
			depth[n.ID] = above + 1
			step := "?"
			if n.From.Step != nil {
				step = fmt.Sprint(*n.From.Step)
			}
			line += fmt.Sprintf(" [%s@%s]", str(n.From.CallID), step)
		}
		if _, ok := depth[n.ID]; !ok {
			depth[n.ID] = 0
		}
		out = append(out, strings.Repeat("  ", depth[n.ID])+line)
	}
	return strings.Join(out, "\n")
}

// lastUser is whether the model is asked anew, not handed a result.
func lastUser(r wefttest.Request) (string, bool) {
	m := r.Messages[len(r.Messages)-1]
	return m.Text(), m.Role == core.RoleUser
}

// Eight agents at once, each with one of its own: from any of them, one
// request has the whole tree, and what each spent alone.
func TestFamilyOfParallelAgents(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		each := func(n int, f func(prompt string, asked bool) wefttest.Step) []wefttest.Step {
			return slices.Repeat([]wefttest.Step{wefttest.Respond(func(r wefttest.Request) wefttest.Step { return f(lastUser(r)) })}, n)
		}
		checker := r.agent("checker", each(8, func(p string, _ bool) wefttest.Step { return wefttest.Say("Checked " + p + "\nat length.") }))
		researcher := obsdbtest.Define(t, "researcher", r.agent("researcher", each(16, func(p string, asked bool) wefttest.Step {
			if asked {
				return wefttest.ToolCalls(wefttest.Call{Name: "check", ID: "k1", Args: `{"prompt":"` + p + `!"}`})
			}
			return wefttest.Say("Found it.")
		}), core.Subagent("check", "Checks a fact.", checker, core.NoApproval())))
		var calls []wefttest.Call
		want := []string{"lead (session) succeeded: Hi. -> null"}
		for i := range 8 {
			calls = append(calls, wefttest.Call{Name: "research", ID: fmt.Sprintf("d%d", i), Args: fmt.Sprintf(`{"prompt":"Topic %d"}`, i)})
			want = append(want, fmt.Sprintf("  researcher (session) succeeded: Topic %d -> Found it. [d%d@1]", i, i),
				fmt.Sprintf("    checker (run) succeeded: Topic %d! -> Checked Topic %d! [k1@0]", i, i))
		}
		lead := obsdbtest.Define(t, "lead", r.agent("lead", []wefttest.Step{wefttest.Say("Hello."),
			wefttest.ToolCalls(wefttest.Call{Name: "look", ID: "l1"}), wefttest.ToolCalls(calls...), wefttest.Say("All done.")}, heldTool("look", core.NoApproval())),
			thread.Subagent("research", "Researches.", researcher, thread.ToolPolicy(core.NoApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{lead})
		s := r.Start("acme", "s_lead", lead)
		r.Ask(s, "Hi.")
		r.Ask(s, "Research eight topics.")

		var root familyDoc
		r.get("/v1/sessions/s_lead/family?namespace=acme", &root)
		// The parallel ones start in any order.
		got := strings.Split(root.tree(t), "\n")
		if len(got) != len(want) || got[0] != want[0] {
			t.Fatalf("family:\n%s", strings.Join(got, "\n"))
		}
		for i := 1; i < len(want); i += 2 {
			if j := slices.Index(got, want[i]); j < 0 || got[j+1] != want[i+1] {
				t.Errorf("no\n%s\n%s\nin\n%s", want[i], want[i+1], strings.Join(got, "\n"))
			}
		}
		var spent, total int64
		for i, n := range root.Nodes {
			if spent += n.Usage.InputTokens; n.Usage.InputTokens != 10*[]int64{4, 2, 1}[strings.Count(got[i], "  ")] {
				t.Errorf("%s spent %d", n.ID, n.Usage.InputTokens)
			}
			if i > 1 && n.Agent == "researcher" && n.Started.Before(root.Nodes[i-2].Started) {
				t.Error("the researchers are not by start")
			}
		}
		var page sessionsPage
		r.get("/v1/sessions?namespace=acme", &page)

		for _, s := range page.Sessions {
			total += s.Usage.InputTokens
		}
		if total != spent || root.More {
			t.Errorf("the nodes spent %d, the sessions %d (more: %v)", spent, total, root.More)
		}

		// From the deepest one, the same tree; its root's child was
		// started in the turn the user asked in.
		deep := root.Nodes[2]
		var up familyDoc
		r.get("/v1/runs/"+url.PathEscape(deep.RunID)+"/family", &up)
		if up.tree(t) != root.tree(t) {
			t.Errorf("from %s:\n%s", deep.ID, up.tree(t))
		}
		by := map[string]familyNode{}
		for _, n := range up.Nodes {
			by[n.ID] = n
		}
		child := by[deep.ID]
		for by[*child.Parent].Parent != nil {
			child = by[*child.Parent]
		}
		var turns struct {
			Turns []struct {
				Key    string `json:"key"`
				Prompt string `json:"prompt_preview"`
			} `json:"turns"`
		}
		r.get("/v1/sessions/s_lead/turns?namespace=acme", &turns)
		if n := len(turns.Turns); n != 2 || child.From.TurnKey != turns.Turns[1].Key || child.From.SessionID != "s_lead" || child.From.RunID == nil {
			t.Errorf("started from %+v; the turns are %+v", child.From, turns.Turns)
		}
	})
}

// A run of no session that waited and went on is one agent, whatever
// started the others: a Subagent, a tool that ran an agent, a call a
// person approved.
func TestFamilyOfARun(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		says := func(name, text string) *core.Agent { return r.agent(name, []wefttest.Step{wefttest.Say(text)}) }
		desk := says("desk", "Desk says yes.")
		ask := core.Tool("ask_desk", "Asks the desk.", func(ctx context.Context, _ struct{}) (string, error) {
			res, err := desk.Generate(ctx, core.Prompt("May I?"))
			return res.Text(), err
		}, core.NoApproval())
		prompt := func(name, id string) wefttest.Step {
			return wefttest.ToolCalls(wefttest.Call{Name: name, ID: id, Args: `{"prompt":"Do ` + id + `."}`})
		}
		lead := r.agent("lead", []wefttest.Step{prompt("look", "d1"), wefttest.ToolCalls(wefttest.Call{Name: "ask_desk", ID: "d2"}),
			prompt("refund", "d3"), wefttest.Say("Done.")}, core.Subagent("look", "Looks.", says("looker", "Seen."), core.NoApproval()), ask,
			core.Subagent("refund", "Refunds.", says("refunder", "\n\nRefunded.\n"), core.RequireApproval()))
		ctx := context.Background()
		first, err := lead.Generate(ctx, core.Prompt("Refund it."))
		if err != nil {
			t.Fatal(err)
		}
		waits := "lead (run) waiting: Refund it. -> null\n  looker (run) succeeded: Do d1. -> Seen. [d1@0]\n  desk (run) succeeded: May I? -> Desk says yes. [d2@1]"
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{obsdbtest.Define(t, "idle", says("idle", ""))})
		var doc familyDoc
		if r.get("/v1/runs/"+first.ID+"/family", &doc); doc.tree(t) != waits || doc.Nodes[0].Finished != nil {
			t.Errorf("while it waits:\n%s\nfinished %v", doc.tree(t), doc.Nodes[0].Finished)
		}
		last, err := lead.Generate(ctx, first.Resume(core.ApproveToolCall("d3")))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Replace(waits, "waiting", "succeeded", 1) + "\n  refunder (run) succeeded: Do d3. -> Refunded. [d3@2]"
		for _, id := range []string{first.ID, last.ID} {
			doc = familyDoc{}
			if r.get("/v1/runs/"+id+"/family", &doc); doc.tree(t) != want {
				t.Errorf("from %s:\n%s\nwant\n%s", id, doc.tree(t), want)
			}
		}
		if lead := doc.Nodes[0]; lead.RunID != last.ID || lead.ID != "run:"+first.ID || lead.Usage.InputTokens != 40 || lead.Finished == nil {
			t.Errorf("the lead is %+v; want run %s that went on from %s and spent 40", lead, last.ID, first.ID)
		}
		for _, n := range doc.Nodes[1:] {
			if n.Usage.InputTokens != 10 || n.RunID != "" && r.get("/v1/runs/"+url.PathEscape(n.RunID)+"/family", nil) == "" {
				t.Errorf("%s spent %d, want its own 10", n.Agent, n.Usage.InputTokens)
			}
		}
	})
}

// The shapes the fixtures hold, asked of every run of each.
func TestFamilyOfFixtures(t *testing.T) {
	for _, c := range []struct{ fixture, want string }{
		{"subagent", "support (run) succeeded: When did order 1234 ship? -> null\n" +
			"  researcher (run) succeeded: When did order 1234 ship? -> Order 1234 left the warehouse on Monday. [call_1@0]"},
		{"session_nested", "support (session) succeeded: When did A-1002 ship? In French. -> null\n" +
			"  researcher (run) succeeded: When did A-1002 ship? -> It left on Monday. [q1@0]\n" +
			"  translator (run) succeeded: It left on Monday. -> Il est parti lundi. [f1@1]"},
		{"subagent_child", "investment-lead (session) succeeded: Analyse ACME and recommend. -> null\n" +
			"  market-analyst (session) succeeded: Analyse ACME -> ACME: P/E 18.2, momentum +12%. [d1@0]"},
		{"resumed", "support-desk (run) succeeded: Refund order 1234. -> null"},
		{"ledger_turn", "support (session) succeeded: Refund A-1002. -> null"},
	} {
		t.Run(c.fixture, func(t *testing.T) {
			eachStore(t, func(t *testing.T, db obsdb.DB) {
				h := contractServer(t, db, c.fixture)
				var page struct{ Runs []runRow }
				want200(t, h, "/v1/runs?limit=100", &page)
				if len(page.Runs) == 0 {
					t.Fatal("no runs")
				}
				for _, run := range page.Runs {
					var doc familyDoc
					want200(t, h, "/v1/runs/"+url.PathEscape(run.ID)+"/family", &doc)
					if got := doc.tree(t); got != c.want {
						t.Errorf("from %s:\n%s\nwant\n%s", run.ID, got, c.want)
					}
				}
				for _, path := range []string{"/v1/runs/none/family", "/v1/sessions/none/family"} {
					if code, _, _ := get(t, h, "/weftbase"+path); code != http.StatusNotFound {
						t.Errorf("%s = %d, want 404", path, code)
					}
				}
			})
		})
	}
}

// Of more agents than are answered with, the way to the one asked for is
// always there.
func TestFamilyIsCut(t *testing.T) {
	db := sqliteDB(t)
	at := time.Now().UTC().Add(-time.Hour)
	var b obsdb.Batch
	run := func(id, parent string, i int) {
		attrs := map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": id, "gen_ai.agent.name": "a", "weft.run.steps": int64(2)}
		if parent != "" {
			attrs["weft.parent.run.id"] = parent
		}
		b.Spans = append(b.Spans, obsdb.Span{TraceID: "11", SpanID: fmt.Sprintf("%016x", len(b.Spans)+1), Name: "invoke_agent a", Kind: 1,
			Start: at.Add(time.Duration(i) * time.Second), End: at.Add(time.Hour / 2), StatusCode: 1, Attrs: attrs})
	}
	run("top", "", 0)
	for i := range 300 {
		run(fmt.Sprintf("top/0/c%03d", i), "top", i+1)
	}
	run("top/0/c299/0/deep", "top/0/c299", 400)
	if err := db.Write(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	h := New(DB(db)).Handler()
	for _, c := range []struct {
		from, last string
	}{{"top", "run:top/0/c198"}, {"top/0/c299/0/deep", "run:top/0/c299/0/deep"}} {
		var doc familyDoc
		want200(t, h, "/v1/runs/"+url.PathEscape(c.from)+"/family", &doc)
		if n := len(doc.Nodes); n != 200 || !doc.More || doc.Nodes[0].ID != "run:top" || doc.Nodes[1].ID != "run:top/0/c000" || doc.Nodes[n-1].ID != c.last {
			t.Errorf("from %s: %d nodes (more: %v), to %s", c.from, n, doc.More, doc.Nodes[n-1].ID)
		}
	}
}
