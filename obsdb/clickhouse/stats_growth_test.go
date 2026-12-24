package clickhouse_test

import (
	"os"
	"sync"
	"sync/atomic"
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

// TestOpenWaitsReadWhatIsOpen: the approvals that were decided stay in the
// database: none of their records is read out of it.
func TestOpenWaitsReadWhatIsOpen(t *testing.T) {
	if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
		t.Skip("WEFT_CLICKHOUSE_DSN not set")
	}
	db, _ := openFresh(t)
	obsdbtest.WriteDecided(t, db, 1000)
	rows := uint64(0)
	ctx := ch.Context(t.Context(), ch.WithProfileInfo(func(p *ch.ProfileInfo) { atomic.AddUint64(&rows, p.Rows) }))
	page, err := db.OpenWaits(ctx, obsdb.OpenWaitQuery{Limit: 100})
	if err != nil || len(page.Waits) != 1 {
		t.Fatalf("%d waits, %v; want 1", len(page.Waits), err)
	}
	if n := atomic.LoadUint64(&rows); n == 0 || n > 100 {
		t.Errorf("read %d rows for one open approval of 1001", n)
	}
}
