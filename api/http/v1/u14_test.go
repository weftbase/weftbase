package v1

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	pricing "github.com/weftbase/weftbase/observe/cost"
)

// TestHelperChildSession (O11, D3; UX-B-05, UX-E-21, UX-B-35):
// investment-lead, a session's turn, delegates through a thread.Helper
// (call d1) to market-analyst. The child session's run carries no link
// to a run — its lineage is the session's (weft.session.parent, and
// weft.session.parent_call, the parent's step) — so it is no child run
// of the lead's; its session is listed with that lineage, and under the
// lead's session (delegated), whose own usage and cost stay its own
// turn's and whose delegated figures carry the child's, once.
func TestHelperChildSession(t *testing.T) {
	_, ts, p := pricedServer(t,
		pricing.ModelPrice{Provider: "wefttest", ModelGlob: "lead-m", Input: 1000, Output: 2000},
		pricing.ModelPrice{Provider: "wefttest", ModelGlob: "analyst-m", Input: 100, Output: 200})
	ctx := context.Background()
	obs := []core.Option{core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider())}
	analyst := obsdbtest.Define(t, "market-analyst", core.New(namedModel{wefttest.Script(
		wefttest.Say("ACME: P/E 18.2, momentum +12% — strong."),
	), "analyst-m"}, append(obs, core.Name("market-analyst"))...))
	lead := obsdbtest.Define(t, "investment-lead", core.New(namedModel{wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{Name: "market_analyst", ID: "d1", Args: `{"prompt":"Analyse ACME"}`}),
		wefttest.Say("Recommend ACME."),
	), "lead-m"}, append(obs, core.Name("investment-lead"))...),
		thread.Helper("market_analyst", "Delegate a market analysis.", analyst))
	th := obsdbtest.NewThreads(t, []*thread.Definition{lead})
	s := th.Start("", "s_lead", lead, thread.PublicID("pub_analysts"))
	if res := th.Ask(s, "Get a market analysis of ACME from the market_analyst and give me a one-line recommendation."); res.State != thread.TurnAnswered {
		t.Fatalf("turn = %+v, want answered", res)
	}
	th.Idle()
	childSession := th.Child(s)
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	type runRow struct {
		ID          string            `json:"id"`
		ParentRunID string            `json:"parent_run_id"`
		CallerRunID string            `json:"caller_run_id"`
		SessionID   string            `json:"session_id"`
		Agent       string            `json:"agent"`
		Meta        map[string]string `json:"meta"`
		Status      string            `json:"status"`
	}
	var page struct {
		Runs []runRow `json:"runs"`
	}
	getUntil(t, ts, "/v1/runs?session="+childSession, &page, func() bool { return len(page.Runs) == 1 && page.Runs[0].Status == "succeeded" })
	row := page.Runs[0]
	if row.ParentRunID != "" || row.CallerRunID != "" {
		t.Errorf("child run link: parent %q, caller %q; want none (the link is the session's)", row.ParentRunID, row.CallerRunID)
	}
	if row.Agent != "market-analyst" || row.Meta["weft.session.parent"] != "s_lead" || row.Meta["weft.session.parent_call"] == "" {
		t.Errorf("child run = %+v, want agent market-analyst and the lineage s_lead with its step", row)
	}
	var leadRuns struct {
		Runs []struct {
			ID       string            `json:"id"`
			Children []json.RawMessage `json:"children"`
		} `json:"runs"`
	}
	getUntil(t, ts, "/v1/runs?session=s_lead", &leadRuns, func() bool { return len(leadRuns.Runs) == 2 })

	type sess struct {
		ID            string     `json:"session_id"`
		Agent         string     `json:"agent"`
		Turns         int        `json:"turns"`
		Usage         core.Usage `json:"usage"`
		ParentSession string     `json:"parent_session"`
		ParentTurn    int        `json:"parent_turn"`
		ParentTurnKey string     `json:"parent_turn_key"`
		ParentCall    string     `json:"parent_call"`
		CostUSD       *float64   `json:"cost_usd"`
	}
	var child sess
	getUntil(t, ts, "/v1/sessions/"+childSession, &child, func() bool { return child.ID == childSession })
	if child.Agent != "market-analyst" || child.Turns != 1 || child.ParentSession != "s_lead" || child.ParentCall != row.Meta["weft.session.parent_call"] {
		t.Errorf("child session = %+v, want market-analyst, one turn, lineage s_lead and its step", child)
	}
	var list struct {
		Sessions []sess `json:"sessions"`
		Total    int    `json:"total"`
	}
	getUntil(t, ts, "/v1/sessions", &list, func() bool { return list.Total == 2 })
	if i := slices.IndexFunc(list.Sessions, func(x sess) bool { return x.ID == childSession }); i < 0 || list.Sessions[i].ParentSession != "s_lead" {
		t.Errorf("/v1/sessions = %+v, want the child session %s listed with its lineage", list.Sessions, childSession)
	}

	// The lead's session: its own turn's bill, the child under delegated.
	var parent struct {
		sess
		Delegated      []sess     `json:"delegated"`
		DelegatedUsage core.Usage `json:"delegated_usage"`
		DelegatedCost  *float64   `json:"delegated_sessions_cost_usd"`
		DelegatedKnown bool       `json:"delegated_sessions_cost_known"`
	}
	getUntil(t, ts, "/v1/sessions/s_lead", &parent, func() bool { return len(parent.Delegated) == 1 })
	if parent.Usage.InputTokens != 20 || usd(parent.CostUSD) != "0.04" {
		t.Errorf("lead session: usage %+v, cost %s; want its own turn alone, 20 in, $0.04", parent.Usage, usd(parent.CostUSD))
	}
	d := parent.Delegated[0]
	if d.ID != childSession || d.Agent != "market-analyst" || usd(d.CostUSD) != "0.002" {
		t.Errorf("lead session delegated = %+v, want %s (market-analyst, $0.002)", d, childSession)
	}
	if parent.DelegatedUsage.InputTokens != 10 || parent.DelegatedUsage.OutputTokens != 5 || !parent.DelegatedKnown || usd(parent.DelegatedCost) != "0.002" {
		t.Errorf("lead session delegated figures: usage %+v, cost %s known %v; want 10/5 and $0.002", parent.DelegatedUsage, usd(parent.DelegatedCost), parent.DelegatedKnown)
	}
	// The lead's turn is two runs of one turn, and the child's lineage
	// names that turn.
	if parent.Turns != 1 {
		t.Errorf("lead session turns = %d, want 1", parent.Turns)
	}
	if child.ParentTurn != 1 || d.ParentTurn != 1 {
		t.Errorf("child's parent turn = %d, listed %d, want 1", child.ParentTurn, d.ParentTurn)
	}
	fetchJSON(t, ts, "/v1/sessions/s_lead/turns/"+child.ParentTurnKey, nil) // the key names it
	if child.ParentTurnKey == "" || d.ParentTurnKey != child.ParentTurnKey {
		t.Errorf("child's parent turn key = %q, listed %q", child.ParentTurnKey, d.ParentTurnKey)
	}
}
