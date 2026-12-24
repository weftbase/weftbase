package clickhouse_test

import (
	"os"
	"sync"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestStatsGrowWithTheRuns: the joins of statistics over one turn make
// rows by its runs, not by their square.
func TestStatsGrowWithTheRuns(t *testing.T) {
	if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
		t.Skip("WEFT_CLICKHOUSE_DSN not set")
	}
	db, _ := openFresh(t)
	const runs = 2000
	obsdbtest.Steps{Session: "s_growth", Turns: 1, Runs: runs, Steps: 1, Inputs: 1}.Write(t, db)
	for _, by := range []obsdb.StatsBy{obsdb.StatsByAgent, obsdb.StatsByTool} {
		var mu sync.Mutex
		var joined int64
		ctx := ch.Context(t.Context(), ch.WithProfileEvents(func(es []ch.ProfileEvent) {
			mu.Lock()
			defer mu.Unlock()
			for _, e := range es {
				if e.Name == "JoinResultRowCount" {
					joined += e.Value
				}
			}
		}))
		now := time.Now()
		page, err := db.(obsdb.Aggregator).Stats(ctx, obsdb.StatsQuery{By: by, Since: now.Add(-time.Hour), Until: now, RunQuery: obsdb.RunQuery{ParentRunID: "*"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Groups) != 1 || page.Groups[0].Runs < runs-1 {
			t.Fatalf("by %s = %+v", by, page.Groups)
		}
		mu.Lock()
		if joined == 0 || joined > 50*runs {
			t.Errorf("by=%s over %d runs joined %d rows, want some and at most %d", by, runs, joined, 50*runs)
		}
		mu.Unlock()
	}
}
