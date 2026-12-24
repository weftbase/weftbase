package obsdbtest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// statsAsked: a call of a session's step counts for the run that asked for
// it, or, where the trace has none of that step, for the next one: each run
// here has an agent of its own, so that by=tool of an agent says which
// calls are its. Two sessions share the trace, as a fork made in an open
// turn does.
func statsAsked(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		trace := hex16("asked/1") + hex16("asked/2")
		n := 0
		span := func(name, op, run string, attrs map[string]any) obsdb.Span {
			n++
			attrs["gen_ai.operation.name"], attrs["weft.run.id"] = op, run
			start := at(-30*time.Minute + time.Duration(n)*time.Second)
			return obsdb.Span{TraceID: trace, SpanID: fmt.Sprintf("a5%014x", n), Name: name, Kind: 1, Start: start, End: start.Add(time.Second),
				StatusCode: 1, Service: "stats-svc", Attrs: attrs}
		}
		var b obsdb.Batch
		run := func(agent, session string, step int, steps int64, link map[string]any) {
			attrs := map[string]any{"gen_ai.agent.name": agent, "weft.session.id": session, "weft.turn": int64(1), "weft.run.steps": steps}
			if session == "" {
				delete(attrs, "weft.session.id")
			}
			for k, v := range link {
				attrs[k] = v
			}
			b.Spans = append(b.Spans, span("invoke_agent "+agent, "invoke_agent", "asked-"+agent, attrs),
				span("chat m", "chat", "asked-"+agent, map[string]any{"weft.step.index": int64(step), "gen_ai.usage.input_tokens": int64(1)}))
		}
		call := func(name string, step int) {
			b.Spans = append(b.Spans, span("execute_tool "+name, "execute_tool", "asked.c."+name,
				map[string]any{"weft.step.index": int64(step), "gen_ai.tool.name": name, "gen_ai.tool.call.id": name}))
		}
		run("first", "s_asked", 0, 1, nil)
		run("answered", "s_asked", 1, 1, nil)
		run("cut", "s_asked", 1, 0, nil) // the same step, begun later and never answered
		run("idle", "s_asked", 2, 1, nil)
		run("gap", "s_asked", 5, 1, nil)
		run("fork", "s_asked_fork", 3, 1, nil)
		run("other", "s_other", 1, 1, nil)
		run("child", "s_asked", 0, 1, map[string]any{"weft.parent.run.id": "asked.c.a0", "weft.parent.call.id": "a0"})
		run("remote", "s_asked", 1, 1, map[string]any{"weft.caller.run.id": "asked.c.b0", "weft.caller.call.id": "b0"})
		run("plain", "", 0, 1, nil)
		b.Spans = append(b.Spans, span("invoke_agent helper", "invoke_agent", "asked.c.c1/0/x", map[string]any{"gen_ai.agent.name": "helper",
			"weft.parent.run.id": "asked.c.c1", "weft.parent.call.id": "x"}),
			span("chat m", "chat", "asked.c.c1/0/x", map[string]any{"weft.step.index": int64(0), "gen_ai.usage.input_tokens": int64(7)}))
		call("a0", 0)
		call("b0", 0)
		call("c1", 1)
		call("d3", 3)
		call("e4", 4)
		call("f9", 9) // after the last run
		b.Spans = append(b.Spans, span("execute_tool own", "execute_tool", "asked-plain", map[string]any{"weft.step.index": int64(0), "gen_ai.tool.name": "own"}))
		if err := db.Write(ctx(), b); err != nil {
			t.Fatal(err)
		}
		a := aggregator(t, db)
		for agent, want := range map[string][]string{
			"first": {"a0", "b0"}, "answered": {"c1"}, "cut": nil, "idle": nil, "gap": {"d3", "e4"},
			"fork": {"a0", "b0", "c1", "d3"}, "other": {"a0", "b0", "c1"}, "child": nil, "remote": nil, "plain": {"own"},
		} {
			q := statsQ(obsdb.StatsByTool)
			q.Agent = agent
			page, err := a.Stats(ctx(), q)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, g := range page.Groups {
				if g.Calls != 1 || g.Runs != 1 {
					t.Errorf("agent %s, tool %s: %d calls of %d runs, want one of one", agent, g.Key, g.Calls, g.Runs)
				}
				got = append(got, g.Key)
			}
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("calls of agent %s = %v, want %v", agent, got, want)
			}
		}
		// Of all the runs at once, a call is one call of each of its runs.
		page, err := a.Stats(ctx(), statsQ(obsdb.StatsByTool))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int64{}
		for _, g := range page.Groups {
			got[g.Key] = g.Runs
		}
		if want := map[string]int64{"a0": 3, "b0": 3, "c1": 3, "d3": 2, "e4": 1, "own": 1}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("runs by tool = %v, want %v", got, want)
		}
		// What a call started is delegated by the runs that asked for it.
		if page, err = a.Stats(ctx(), statsQ(obsdb.StatsByAgent)); err != nil {
			t.Fatal(err)
		}
		delegated := map[string]int64{}
		for _, g := range page.Groups {
			if g.DelegatedRuns > 0 {
				delegated[g.Key] = g.Delegated.InputTokens
			}
		}
		if want := map[string]int64{"answered": 7, "fork": 7, "other": 7}; fmt.Sprint(delegated) != fmt.Sprint(want) {
			t.Errorf("delegated input tokens = %v, want %v", delegated, want)
		}
	}
}
