package v1

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// runCompactionT is a run document's compactions[] row as a client
// decodes it (api.go's runCompaction).
type runCompactionT struct {
	Scope        string `json:"scope"`
	Index        *int64 `json:"index"`
	Step         *int   `json:"step"`
	FromSeq      *int64 `json:"from_seq"`
	ToSeq        *int64 `json:"to_seq"`
	Hash         string `json:"hash"`
	Replaced     int    `json:"replaced"`
	Entries      int    `json:"entries"`
	TokensBefore int64  `json:"tokens_before"`
	TokensAfter  int64  `json:"tokens_after"`
	Reason       string `json:"reason"`
}

// runNorm normalizes a real run's document beside stepNorm: the trace
// id and last_seen a run stamps differently each time.
var runNorm = regexp.MustCompile(`"(last_seen|trace_id)": ?"[^"]*"`)

// TestRunCompactionsView (plan A9.2): the run document of A7's step
// run — whose step 2 has a PrepareStep trim — names the run-scope view
// with its step, index, the replaced range [1, 3) and the counts (2
// messages rewritten into 1), the hash the step route's compaction
// block carries, and no message body. The run's events and transcript
// are pinned beside it: the page's tests draw the marker from these
// three goldens, and "show original" expands transcript seqs 1 and 2.
func TestRunCompactionsView(t *testing.T) {
	ts, _ := requestsServer(t)
	recordStepsRun(t, ts.URL, "r_steps", nil)
	body := fetchJSON(t, ts, "/v1/runs/r_steps", func(b string) bool {
		return strings.Contains(b, `"request_count":6`) && strings.Contains(b, `"id":"r_steps/1/c_sub"`)
	})
	obsdbtest.Pending(t, "S2b", func(t testing.TB) {
		checkRefundWaits(t, ts, "r_steps")
		stepGolden(t, "run-compacted.golden.json", runNorm.ReplaceAllString(body, `"$1":"(norm)"`))
	})
	var doc struct {
		Compactions []runCompactionT `json:"compactions"`
	}
	decode(t, body, &doc)
	var step struct {
		Compaction *struct {
			Index int64  `json:"index"`
			Hash  string `json:"hash"`
		} `json:"compaction"`
	}
	decode(t, fetchJSON(t, ts, "/v1/runs/r_steps/steps/2", nil), &step)
	if len(doc.Compactions) != 1 || step.Compaction == nil {
		t.Fatalf("compactions = %+v (step 2's block %+v), want the one view", doc.Compactions, step.Compaction)
	}
	c := doc.Compactions[0]
	if c.Scope != "run" || c.Step == nil || *c.Step != 2 || c.Index == nil || *c.Index != step.Compaction.Index ||
		c.FromSeq == nil || *c.FromSeq != 1 || c.ToSeq == nil || *c.ToSeq != 3 || c.Replaced != 2 || c.Entries != 1 ||
		c.Hash != step.Compaction.Hash || c.Reason != "" || c.TokensBefore != 0 {
		t.Errorf("view = %+v, want step 2, index %d, [1,3), 2 → 1, hash %s", c, step.Compaction.Index, step.Compaction.Hash)
	}
	if strings.Contains(body, "summary: the order was looked up") {
		t.Errorf("the run document inlines the view's body: %s", body)
	}
	stepGolden(t, "events-compacted.golden.json", fetchJSON(t, ts, "/v1/runs/r_steps/events?limit=1000", nil))
	stepGolden(t, "transcript-compacted.golden.json", fetchJSON(t, ts, "/v1/runs/r_steps/transcript", nil))
}

// TestRunCompactionsSession (plan A9.2): thread's session marker
// through the real pipeline (thread.Memory → otel → OTLP ingest →
// obsdb): two turns, then a manual Compact keeping one recent message.
// The marker is filed under turn 2 — the turn whose context was
// compacted — and that turn's newest run's document names it with scope
// session, reason manual, the counts and the token estimates, no
// index, step or range; turn 1's document names none.
func TestRunCompactionsSession(t *testing.T) {
	ts, _ := requestsServer(t)
	ctx := context.Background()
	p, err := exporter.Start(ctx, exporter.Remote(ts.URL, ""), otel.NoGlobal())
	if err != nil {
		t.Fatal(err)
	}
	model := wefttest.Script(
		wefttest.Say(strings.Repeat("a", 4000)), wefttest.Say(strings.Repeat("b", 4000)), wefttest.Say("summary one"))
	agent := core.New(model, core.Name("support"), core.TracerProvider(p.TracerProvider()), core.LoggerProvider(p.LoggerProvider()))
	def := obsdbtest.Define(t, "support", agent, thread.Compaction(thread.CompactionConfig{KeepRecent: 1}))
	th := obsdbtest.NewThreads(t, []*thread.Definition{def})
	s := th.Start("", "s_compact_001", def)
	th.Ask(s, "q1")
	th.Ask(s, "q2")
	if _, err := th.Worker.Compact(ctx, s.Key()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	th.Idle()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Runs []struct {
			ID   string `json:"id"`
			Turn int    `json:"turn"`
		} `json:"runs"`
	}
	getUntil(t, ts, "/v1/runs?session=s_compact_001", &page, func() bool { return len(page.Runs) == 2 && page.Runs[0].Turn == 2 })
	run, run1 := page.Runs[0].ID, page.Runs[1].ID
	obsdbtest.Pending(t, "S2b", func(t testing.TB) {
		body := fetchJSON(t, ts, "/v1/runs/"+esc(run), nil)
		// The marker's hash is over the compaction entry as thread wrote it,
		// its timestamp included: normalized (its length is checked below).
		norm := regexp.MustCompile(`"hash":"[0-9a-f]{64}"`).ReplaceAllString(runNorm.ReplaceAllString(strings.ReplaceAll(body, run, "(run)"), `"$1":"(norm)"`), `"hash":"(hash)"`)
		stepGolden(t, "run-session-compacted.golden.json", norm)
		var doc struct {
			Compactions []runCompactionT `json:"compactions"`
		}
		decode(t, body, &doc)
		if len(doc.Compactions) != 1 {
			t.Fatalf("compactions of %s = %+v, want the one session marker", run, doc.Compactions)
		}
		c := doc.Compactions[0]
		if c.Scope != "session" || c.Reason != "manual" || c.Index != nil || c.Step != nil || c.FromSeq != nil || c.ToSeq != nil ||
			c.Replaced < 1 || c.Entries < 1 || c.TokensBefore <= c.TokensAfter || c.TokensAfter <= 0 || len(c.Hash) != 64 {
			t.Errorf("session marker = %+v, want scope session, reason manual, counts and tokens before > after, no range", c)
		}
	})
	var first struct {
		Compactions []runCompactionT `json:"compactions"`
	}
	decode(t, fetchJSON(t, ts, "/v1/runs/"+esc(run1), nil), &first)
	if first.Compactions == nil || len(first.Compactions) != 0 {
		t.Errorf("turn 1's compactions = %+v, want [] (none filed under it)", first.Compactions)
	}
}
