package obsdb_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/mw"
	"github.com/weftbase/weft/otel"

	v1 "github.com/weftbase/weftbase/api/http/v1"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/observe/cost"
)

// zeta is a scripted model of another provider.
type zeta struct{ core.Model }

func (zeta) Info() core.ModelInfo { return core.ModelInfo{Provider: "zeta", Name: "mini"} }

// asker reads /v1 of a store whose models cost, per million tokens in:
// big $10, small $1, zeta's mini $100.
func asker(t *testing.T, db obsdb.DB) func(path string, into any) {
	t.Helper()
	table := cost.Table{Models: []cost.ModelPrice{{Provider: "acme", ModelGlob: "big", Input: 10}, {Provider: "acme", ModelGlob: "small", Input: 1},
		{Provider: "zeta", ModelGlob: "mini", Input: 100}}}
	mux := http.NewServeMux()
	for _, r := range v1.New(v1.DB(db), v1.Pricing(table)).Routes() {
		mux.HandleFunc(r.Method+" "+r.Pattern, r.Handler)
	}
	return func(path string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/"+path, nil))
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
	}
}

// TestAnsweringModel: every figure is the sum of its model calls, each at
// the price of the model that answered it, whatever order the records
// came in and however often.
//
//	asker    step 0  big, asks the helper            1M  $10
//	           helper: small fails, mini answers     1M  $100
//	         step 1  big fails, small answers        1M  $1
//	         step 2  both fail, mini answers         1M  $100
func TestAnsweringModel(t *testing.T) {
	boom := errors.New("overloaded")
	one := million(1)
	call := func(name, id, args string) wefttest.Step {
		return wefttest.ToolCalls(wefttest.Call{Name: name, ID: id, Args: args}).WithUsage(one)
	}
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		helper := pipelineAgent(p, "helper", acme{wefttest.Script(wefttest.Fail(boom)), "small"},
			core.WrapModel(mw.Fallback(zeta{wefttest.Script(wefttest.Say("yes").WithUsage(one))})))
		agent := pipelineAgent(p, "asker", acme{wefttest.Script(call("ask", "c1", `{"prompt":"p"}`), wefttest.Fail(boom), wefttest.Fail(boom)), "big"},
			core.WrapModel(mw.Fallback(acme{wefttest.Script(call("lookup_order", "c2", `{"order_id":"A-1"}`), wefttest.Fail(boom)), "small"},
				zeta{wefttest.Script(wefttest.Say("done").WithUsage(one))})),
			lookupTool(), core.Subagent("ask", "Ask the helper.", helper, core.NoApproval()))
		mustRun(t, ctx, agent, core.Prompt("go"), core.Metadata(map[string]string{"weft.session.id": "s_answered", "weft.turn": "1"}))
	})
	root := ""
	for _, r := range b.Records {
		if id := fmt.Sprint(r.Attrs["weft.run.id"]); !strings.Contains(id, "/") {
			root = id
		}
	}
	noSpan := obsdb.Batch{Records: b.Records} // step 1's model call is told of by step_finish alone
	for _, s := range b.Spans {
		if s.Attrs["gen_ai.operation.name"] != "chat" || s.Attrs["weft.run.id"] != root || fmt.Sprint(s.Attrs["weft.step.index"]) != "1" {
			noSpan.Spans = append(noSpan.Spans, s)
		}
	}
	usd := func(v *float64) string {
		if v == nil {
			return "unknown"
		}
		return fmt.Sprintf("$%.0f", *v)
	}
	type row struct {
		said
		Agent     string
		Delegated *float64 `json:"delegated_cost_usd"`
		Usage     core.Usage
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for seed := range uint64(4) {
			db, _ := open(t)
			in := b
			if seed == 3 {
				in = noSpan
			}
			write(t, db, shuffled(in, seed)...)
			ask := asker(t, db)
			is := func(what, got, want string) {
				t.Helper()
				if got != want {
					t.Errorf("order %d: %s cost %s, want %s", seed, what, got, want)
				}
			}
			var run row
			ask("runs/"+root, &run)
			is("the run and its helper", usd(run.USD)+" + "+usd(run.Delegated), "$111 + $100")
			var found struct{ Runs []row }
			ask("runs?q=&sort=cost&all=1", &found)
			for i, want := range []string{"asker $111", "helper $100"} {
				if i < len(found.Runs) {
					is(fmt.Sprint("the search's row ", i), found.Runs[i].Agent+" "+usd(found.Runs[i].USD), want)
				}
			}
			var session struct {
				said
				Usage core.Usage
			}
			ask("sessions/s_answered", &session)
			is("the session", usd(session.USD), "$211")
			if session.Usage.InputTokens != 4_000_000 {
				t.Errorf("order %d: the session's usage is %+v", seed, session.Usage)
			}
			var turns struct{ Turns []said }
			ask("sessions/s_answered/turns", &turns)
			is("the turn", usd(turns.Turns[0].USD), "$211")
			var family struct {
				Nodes []said
			}
			ask("sessions/s_answered/family", &family)
			if len(family.Nodes) != 2 {
				t.Fatalf("order %d: family %+v", seed, family)
			}
			is("the family's nodes", usd(family.Nodes[0].USD)+" + "+usd(family.Nodes[1].USD), "$111 + $100")
			if seed == 3 {
				continue // statistics count the model calls that are stored
			}
			for i, want := range []string{"$10", "$1", "$100"} {
				var step said
				ask(fmt.Sprintf("runs/%s/steps/%d", root, i), &step)
				is(fmt.Sprint("step ", i), usd(step.USD), want)
			}
			var total struct{ Total said }
			ask("stats?by=total&since=48h", &total)
			is("in all", usd(total.Total.USD), "$211")
			var agents, models struct{ Groups []saidGroup }
			ask("stats?by=agent&since=48h", &agents)
			for _, g := range agents.Groups {
				is("agent "+g.Key, usd(g.USD)+" + "+usd(g.Delegated.USD), map[string]string{"asker": "$111 + $100", "helper": "$100 + $0"}[g.Key])
			}
			ask("stats?by=model&since=48h", &models)
			if len(models.Groups) != 3 {
				t.Errorf("order %d: models %+v", seed, models.Groups)
			}
			for _, g := range models.Groups {
				is("model "+g.Key, usd(g.USD), map[string]string{"big": "$10", "small": "$1", "mini": "$200"}[g.Key])
			}
		}
	})
}
