package obsdb_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"

	v1 "github.com/weftbase/weftbase/api/http/v1"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/observe/cost"
)

// said is what a route says something cost.
type said struct {
	USD     *float64 `json:"cost_usd"`
	Partial *struct {
		USD float64
	} `json:"cost_partial"`
	Reason string `json:"cost_reason"`
}

func (c said) String() string {
	switch {
	case c.USD != nil:
		return fmt.Sprintf("$%.0f", *c.USD)
	case c.Reason == "":
		return "unknown, no reason"
	case c.Partial == nil:
		return "unknown"
	}
	return fmt.Sprintf("over $%.0f", c.Partial.USD)
}

type saidGroup struct {
	said
	Key                 string
	Delegated, Outcomes *said
}

// costs is what the routes say of session s_lost and of the last hours.
func costs(t *testing.T, db obsdb.DB) string {
	t.Helper()
	table := cost.Table{Models: []cost.ModelPrice{{Provider: "acme", ModelGlob: "big", Input: 10, Output: 100}, {Provider: "acme", ModelGlob: "small", Input: 1, Output: 10}}}
	mux := http.NewServeMux()
	for _, r := range v1.New(v1.DB(db), v1.Pricing(table)).Routes() {
		mux.HandleFunc(r.Method+" "+r.Pattern, r.Handler)
	}
	ask := func(path string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/"+path, nil))
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	var session said
	ask("sessions/s_lost", &session)
	var turns struct{ Turns []said }
	ask("sessions/s_lost/turns", &turns)
	out := []string{"session " + session.String(), fmt.Sprint("turns ", turns.Turns)}
	var total struct{ Total said }
	var agents, models struct{ Groups []saidGroup }
	ask("stats?by=total&since=48h", &total)
	ask("stats?by=agent&since=48h", &agents)
	ask("stats?by=model&since=48h", &models)
	out = append(out, "all "+total.Total.String())
	for _, g := range agents.Groups {
		out = append(out, fmt.Sprintf("agent %s %s + %s, outcomes %s", g.Key, g.said, g.Delegated, g.Outcomes))
	}
	slices.SortFunc(models.Groups, func(a, b saidGroup) int { return strings.Compare(a.Key, b.Key) })
	for _, g := range models.Groups {
		out = append(out, fmt.Sprintf("model %s %s", g.Key, g.said))
	}
	return strings.Join(out, "\n")
}

func million(n int64) core.Usage { return core.Usage{InputTokens: n * 1_000_000} }

// TestStockAgentsBill: a stock agent's usage never held that of the agent
// under its tool, so each is its own part of the bill, in the turn as in
// the run.
func TestStockAgentsBill(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	span := func(id, parent, op string, attrs map[string]any) obsdb.Span {
		attrs["gen_ai.operation.name"], attrs["gen_ai.conversation.id"] = op, "s_lost"
		return obsdb.Span{TraceID: strings.Repeat("a", 32), SpanID: strings.Repeat(id, 16), ParentSpanID: strings.Repeat(parent, 16), Name: op, StatusCode: 1,
			Start: at, End: at.Add(time.Second), Attrs: attrs, Resource: map[string]any{}}
	}
	chat := func(model string) map[string]any {
		return map[string]any{"gen_ai.provider.name": "acme", "gen_ai.request.model": model, "gen_ai.usage.input_tokens": int64(1_000_000)}
	}
	b := obsdb.Batch{Spans: []obsdb.Span{
		span("1", "", "invoke_agent", map[string]any{"gen_ai.agent.name": "outer"}), span("2", "1", "chat", chat("small")),
		span("3", "1", "execute_tool", map[string]any{"gen_ai.tool.name": "ask"}),
		span("4", "3", "invoke_agent", map[string]any{"gen_ai.agent.name": "inner"}), span("5", "4", "chat", chat("big"))}}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, _ := open(t)
		write(t, db, b)
		if got := costs(t, db); !strings.HasPrefix(got, "session $11\nturns [$11]\nall $11\n") {
			t.Errorf("small's $1 and big's $10 come to\n%s", got)
		}
	})
}

// TestLostUsage: what is stored nowhere makes a cost unknown, with what is
// known beside it, on every route that counts it, and never a lower or a
// wrongly priced figure.
func TestLostUsage(t *testing.T) {
	small := func(steps ...wefttest.Step) core.Model { return acme{wefttest.Script(steps...), "small"} }
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		helper := pipelineAgent(p, "helper", acme{wefttest.Script(wefttest.Say("yes").WithUsage(million(1))), "big"})
		agent := pipelineAgent(p, "asker", small(
			wefttest.ToolCalls(wefttest.Call{Name: "ask", ID: "c1", Args: `{"prompt":"p"}`}).WithUsage(million(1)), wefttest.Say("done").WithUsage(million(1))),
			core.Subagent("ask", "Ask the helper.", helper, core.NoApproval()))
		mustRun(t, ctx, agent, core.Prompt("go"), core.Metadata(map[string]string{"weft.session.id": "s_lost", "weft.turn": "1"}))
	})
	child := func(attrs map[string]any) bool { return strings.Contains(fmt.Sprint(attrs["weft.run.id"]), "/") }
	without := func(gone func(name string, attrs map[string]any) bool) (out obsdb.Batch) {
		for _, s := range b.Spans {
			if !gone(s.Name, s.Attrs) {
				out.Spans = append(out.Spans, s)
			}
		}
		for _, r := range b.Records {
			if !gone(fmt.Sprint(r.Attrs["weft.event.type"]), r.Attrs) {
				out.Records = append(out.Records, r)
			}
		}
		return out
	}
	noChild := without(func(_ string, a map[string]any) bool { return child(a) })
	noEnd := without(func(name string, a map[string]any) bool {
		return !child(a) && (strings.HasPrefix(name, "invoke_agent") || name == "run_finish")
	})
	// Heard of last long ago: over, not running.
	ago := func(b obsdb.Batch) obsdb.Batch {
		b = cloned(b)
		for i := range b.Spans {
			b.Spans[i].Start, b.Spans[i].End = b.Spans[i].Start.Add(-time.Hour), b.Spans[i].End.Add(-time.Hour)
		}
		for i := range b.Records {
			b.Records[i].Time = b.Records[i].Time.Add(-time.Hour)
		}
		return b
	}
	const lost = `session over $2
turns [over $2]
all over $2
agent asker $2 + unknown, outcomes $2
model small $2`
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, c := range []struct {
			name   string
			b      obsdb.Batch
			delete bool
			want   string
		}{
			{"whole", ago(b), false, `session $12
turns [$12]
all $12
agent asker $2 + $10, outcomes $2
model big $10
model small $2`},
			{"child never stored", ago(noChild), false, lost},
			{"child deleted", ago(b), true, lost},
			{"end never arrived", ago(noEnd), false, `session over $12
turns [over $12]
all over $12
agent asker over $2 + $10, outcomes over $2
model big $10
model small over $2`},
		} {
			db, _ := open(t)
			write(t, db, c.b)
			if c.delete {
				page, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*", Agent: "helper"})
				if err != nil || len(page.Runs) != 1 {
					t.Fatalf("the helper's runs = %v, %v", page.Runs, err)
				}
				if err := db.DeleteRun(context.Background(), page.Runs[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			if got := costs(t, db); got != c.want {
				t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
			}
		}
	})
}

// TestToolCallsOfFork: by tool, a call a fork made while waiting ran in a
// trace of its own is of the fork's next run, and counted.
func TestToolCallsOfFork(t *testing.T) {
	b, _ := forkedWhileWaiting(t, true)
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, _ := open(t)
		write(t, db, b)
		page, err := db.(obsdb.Aggregator).Stats(context.Background(), obsdb.StatsQuery{RunQuery: obsdb.RunQuery{ParentRunID: "*"}, By: obsdb.StatsByTool,
			Since: b.Spans[0].Start.Add(-time.Hour), Until: b.Spans[0].Start.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Groups) != 1 || page.Groups[0].Key != "research" || page.Groups[0].Calls != 2 || page.Groups[0].Runs != 2 {
			t.Errorf("by tool = %+v, want research, called twice, by two runs", page.Groups)
		}
	})
}
