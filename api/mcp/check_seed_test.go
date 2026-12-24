//go:build livecheck

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/client/rest"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// The investigation shapes `make mcp-check` asks explain_failure and
// session about: built here, run on wefttest scripted models (no
// provider, WEFT_MODEL_REQUESTS=deny) through the real otel pipeline
// into the scratch server's OTLP ingest.
const (
	chkSubFailed = "c5b0000000000000000000000000f001" // sub.failed: a child's failure is data the parent reads
	chkChaos     = "c5b0000000000000000000000000c405" // agentic.chaos: six children, four failure shapes
	chkOpsSess   = "s_chk_ops"                        // a thread turn parked on deploy, denied by alice
	chkChatSess  = "s_chk_chat"                       // a nine-turn session
)

// hangModel never answers: it waits for its context (the Subagent
// Timeout reaps it).
type hangModel struct{}

func (hangModel) Stream(ctx context.Context, _ core.ModelRequest) iter.Seq2[core.ModelEvent, error] {
	return func(yield func(core.ModelEvent, error) bool) {
		<-ctx.Done()
		yield(nil, ctx.Err())
	}
}

// seedInvestigations runs the four shapes into the server at base and
// waits until each run reads settled there. It answers the runs of the two
// sessions, oldest first: the step that asked for the deploy, the step
// that answered; a lookup and an answer for each of the nine turns.
func seedInvestigations(t *testing.T, ctx context.Context, base, token string) (opsRuns, chatRuns []string) {
	t.Helper()
	p, err := exporter.Start(ctx, exporter.Remote(base, token), otel.NoGlobal(), otel.NoEnv())
	if err != nil {
		t.Fatal(err)
	}
	prov := func(opts ...core.Option) []core.Option {
		return append(opts, core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider()))
	}

	// sub.failed: the shipping-quote child hits a carrier outage; the
	// parent reads SUBAGENT_FAILED and offers a fallback — it succeeds.
	quoter := core.New(wefttest.Script(wefttest.Fail(errors.New("carrier API outage: DHL rates unavailable"))),
		prov(core.Name("shipping-quoter"))...)
	checkout := core.New(wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{ID: "q1", Name: "shipping_quote", Args: `{"prompt":"Quote 2 kg Lisbon to Berlin"}`}),
		wefttest.Say("Express quotes are down; standard shipping is €7.90, 4–6 days."),
	), prov(core.Name("checkout-assistant"), core.Subagent("shipping_quote", "Quote shipping.", quoter, core.NoApproval()))...)
	if _, err := checkout.Generate(ctx, core.RunID(chkSubFailed), core.Prompt("How much to ship my order to Berlin?")); err != nil {
		t.Fatalf("sub.failed: %v", err)
	}

	// agentic.chaos: six reviewers in one step — two clean, the IP
	// reviewer's provider down (SUBAGENT_FAILED), the tax reviewer
	// timed out, the NDA signer parked (SUBAGENT_PENDING), the
	// litigation reviewer's OCR tool panicking inside a child that
	// recovers.
	type nda struct {
		Counterparty string `json:"counterparty"`
	}
	type doc struct {
		Doc string `json:"doc"`
	}
	ok := func(name, verdict string) *core.Agent {
		return core.New(wefttest.Script(wefttest.Say(verdict)), prov(core.Name(name))...)
	}
	signer := core.New(wefttest.Script(wefttest.ToolCalls(wefttest.Call{ID: "n1", Name: "sign_nda", Args: `{"counterparty":"Northwind GmbH"}`})),
		prov(core.Name("nda-signer"), core.Tool("sign_nda", "Sign an NDA.", func(context.Context, nda) (string, error) { return "signed", nil },
			core.RequireApproval()))...)
	litigation := core.New(wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{ID: "o1", Name: "ocr_exhibit", Args: `{"doc":"exhibit-12.pdf"}`}),
		wefttest.Say("OCR failed on exhibit 12; reviewed the text layer: no pending litigation"),
	), prov(core.Name("litigation-reviewer"), core.Tool("ocr_exhibit", "OCR a scanned exhibit.", func(context.Context, doc) (string, error) {
		panic("ocr engine: nil page")
	}, core.NoApproval()))...)
	lead := core.New(wefttest.Script(
		wefttest.ToolCalls(
			wefttest.Call{ID: "f1", Name: "review_financials", Args: `{"prompt":"Review the financial statements folder"}`},
			wefttest.Call{ID: "h1", Name: "review_hr", Args: `{"prompt":"Review the HR folder"}`},
			wefttest.Call{ID: "i1", Name: "review_ip", Args: `{"prompt":"Review the patents folder"}`},
			wefttest.Call{ID: "t1", Name: "review_tax", Args: `{"prompt":"Review the tax filings"}`},
			wefttest.Call{ID: "s1", Name: "sign_nda", Args: `{"prompt":"Countersign the Northwind NDA"}`},
			wefttest.Call{ID: "l1", Name: "review_litigation", Args: `{"prompt":"Review the litigation exhibits"}`},
		),
		wefttest.Say("Data room: 2 folders clean, IP and tax pending re-review, NDA awaiting sign-off, litigation clear."),
	), prov(core.Name("deal-lead"),
		core.Subagent("review_financials", "Review financials.", ok("financials-reviewer", "financials clean"), core.NoApproval()),
		core.Subagent("review_hr", "Review HR.", ok("hr-reviewer", "HR clean"), core.NoApproval()),
		core.Subagent("review_ip", "Review IP.", core.New(wefttest.Script(wefttest.Fail(errors.New("provider maintenance window"))), prov(core.Name("ip-reviewer"))...), core.NoApproval()),
		core.Subagent("review_tax", "Review tax.", core.New(hangModel{}, prov(core.Name("tax-reviewer"))...), core.Timeout(150*time.Millisecond), core.NoApproval()),
		core.Subagent("sign_nda", "Countersign an NDA.", signer, core.NoApproval()),
		core.Subagent("review_litigation", "Review litigation.", litigation, core.NoApproval()),
		core.Parallelism(6), core.MaxSteps(4))...)
	if _, err := lead.Generate(ctx, core.RunID(chkChaos), core.Prompt("Review the Northwind data room.")); err != nil {
		t.Fatalf("agentic.chaos: %v", err)
	}

	// A thread turn parked on deploy; alice denies it; the turn goes on
	// and answers.
	type env struct {
		Env string `json:"env"`
	}
	ops := core.New(wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{ID: "d1", Name: "deploy", Args: `{"env":"prod"}`}),
		wefttest.Say("Deploy to prod cancelled: alice denied it (change freeze)."),
	), prov(core.Name("ops-bot"), core.Tool("deploy", "Deploy a build.", func(_ context.Context, in env) (string, error) {
		return "deployed to " + in.Env, nil
	}, core.RequireApproval()))...)
	opsDef := obsdbtest.Define(t, "ops-bot", ops)
	opsTh := obsdbtest.NewThreads(t, []*thread.Definition{opsDef})
	s := opsTh.Start("", chkOpsSess, opsDef, thread.PublicID("pub_chk_ops"))
	if res := opsTh.Ask(s, "Deploy build 1.4.2 to prod."); len(res.ToolApprovals) != 1 {
		t.Fatalf("ops: %+v, want one parked call", res)
	}
	if err := opsTh.Decide(s, "d1").Deny(ctx, "change freeze until Monday", thread.Actor("alice")); err != nil {
		t.Fatalf("ops decide: %v", err)
	}
	opsTh.Idle()

	// A nine-turn session as a support desk runs one: every turn looks
	// the order up (a tool call, then the answer), every third lookup
	// fails (the order service times out) and the agent says so; the
	// customer's messages are real length (~220 characters).
	type order struct {
		OrderID string `json:"order_id"`
	}
	lookup := core.Tool("lookup_order", "Look up an order by id.", func(_ context.Context, in order) (string, error) {
		var n int
		_, _ = fmt.Sscanf(in.OrderID, "A-%d", &n)
		if (n-1000)%3 == 0 { // turns 3, 6 and 9
			return "", fmt.Errorf("order service timed out after 5s looking up %s", in.OrderID)
		}
		return fmt.Sprintf(`{"order":%q,"status":"packed","carrier":"DHL Express","eta":"tomorrow 10:00"}`, in.OrderID), nil
	}, core.NoApproval())
	var turns []wefttest.Step
	for i := 1; i <= 9; i++ {
		id := fmt.Sprintf("A-%d", 1000+i)
		answer := fmt.Sprintf("Turn %d: order %s is packed and leaves the Lisbon warehouse tomorrow morning by DHL Express; you will get the tracking link by email tonight.", i, id)
		if i%3 == 0 {
			answer = fmt.Sprintf("Turn %d: I could not reach the order service for %s just now; I have flagged it and a colleague will email you within the hour.", i, id)
		}
		turns = append(turns, wefttest.ToolCalls(wefttest.Call{ID: "call_1", Name: "lookup_order", Args: fmt.Sprintf(`{"order_id":%q}`, id)}), wefttest.Say(answer))
	}
	chat := core.New(wefttest.Script(turns...), prov(core.Name("support-desk"), lookup)...)
	chatDef := obsdbtest.Define(t, "support-desk", chat)
	chatTh := obsdbtest.NewThreads(t, []*thread.Definition{chatDef})
	cs := chatTh.Start("", chkChatSess, chatDef, thread.PublicID("pub_chk_chat"))
	for i := 1; i <= 9; i++ {
		chatTh.Ask(cs, fmt.Sprintf("Hi, this is Maria again. Where is my order A-%d? It was due yesterday and the tracking page still says "+
			"'label created'. I need it before Friday for my daughter's birthday, so please tell me if it will arrive in time.", 1000+i))
	}
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	c := rest.New(base, token)
	settled := map[string]string{chkSubFailed: `"status":"succeeded"`, chkChaos: `"status":"succeeded"`}
	opsRuns, chatRuns = sessionRuns(t, ctx, c, chkOpsSess, 2), sessionRuns(t, ctx, c, chkChatSess, 18)
	for _, id := range append(slices.Clone(opsRuns), chatRuns...) {
		settled[id] = `"status":"succeeded"`
	}
	for id, want := range settled {
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			b, err := c.Get(ctx, rest.RunPath(id), nil)
			if err == nil && bytes.Contains(b, []byte(want)) && !bytes.Contains(b, []byte(`"settling":true`)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %s never read %s: %.400s %v", id, want, b, err)
			}
		}
	}
	say("seeded sub.failed, agentic.chaos, a denied thread turn and a nine-turn session (wefttest scripts through the otel pipeline)")
	return opsRuns, chatRuns
}

// sessionRuns is the ids of a session's runs that called a model, oldest
// first, once there are n: one run per step.
func sessionRuns(t *testing.T, ctx context.Context, c *rest.Client, session string, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var page struct {
			Runs []struct {
				ID    string `json:"id"`
				Steps int    `json:"steps"`
			} `json:"runs"`
		}
		b, err := c.Get(ctx, "/v1/runs", url.Values{"session": {session}, "limit": {"100"}, "chains": {"0"}})
		if err == nil {
			err = json.Unmarshal(b, &page)
		}
		var ids []string
		for _, r := range page.Runs {
			if r.Steps > 0 {
				ids = append(ids, r.ID)
			}
		}
		if len(ids) == n {
			slices.Reverse(ids)
			return ids
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s lists %d runs, want %d: %.400s %v", session, len(ids), n, b, err)
		}
	}
}
