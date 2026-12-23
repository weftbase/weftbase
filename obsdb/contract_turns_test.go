package obsdb_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/observe/local"
)

// captured is what a real pipeline exports while run drives it.
func captured(t *testing.T, run func(ctx context.Context, p *otel.Pipeline)) obsdb.Batch {
	t.Helper()
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	c := &otlpCapture{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	ctx := context.Background()
	p, err := local.Start(ctx, otel.NoGlobal(), otel.NoEnv(), otel.Service("app"), otel.OTLP(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	run(ctx, p)
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	tr, lg := c.merged()
	return obsdb.Batch{Spans: obsdb.FromOTLPTraces(tr), Records: obsdb.FromOTLPLogs(lg)}
}

// TestForkRepeatsStepIDs: a fork made while a Subagent call waits keeps
// the call's step id. Approved in both sessions, the call runs twice
// under one id: each session has its own, by trace, and the origin's run
// that asked for it never shows the fork's. The child run's id is made
// of the call's, so weft 0.28.0 gives two runs one id too, and a store,
// whose runs are their ids, holds them as one row: one of the sessions
// lacks the child. When weft tells them apart this test fails: hold both
// sessions' usage to their child then.
func TestForkRepeatsStepIDs(t *testing.T) {
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		child := pipelineAgent(p, "researcher", wefttest.Script(
			wefttest.Say("Monday.").WithUsage(core.Usage{InputTokens: 100, OutputTokens: 7}),
			wefttest.Say("Monday.").WithUsage(core.Usage{InputTokens: 100, OutputTokens: 7})), core.Instructions("You research orders."))
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
			wefttest.ToolCalls(wefttest.Call{Name: "research", ID: "q1", Args: `{"prompt":"When did A-1002 ship?"}`}),
			wefttest.Say("On Monday."), wefttest.Say("On Monday.")),
			core.Instructions("You are a support agent."), core.Subagent("research", "Research an order.", child, core.RequireApproval())))
		h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
		s := h.Start("", "s_origin", def)
		h.Send(s, "When did A-1002 ship?")
		h.Idle()
		f, err := s.Fork(ctx, h.leaf(t, s), thread.IdempotencyKey("fork"))
		h.Must(err)
		h.Idle()
		for _, one := range []*thread.Session{s, f} {
			h.Must(h.Decide(one, "q1").Approve(ctx))
			h.Idle()
		}
	})
	ids := map[string]map[string]bool{}
	for _, s := range b.Spans {
		if s.Attrs["gen_ai.agent.name"] == "researcher" {
			id, _ := s.Attrs["weft.run.id"].(string)
			if ids[id] == nil {
				ids[id] = map[string]bool{}
			}
			ids[id][s.TraceID] = true
		}
	}
	if len(ids) != 1 {
		t.Fatalf("the two children's run ids = %v; want weft 0.28.0's one", ids)
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for seed := range uint64(2) {
			db, _ := open(t)
			write(t, db, shuffled(b, seed)...)
			ctx := context.Background()
			page, err := db.Sessions(ctx, obsdb.SessionQuery{})
			if err != nil || len(page.Sessions) != 2 {
				t.Fatalf("Sessions = %+v, %v; want the origin and its fork", page.Sessions, err)
			}
			for _, row := range page.Sessions {
				runs, calls := 2, 1 // the origin's: the step that asked, and the answer
				if row.ID != "s_origin" {
					runs, calls = 1, 0 // the fork's: the answer
				}
				if row.Turns != 1 || row.Runs != runs || row.Status != obsdb.TurnSucceeded {
					t.Errorf("seed %d: %+v; want one turn of %d runs, succeeded", seed, row, runs)
				}
				turns, err := db.Turns(ctx, obsdb.TurnQuery{Session: row.Key()})
				if err != nil {
					t.Fatal(err)
				}
				first := turns.Turns[0].Runs[0]
				spans, err := db.RunSpans(ctx, first.ID)
				if err != nil {
					t.Fatal(err)
				}
				got := 0
				for _, s := range spans {
					if s.TraceID != first.TraceID {
						t.Errorf("seed %d: run %s holds a span of another trace: %+v", seed, first.ID, s)
					}
					if s.Attrs["gen_ai.operation.name"] == "execute_tool" {
						got++
					}
				}
				if got != calls {
					t.Errorf("seed %d: run %s holds %d calls, want %d", seed, first.ID, got, calls)
				}
			}
		}
	})
}

// TestSessionTotals: what a session and its turns cost, added up by hand
// from the fixtures' scripts, where a model call costs 10 in and 5 out
// unless it says otherwise.
func TestSessionTotals(t *testing.T) {
	use := func(in, out int64) core.Usage { return core.Usage{InputTokens: in, OutputTokens: out} }
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, c := range []struct {
			name, session    string
			turns, runs      int
			usage, delegated core.Usage
			byTurn           []core.Usage
		}{
			// Three steps, and the Subagent's 100 and 7; the Generate's
			// 1000 and 70 is on its own run alone.
			{"session_nested", "s_nested", 1, 3, use(3*10+100, 3*5+7), use(0, 0), []core.Usage{use(130, 22)}},
			// Two steps; the helper's own session cost 300 and 30.
			{"helper_child", "s_lead", 1, 2, use(2*10, 2*5), use(300, 30), []core.Usage{use(20, 10)}},
			// Two turns, the first two runs, three model calls in all.
			{"ledger_turn", "ses_ledger", 2, 3, use(3*10, 3*5), use(0, 0), []core.Usage{use(20, 10), use(10, 5)}},
			// Seven turns, turn 1 in two steps, turn 3 dropped before any.
			{"thread_busy", "s_busy", 7, 7, use(7*10, 7*5), use(0, 0),
				[]core.Usage{use(20, 10), use(10, 5), use(0, 0), use(10, 5), use(10, 5), use(10, 5), use(10, 5)}},
		} {
			db, _ := open(t)
			write(t, db, readCase(t, filepath.Join(contractDir, c.name)))
			key := obsdb.SessionKey{ID: c.session}
			row, err := db.Session(context.Background(), key)
			if err != nil {
				t.Fatal(err)
			}
			if row.Turns != c.turns || row.Runs != c.runs || row.Usage != c.usage || row.DelegatedUsage != c.delegated {
				t.Errorf("%s: %d turns, %d runs, %+v, delegated %+v; want %d, %d, %+v, %+v",
					c.name, row.Turns, row.Runs, row.Usage, row.DelegatedUsage, c.turns, c.runs, c.usage, c.delegated)
			}
			page, err := db.Turns(context.Background(), obsdb.TurnQuery{Session: key})
			if err != nil {
				t.Fatal(err)
			}
			var got []core.Usage
			for _, tn := range page.Turns {
				got = append(got, tn.Usage)
			}
			if !slices.Equal(got, c.byTurn) {
				t.Errorf("%s: turns cost %+v, want %+v", c.name, got, c.byTurn)
			}
		}
	})
}

// TestDeleteStep: deleting one step of a turn takes the calls it asked
// for, though they ran after it, and what they started. The tables are
// as if none of it had been written.
func TestDeleteStep(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		b := withApp(readCase(t, filepath.Join(contractDir, "session_nested")))
		run := fmt.Sprintf("a11%029x", 1)
		var call, gone = "", map[string]bool{run: true}
		for _, s := range b.Spans {
			if s.Name == "execute_tool research" {
				call, _ = s.Attrs["weft.run.id"].(string)
			}
		}
		gone[call], gone[call+"/0/q1"] = true, true
		spans := map[string]bool{}
		for _, s := range b.Spans {
			if id, _ := s.Attrs["weft.run.id"].(string); gone[id] {
				spans[s.SpanID] = true
			}
		}
		if call == "" || len(spans) != 5 {
			t.Fatalf("the step's spans = %v (call %q); want its two, its call's and the child's two", spans, call)
		}
		for _, s := range b.Spans { // the app's, under the call
			if spans[s.ParentSpanID] {
				spans[s.SpanID] = true
			}
		}
		rest := only(b, func(s obsdb.Span) bool {
			return !spans[s.SpanID] && !spans[s.ParentSpanID] || s.ParentSpanID == "" && !spans[s.SpanID]
		},
			func(r obsdb.Record) bool {
				id, _ := r.Attrs["weft.run.id"].(string)
				return !gone[id] && !spans[r.SpanID]
			})
		db, read := open(t)
		write(t, db, b)
		if err := db.DeleteRun(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Run(context.Background(), run); !errors.Is(err, obsdb.ErrNotFound) {
			t.Errorf("Run(%s) after its delete = %v, want not found", run, err)
		}
		alone, readAlone := open(t)
		write(t, alone, rest)
		same(t, "step deleted", read(), readAlone())
	})
}

// TestCallProblems: what went wrong in a call a session ran is counted
// on the run that asked for it, wherever that run is read.
func TestCallProblems(t *testing.T) {
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
			wefttest.ToolCalls(callOrder("lookup", "l1")), wefttest.Say("It is down.")), core.Instructions("You are a support agent."),
			core.Tool("lookup", "Look an order up.", func(context.Context, lookupIn) (string, error) { return "", errors.New("timed out") })))
		h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
		h.Ask(h.Start("", "s_err", def), "where is A-1002?")
	})
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, _ := open(t)
		write(t, db, b)
		ctx := context.Background()
		page, err := db.Turns(ctx, obsdb.TurnQuery{Session: obsdb.SessionKey{ID: "s_err"}})
		if err != nil || len(page.Turns) != 1 || len(page.Turns[0].Runs) != 2 {
			t.Fatalf("Turns = %+v, %v; want one of two runs", page, err)
		}
		list, err := db.Runs(ctx, obsdb.RunQuery{})
		if err != nil || len(list.Runs) != 2 {
			t.Fatalf("Runs = %+v, %v", list, err)
		}
		for _, r := range slices.Concat(page.Turns[0].Runs, list.Runs) {
			want := int64(0)
			if r.StoppedBy == "calls_returned" {
				want = 1
			}
			if r.Problems.ToolErrors != want {
				t.Errorf("run %s (%s): %d tool errors, want %d", r.ID, r.StoppedBy, r.Problems.ToolErrors, want)
			}
		}
	})
}
