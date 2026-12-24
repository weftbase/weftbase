package sqlite

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestStatsGrowWithTheRuns: statistics over one turn, and over one run's
// subagents under a tag, take time by their runs, not by their square.
// SQLite tells no row count, so two sizes are timed: four times the runs
// may take eight times as long, where every run read with every other
// takes sixteen.
func TestStatsGrowWithTheRuns(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("a comparison of times")
	}
	db, err := Open(filepath.Join(t.TempDir(), "growth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	sizes := []int{500, 2000}
	start := time.Now()
	for _, n := range sizes {
		obsdbtest.Steps{Session: fmt.Sprint("s_", n), Turns: 1, Runs: n, Steps: 1, Inputs: 1}.Write(t, db)
		root, trace := fmt.Sprintf("%016x", n), fmt.Sprintf("%032x", n)
		var b obsdb.Batch
		span := func(run, agent string, i int, attrs map[string]any) {
			attrs["gen_ai.agent.name"], attrs["weft.run.id"], attrs["test.size"] = agent, run, fmt.Sprint(n)
			if i%2 == 1 {
				delete(attrs, "test.size") // out of scope
			}
			b.Spans = append(b.Spans, obsdb.Span{TraceID: trace, SpanID: fmt.Sprintf("%016x", i+1), Name: "invoke_agent " + agent, Start: start, End: start, Attrs: attrs})
		}
		span(root, "parent", 0, map[string]any{})
		for i := range n {
			span(fmt.Sprintf("%s/0/c%d", root, i), "helper", i+1, map[string]any{"weft.parent.run.id": root, "weft.parent.call.id": fmt.Sprint("c", i)})
		}
		if err := db.Write(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		by   obsdb.StatsBy
		of   func(n int) obsdb.RunQuery
	}{
		{"a turn by agent", obsdb.StatsByAgent, func(n int) obsdb.RunQuery { return obsdb.RunQuery{Session: obsdb.SessionKey{ID: fmt.Sprint("s_", n)}} }},
		{"a turn by tool", obsdb.StatsByTool, func(n int) obsdb.RunQuery { return obsdb.RunQuery{Session: obsdb.SessionKey{ID: fmt.Sprint("s_", n)}} }},
		{"tagged subagents", obsdb.StatsByAgent, func(n int) obsdb.RunQuery { return obsdb.RunQuery{Meta: map[string]string{"test.size": fmt.Sprint(n)}} }},
	} {
		var took []time.Duration
		for _, n := range sizes {
			best := time.Duration(1 << 62)
			for range 3 {
				at := time.Now()
				page, err := db.(obsdb.Aggregator).Stats(t.Context(), obsdb.StatsQuery{By: c.by, Since: start.Add(-24 * time.Hour), Until: at, RunQuery: c.of(n)})
				if best = min(best, time.Since(at)); err != nil {
					t.Fatal(err)
				}
				if len(page.Groups) != 1 {
					t.Fatalf("%s of %d = %+v", c.name, n, page.Groups)
				}
			}
			took = append(took, best)
		}
		t.Logf("%s: %v for %v runs", c.name, took, sizes)
		if took[1] > 8*took[0] {
			t.Errorf("%s: %v for %v runs: the time grows with the square of the runs", c.name, took, sizes)
		}
	}
}

// TestOpenWaitsReadWhatIsOpen: finding what waits for a person takes no
// longer for the approvals that were decided.
func TestOpenWaitsReadWhatIsOpen(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("a comparison of times")
	}
	var took []time.Duration
	for _, n := range []int{500, 8000} {
		db, err := Open(filepath.Join(t.TempDir(), "decided.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		obsdbtest.WriteDecided(t, db, n)
		best := time.Duration(1 << 62)
		for range 5 {
			began := time.Now()
			page, err := db.OpenWaits(t.Context(), obsdb.OpenWaitQuery{Limit: 100})
			if err != nil || len(page.Waits) != 1 {
				t.Fatalf("%d waits, %v; want 1", len(page.Waits), err)
			}
			best = min(best, time.Since(began))
		}
		took = append(took, best)
	}
	if took[1] > 4*took[0] {
		t.Errorf("one open approval among 500 decided took %v, among 8000 %v", took[0], took[1])
	}
	t.Log(took)
}
