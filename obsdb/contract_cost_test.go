package obsdb_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	v1 "github.com/weftbase/weftbase/api/http/v1"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/observe/cost"
)

// acme is a scripted model under a name that has a price.
type acme struct {
	core.Model
	name string
}

func (m acme) Info() core.ModelInfo { return core.ModelInfo{Provider: "acme", Name: m.name} }

// TestSessionBill is one session worked out by hand and read back on
// every route that says what it cost, in both stores. Dollars per
// million tokens, in and out: big 10 and 100, small 1 and 10, mid 2 and
// 20, sum 3 and 30.
//
//	turn 1  try 1, cut off in the call          big      0 /  0   $0
//	        try 2, the answer                   big    10k / 1k   $0.20
//	turn 2  step 0, asks the Subagent           big    20k / 1k   $0.30
//	          the Subagent (researcher)         small 100k / 10k  $0.20
//	        step 1, asks the subagent             big    30k / 1k   $0.40
//	          the subagent's session (analyst)    mid   300k / 10k  $0.80
//	        step 2, asks a refund, denied       big    10k / 1k   $0.20
//	        step 3, the answer                  big    10k / 1k   $0.20
//	        the summary, asked for after it     sum     1M / 10k  $3.30
//	turn 3  step 0, looks something up          big    10k / 1k   $0.20
//	        step 1, canceled in the call        big      0 /  0   $0
//
// The turns come to 0.20, 1.30 and 0.20, the session to 1.70. The subagent
// (0.80) and the summary (3.30) are beside it: 5.80 was spent in all.
func TestSessionBill(t *testing.T) {
	use := func(kin, kout int64) core.Usage {
		return core.Usage{InputTokens: kin * 1000, OutputTokens: kout * 1000}
	}
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		researcher := pipelineAgent(p, "researcher", acme{wefttest.Script(wefttest.Say("Monday.").WithUsage(use(100, 10))), "small"},
			core.Instructions("You research orders."))
		analyst := obsdbtest.Define(t, "analyst", pipelineAgent(p, "analyst",
			acme{wefttest.Script(wefttest.Say("P/E 18.2.").WithUsage(use(300, 10))), "mid"}, core.Instructions("You analyse markets.")))
		call := func(name, id, args string) wefttest.Step {
			return wefttest.ToolCalls(wefttest.Call{Name: name, ID: id, Args: args})
		}
		starts := make(chan struct{}, 20)
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", acme{wefttest.Script(
			wefttest.Hang(), wefttest.Say("Hello.").WithUsage(use(10, 1)),
			call("research", "q1", `{"prompt":"When did A-1002 ship?"}`).WithUsage(use(20, 1)),
			call("analyse", "d1", `{"prompt":"Analyse ACME"}`).WithUsage(use(30, 1)),
			call("issue_refund", "r1", `{"order_id":"A-1002"}`).WithUsage(use(10, 1)),
			wefttest.Say("No refund.").WithUsage(use(10, 1)),
			call("lookup_order", "l1", `{"order_id":"A-1002"}`).WithUsage(use(10, 1)), wefttest.Hang(),
		), "big"}, core.Instructions("You are a support agent."), lookupTool(),
			core.Subagent("research", "Research an order.", researcher, core.NoApproval()), asks("issue_refund", core.RequireApproval()),
			core.Tap(func(_ context.Context, ev core.Event) {
				if _, ok := ev.(core.StepStart); ok {
					starts <- struct{}{}
				}
			})),
			thread.Subagent("analyse", "Delegate a market analysis.", analyst, thread.ToolPolicy(core.NoApproval())),
			thread.Compaction(thread.CompactionConfig{KeepRecent: 200, SummaryModel: acme{wefttest.Script(
				wefttest.Say("SUMMARY: refused.").WithUsage(use(1000, 10))), "sum"}}))
		h := obsdbtest.NewIdleThreads(t, []*thread.Definition{def})
		s := h.Start("", "s_bill", def, thread.PublicID("pub_bill"))

		first := h.Send(s, "Hello. "+strings.Repeat("Some notes. ", 500))
		cut, cancel := context.WithCancel(ctx)
		go func() { <-starts; cancel() }()
		if _, err := h.Worker.Wake(cut, s.Key()); err == nil {
			t.Fatal("the cut wake ended without an error")
		}
		h.Run()
		if _, err := first.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		h.Idle()
		h.Ask(s, "When did it ship, what is ACME worth, and refund me. "+strings.Repeat("More notes. ", 500))
		time.Sleep(60 * time.Millisecond) // the person thinks
		h.Must(h.Decide(s, "r1").Deny(ctx, "over the limit"))
		h.Idle()
		if _, err := h.Worker.Compact(ctx, s.Key()); err != nil {
			t.Fatal(err)
		}
		h.Idle()
		for len(starts) > 0 {
			<-starts
		}
		last := h.Send(s, "Look it up again.")
		<-starts
		<-starts // step 1's call hangs
		h.Must(last.Cancel(ctx))
		h.Idle()
	})

	table := cost.Table{Models: []cost.ModelPrice{
		{Provider: "acme", ModelGlob: "big", Input: 10, Output: 100}, {Provider: "acme", ModelGlob: "small", Input: 1, Output: 10},
		{Provider: "acme", ModelGlob: "mid", Input: 2, Output: 20}, {Provider: "acme", ModelGlob: "sum", Input: 3, Output: 30}}}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, _ := open(t)
		write(t, db, shuffled(b, 1)...)
		mux := http.NewServeMux()
		for _, r := range v1.New(v1.DB(db), v1.Pricing(table)).Routes() {
			mux.HandleFunc(r.Method+" "+r.Pattern, r.Handler)
		}
		ask := func(path string, into any) {
			t.Helper()
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/"+path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
				t.Fatal(err)
			}
		}
		is := func(what string, got bill, in, out int64, usd string) {
			t.Helper()
			if s := got.String(); s != fmt.Sprintf("%dk/%dk $%s", in, out, usd) {
				t.Errorf("%s = %s, want %dk/%dk $%s", what, s, in, out, usd)
			}
		}

		// The session, on its page and in the list.
		var doc billDoc
		var list struct{ Sessions []billDoc }
		ask("sessions/s_bill", &doc)
		ask("sessions?q=s_bill", &list)
		for _, d := range []billDoc{doc, list.Sessions[0]} {
			is("the session", d.bill(), 190, 16, "1.70")
			is("its subagents", bill{d.DelegatedUsage, d.DelegatedCost.USD}, 300, 10, "0.80")
			is("its summaries", bill{d.SummarizerUsage, d.SummarizerCost.USD}, 1000, 10, "3.30")
			if d.Turns != 3 || d.Runs != 8 {
				t.Errorf("%d turns, %d runs; want 3 and 8", d.Turns, d.Runs)
			}
		}

		// Its turns.
		var turns struct {
			Turns []struct {
				billRow
				Key, Status string
				RunCount    int    `json:"run_count"`
				FirstRunID  string `json:"first_run_id"`
				Started     time.Time
				Finished    time.Time
				Duration    int64 `json:"duration_ms"`
				Waited      int64 `json:"waited_ms"`
				Denied      int
			}
		}
		ask("sessions/s_bill/turns", &turns)
		if len(turns.Turns) != 3 {
			t.Fatalf("%d turns", len(turns.Turns))
		}
		for i, want := range []struct {
			in, out int64
			usd     string
			status  string
			runs    int
		}{{10, 1, "0.20", "succeeded", 2}, {170, 14, "1.30", "succeeded", 4}, {10, 1, "0.20", "cancelled", 2}} {
			tn := turns.Turns[i]
			is(fmt.Sprintf("turn %d", i+1), tn.bill(), want.in, want.out, want.usd)
			if tn.Status != want.status || tn.RunCount != want.runs {
				t.Errorf("turn %d: %s in %d runs, want %s in %d", i+1, tn.Status, tn.RunCount, want.status, want.runs)
			}
			all := tn.Finished.Sub(tn.Started).Milliseconds()
			if d := all - tn.Duration - tn.Waited; d < 0 || d > 2 {
				t.Errorf("turn %d: %d ms and %d ms of waiting, of %d", i+1, tn.Duration, tn.Waited, all)
			}
		}
		two := turns.Turns[1]
		if two.Denied != 1 || two.Waited < 50 || turns.Turns[0].Waited != 0 {
			t.Errorf("turn 2: %d denied, waited %d ms (turn 1: %d)", two.Denied, two.Waited, turns.Turns[0].Waited)
		}

		// The run that asked the Subagent, and the Subagent's own.
		var run struct {
			billRow
			Delegated *float64 `json:"delegated_cost_usd"`
			Children  []struct {
				billRow
				Agent string
			}
		}
		ask("runs/"+two.FirstRunID, &run)
		is("step 0's run", run.bill(), 20, 1, "0.30")
		if len(run.Children) != 1 || run.Children[0].Agent != "researcher" || fmt.Sprintf("%.2f", *run.Delegated) != "0.20" {
			t.Fatalf("step 0's run delegated %+v", run)
		}
		is("the Subagent's run", run.Children[0].bill(), 100, 10, "0.20")

		// The statistics.
		window := "&since=" + url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)) + "&buckets=1"
		groups := func(by string) map[string]billGroup {
			var page struct{ Groups []billGroup }
			ask("stats?by="+by+window, &page)
			out := map[string]billGroup{}
			for _, g := range page.Groups {
				out[g.Key] = g
			}
			return out
		}
		agents := groups("agent")
		support := agents["support"]
		is("agent support", support.bill(), 1090, 16, "4.80") // its calls 1.50, the summary 3.30
		is("agent support's subagents", support.Delegated.bill(), 100, 10, "0.20")
		is("agent analyst", agents["analyst"].bill(), 300, 10, "0.80")
		if s := support; s.Runs != 8 || s.Failed != 0 || s.Cancelled != 2 || s.Calls != 8 || s.Summaries != 1 || s.Denials != 1 ||
			s.Turns.Count != 3 || s.Turns.Succeeded != 2 || s.Turns.Cancelled != 1 || s.Turns.Failed != 0 || *s.Turns.FailureRate != 0 || s.Turns.DurationMS.N != 3 {
			t.Errorf("agent support = %+v, turns %+v", s, s.Turns)
		}
		if a := agents["analyst"]; len(agents) != 2 || a.Runs != 1 || a.Turns.Count != 1 {
			t.Errorf("agents = %+v", agents)
		}
		models := groups("model")
		is("model big", models["big"].bill(), 90, 6, "1.50")
		is("model small", models["small"].bill(), 100, 10, "0.20")
		is("model mid", models["mid"].bill(), 300, 10, "0.80")
		is("model sum", models["sum"].bill(), 1000, 10, "3.30")
		if m := models["sum"]; len(models) != 4 || m.Calls != 0 || m.Summaries != 1 || models["big"].Calls != 8 {
			t.Errorf("models = %+v", models)
		}
		tools := groups("tool") // analyse started a session: no record of it names the tool
		for name, want := range map[string][3]int64{"research": {1, 0, 1}, "analyse": {0, 0, 0}, "lookup_order": {1, 0, 1}, "issue_refund": {0, 1, 0}} {
			if g := tools[name]; [3]int64{g.Calls, g.Denials, g.Runs} != want || g.FailedCalls != 0 {
				t.Errorf("tool %s = %+v, want calls, denials, runs %v", name, g, want)
			}
		}
		var total struct {
			Total struct {
				billFlat
				Runs, Cancelled, Failed int
				Denied                  int `json:"approvals_denied"`
				Turns                   billTurns
			}
		}
		ask("stats?by=total"+window, &total)
		is("in all", total.Total.bill(), 1490, 36, "5.80")
		if a := total.Total; a.Runs != 9 || a.Cancelled != 2 || a.Failed != 0 || a.Denied != 1 || a.Turns.Count != 4 || a.Turns.Succeeded != 3 {
			t.Errorf("in all: %+v", a)
		}
		// A Subagent is found by the run that asked for it.
		var kids struct{ Groups []billGroup }
		ask("stats?by=agent&parent="+two.FirstRunID+window, &kids)
		if len(kids.Groups) != 1 || kids.Groups[0].Key != "researcher" || kids.Groups[0].Turns != nil {
			t.Errorf("the children of step 0's run = %+v", kids)
		}
	})
}

// TestStatsOfFixtures: over every fixture the statistics add up, however
// they are grouped, and the two stores give one answer.
func TestStatsOfFixtures(t *testing.T) {
	cases, err := filepath.Glob(filepath.Join(contractDir, "*", "logs.json"))
	if err != nil || len(cases) == 0 {
		t.Fatal("no fixtures", err)
	}
	since, until := fixtureEpoch.AddDate(-1, 0, 0), fixtureEpoch.AddDate(1, 0, 0)
	first := map[string]string{} // the first store's answers
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, c := range cases {
			name := filepath.Base(filepath.Dir(c))
			db, _ := open(t)
			write(t, db, readCase(t, filepath.Dir(c)))
			pages := map[obsdb.StatsBy]obsdb.StatsPage{}
			usage := map[obsdb.StatsBy]core.Usage{}
			for _, by := range []obsdb.StatsBy{obsdb.StatsByTotal, obsdb.StatsByAgent, obsdb.StatsByModel, obsdb.StatsByStep, obsdb.StatsByTool, obsdb.StatsByErrorType} {
				page, err := db.(obsdb.Aggregator).Stats(context.Background(), obsdb.StatsQuery{RunQuery: obsdb.RunQuery{ParentRunID: "*"},
					By: by, Since: since, Until: until, Buckets: 3})
				if err != nil {
					t.Fatalf("%s by %s: %v", name, by, err)
				}
				for _, g := range page.Groups {
					usage[by] = usage[by].Add(g.Usage)
				}
				pages[by] = page
				got, err := json.Marshal(page)
				if err != nil {
					t.Fatal(err)
				}
				if k := name + " by " + string(by); first[k] == "" {
					first[k] = string(got)
				} else if first[k] != string(got) {
					t.Errorf("%s:\n sqlite     %s\n clickhouse %s", k, first[k], got)
				}
			}
			for _, by := range []obsdb.StatsBy{obsdb.StatsByAgent, obsdb.StatsByModel} {
				if usage[by] != usage[obsdb.StatsByTotal] {
					t.Errorf("%s: by %s adds up to %+v, by total to %+v", name, by, usage[by], usage[obsdb.StatsByTotal])
				}
			}
			outcomes(t, db, since, until)
			var turns, began int64
			for _, g := range pages[obsdb.StatsByAgent].Groups {
				turns += g.Turns.Turns
			}
			sessions, err := db.Sessions(context.Background(), obsdb.SessionQuery{Limit: 500})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range sessions.Sessions {
				page, err := db.Turns(context.Background(), obsdb.TurnQuery{Session: s.Key(), Limit: 500})
				if err != nil {
					t.Fatal(err)
				}
				for _, tn := range page.Turns {
					if !tn.Started.Before(since) && tn.Started.Before(until) {
						began++
					}
				}
			}
			if turns != began {
				t.Errorf("%s: %d turns counted, the sessions have %d", name, turns, began)
			}
		}
	})
}

// outcomes checks DB.Outcomes against the whole rows of the same runs.
func outcomes(t *testing.T, db obsdb.DB, since, until time.Time) {
	t.Helper()
	ctx := context.Background()
	all, err := db.Runs(ctx, obsdb.RunQuery{ParentRunID: "*", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]obsdb.RunRow{}
	for _, r := range all.Runs {
		byID[r.ID] = r
	}
	workedBefore := func(r obsdb.RunRow) (sum time.Duration) {
		for r = byID[r.ResumedFrom]; r.ID != ""; r = byID[r.ResumedFrom] {
			if r.Finished != nil {
				sum += r.Finished.Sub(r.Started)
			}
		}
		return sum
	}
	for _, q := range []obsdb.RunQuery{{}, {ParentRunID: "*"}, {ParentRunID: "*", Agent: "support"}, {ParentRunID: "*", Status: obsdb.StatusSucceeded}} {
		got, err := db.Outcomes(ctx, q, since, until, 500)
		if err != nil {
			t.Fatal(err)
		}
		q.Limit = 500
		page, err := db.Runs(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var want []obsdb.RunRow
		for i, r := range page.Runs {
			if i < len(got) && (got[i].ParentRunID == "") == (r.ParentRunID == "") {
				got[i].ParentRunID = "" // as recorded: it may name the call
			}
			want = append(want, obsdb.RunRow{ID: r.ID, Agent: r.Agent, Status: r.Status, ErrorType: r.ErrorType, Pending: r.Pending,
				ResumedBy: r.ResumedBy, Started: r.Started, Finished: r.Finished, LastSeen: r.LastSeen, WorkedBefore: workedBefore(r)})
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Outcomes of %+v = %+v\nthe rows say %+v", q, got, want)
		}
		if first, err := db.Outcomes(ctx, q, since, until, 1); err != nil || len(first) != min(1, len(want)) || len(first) == 1 && first[0].ID != want[0].ID {
			t.Errorf("the newest of %+v = %+v, %v", q, first, err)
		}
	}
}

// bill is tokens and their price as a route says them.
type bill struct {
	use core.Usage
	usd *float64
}

func (b bill) String() string {
	usd := "unknown"
	if b.usd != nil {
		usd = fmt.Sprintf("%.2f", *b.usd)
	}
	return fmt.Sprintf("%dk/%dk $%s", b.use.InputTokens/1000, b.use.OutputTokens/1000, usd)
}

type billCost struct {
	USD *float64 `json:"cost_usd"`
}

type billRow struct {
	Usage core.Usage
	billCost
}

func (r billRow) bill() bill { return bill{r.Usage, r.USD} }

type billDoc struct {
	billRow
	Turns, Runs     int
	DelegatedUsage  core.Usage `json:"delegated_usage"`
	DelegatedCost   billCost   `json:"delegated_cost"`
	SummarizerUsage core.Usage `json:"summarizer_usage"`
	SummarizerCost  billCost   `json:"summarizer_cost"`
}

type billFlat struct {
	In  int64 `json:"input_tokens"`
	Out int64 `json:"output_tokens"`
	billCost
}

func (f billFlat) bill() bill {
	return bill{core.Usage{InputTokens: f.In, OutputTokens: f.Out}, f.USD}
}

type billTurns struct {
	Count, Succeeded, Failed, Cancelled int
	FailureRate                         *float64 `json:"failure_rate"`
	DurationMS                          *struct {
		N int
	} `json:"duration_ms"`
}

type billGroup struct {
	Key string
	billFlat
	Runs, Failed, Cancelled, Calls, Summaries, Denials int64
	FailedCalls                                        int64 `json:"failed_calls"`
	Turns                                              *billTurns
	Delegated                                          billFlat
}
