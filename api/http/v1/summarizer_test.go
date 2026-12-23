package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// TestTimelineSummarizerCost (U15.1, UX-B-13): the session timeline
// prices thread's summarizer calls — never in a turn's usage — each
// mark's at its summarizer_model's rates when recorded, else at its
// turn's model's — an estimate, said so; the session's figure is each
// marker model's part at its own rates (the newest turn's, an estimate,
// for the part whose markers named none); an unpriced part makes the
// figure not known, its reason and model kept.
func TestTimelineSummarizerCost(t *testing.T) {
	s := New(DB(fixtureDB(t)))
	t.Cleanup(func() { _ = s.Close() })
	turn := func(key, model string) obsdb.Turn {
		return obsdb.Turn{Key: key, Runs: []obsdb.RunRow{{ID: key, Provider: "openai", Model: model}}}
	}
	mark := func(turn string, fields map[string]any) sessionEntry {
		return sessionEntry{Kind: "compaction", TurnKey: &turn, Fields: fields}
	}
	read := func(turns []obsdb.Turn, marks ...sessionEntry) []timelineTurn {
		doc := timelineDoc{Turns: make([]timelineTurn, len(turns)), Marks: marks}
		s.countMarks(&doc, turns)
		return doc.Turns
	}
	usage := map[string]any{"input_tokens": float64(1_000_000), "output_tokens": float64(0)}
	in := func(n int64) core.Usage { return core.Usage{InputTokens: n} }
	turns := []obsdb.Turn{turn("t1", "gpt-4o-mini"), turn("t2", "gpt-4o")}
	got := read(turns,
		// t1's at its own recorded summarizer model (gpt-4o-mini: $0.15 / 1M in).
		mark("t1", map[string]any{"summarizer_usage": usage,
			"summarizer_model": map[string]any{"provider": "openai", "name": "gpt-4o-mini"}}),
		// t2's names no model: the turn's (gpt-4o: $2.50 / 1M in).
		mark("t2", map[string]any{"summarizer_usage": usage}),
		// A mark without a summarizer call is no part of it.
		mark("t2", map[string]any{"replaced": float64(3)}))
	if got[0].Marks != 1 || got[1].Marks != 2 || got[0].Summarizer == nil || got[1].Summarizer == nil {
		t.Fatalf("turns = %+v", got)
	}
	if f := got[0].Summarizer; *f.CostUSD != 0.15 || f.CostBadge != "" {
		t.Errorf("t1's summarizer = %+v, want 0.15 (its recorded model), no badge", f)
	}
	// The turn's model is a stand-in: the figure is known, an estimate,
	// and says why (U15.1-fix).
	if f := got[1].Summarizer; *f.CostUSD != 2.5 || !f.CostKnown || f.CostBadge != costEstimate || f.CostReason != estimateReason {
		t.Errorf("t2's summarizer = %+v, want 2.5 (the turn's model), a known estimate", f)
	}
	gpt4o := core.ModelInfo{Provider: "openai", Name: "gpt-4o"}
	// The whole: 1M at gpt-4o-mini and 2M no marker names a model for.
	f := s.summarizerFigure([]obsdb.ModelUsage{{Provider: "openai", Model: "gpt-4o-mini", Usage: in(1_000_000)}, {Usage: in(2_000_000)}}, gpt4o)
	if f == nil || f.Usage.InputTokens != 3_000_000 || *f.CostUSD != 0.15+5 || f.CostBadge != costEstimate || f.CostReason != estimateReason {
		t.Errorf("session summarizer = %+v, want 5.15, an estimate (a part at a stand-in model)", f)
	}
	// Two models: each part at its own rates, exact.
	f = s.summarizerFigure([]obsdb.ModelUsage{{Provider: "openai", Model: "gpt-4o", Usage: in(2_000_000)},
		{Provider: "openai", Model: "gpt-4o-mini", Usage: in(2_000_000)}}, gpt4o)
	if f == nil || f.Usage.InputTokens != 4_000_000 || *f.CostUSD != 5+0.3 || f.CostBadge != "" {
		t.Errorf("session summarizer per marker model = %+v, want 5.30 exact", f)
	}
	// An unpriced summarizer model: the turn's and the session's figure
	// are not known, the model named.
	got = read(turns[:1], mark("t1", map[string]any{"summarizer_usage": usage,
		"summarizer_model": map[string]any{"provider": "acme", "name": "x"}}))
	for _, f := range []*summarizerCost{got[0].Summarizer,
		s.summarizerFigure([]obsdb.ModelUsage{{Provider: "acme", Model: "x", Usage: in(1_000_000)}}, gpt4o)} {
		if f == nil || f.CostKnown || f.CostUSD != nil || f.CostBadge != costUnpriced || len(f.UnpricedModels) != 1 || f.UnpricedModels[0] != "acme/x" {
			t.Errorf("unpriced figure = %+v", f)
		}
	}
	// Nothing summarized: no figure at all.
	if got, f := read(turns[:1]), s.summarizerFigure(nil, gpt4o); f != nil || got[0].Summarizer != nil {
		t.Errorf("no summarizer call, figures = %+v, %+v", f, got[0].Summarizer)
	}
}

// TestRunDocSummarizer (U15.1-fix, UX-B-13): a session turn's run
// document carries what the summarizer calls filed under it cost — the
// timeline's turn figure, from the session events filed under that run
// alone — and a turn that summarized nothing carries none.
func TestRunDocSummarizer(t *testing.T) {
	h := Handler(DB(timelineDB(t)))
	read := func(id string) runPage {
		t.Helper()
		code, _, body := get(t, h, "/weftbase/v1/runs/"+esc(id))
		if code != http.StatusOK {
			t.Fatalf("run %s: %d %s", id, code, body)
		}
		var p runPage
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	f := read("s_acme-t4").Summarizer
	if f == nil || f.Usage.InputTokens != 1800 || f.Usage.OutputTokens != 60 || f.CostUSD == nil || *f.CostUSD != 0.000306 || f.CostBadge != "" {
		t.Errorf("t4's summarizer = %+v, want 1800/60 at gpt-4o-mini, $0.000306 exact", f)
	}
	if f := read("s_acme-t1").Summarizer; f != nil {
		t.Errorf("t1's summarizer = %+v, want none", f)
	}
}

// TestSummarizerPricedAtTheMarkersModel (P9-pre-go-fix): a session one of
// whose turns another public id shares (a colliding run) prices its
// summarizer at the marker's model's rates, not as one unattributed part.
func TestSummarizerPricedAtTheMarkersModel(t *testing.T) {
	db := timelineDB(t)
	at := fixtureT0.Add(45 * time.Second)
	foreign := obsdb.Record{Time: at, EventName: "weft.event", Severity: 9, Service: "svc", Body: `{"type":"run_start","id":"s_acme-t9"}`,
		Attrs: map[string]any{"weft.record": "event", "weft.event.type": "run_start", "weft.event.pos": int64(0), "weft.run.id": "s_acme-t9",
			"weft.session.id": "s_acme", "weft.session.public_id": "pub_else", "weft.turn": int64(9)}}
	marker := obsdb.Record{Time: at, EventName: "weft.compaction", Severity: 9, Service: "svc",
		Body: `{"scope":"session","hash":"ab","reason":"manual","summarizer_model":{"provider":"openai","name":"gpt-4o"},"summarizer_usage":{"input_tokens":1000000,"output_tokens":0}}`,
		Attrs: map[string]any{"weft.record": obsdb.RecordCompaction, "weft.run.id": "t:04", "weft.content": "none",
			"weft.compaction.scope": "session", "weft.compaction.hash": "ab", "weft.session.id": "s_acme", "weft.session.public_id": "pub_acme"}}
	if err := db.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{foreign, marker}}); err != nil {
		t.Fatal(err)
	}
	h := Handler(DB(db))
	figure := func(bearer string) string {
		t.Helper()
		code, _, body := getWith(t, h, "/weftbase/v1/sessions/s_acme/timeline", bearer, "")
		if code != http.StatusOK {
			t.Fatalf("timeline: %d %s", code, body)
		}
		var v struct {
			Summarizer json.RawMessage `json:"summarizer"`
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		return string(v.Summarizer)
	}
	dev := figure("srv")
	if dev == "" {
		t.Fatal("summarizer figure: none")
	}
	var f summarizerCost
	if err := json.Unmarshal([]byte(dev), &f); err != nil {
		t.Fatal(err)
	}
	// The marker's part at gpt-4o's own rates: known, no stand-in estimate.
	if f.CostUSD == nil || !f.CostKnown || f.CostBadge != "" || f.Usage.InputTokens < 1_000_000 {
		t.Errorf("figure = %s, want the marker's 1M priced at gpt-4o, known, no estimate badge", dev)
	}
}
