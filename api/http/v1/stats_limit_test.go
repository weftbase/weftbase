package v1

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// slowStats is a store whose statistics end only when they are stopped.
type slowStats struct{ obsdb.DB }

func (slowStats) Stats(ctx context.Context, _ obsdb.StatsQuery) (obsdb.StatsPage, error) {
	<-ctx.Done()
	return obsdb.StatsPage{}, ctx.Err()
}

func (slowStats) ErrorCounts(context.Context, obsdb.SearchQuery) ([]obsdb.ErrorCount, bool, error) {
	return nil, false, nil
}

// TestStatsLimit: every route that reads statistics stops them after a
// while, and says what happened and what to narrow.
func TestStatsLimit(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	f := ledgerOver(t, slowStats{db})
	f.srv.statsLimit = 20 * time.Millisecond
	for _, path := range []string{"/v1/stats?by=agent", "/v1/stats?by=tool", "/v1/stats?by=total", "/v1/agents?include=summary", "/v1/tools"} {
		code, _, body := get(t, f.h, "/weftbase"+path)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, `"code":"stats_too_slow"`) || !strings.Contains(body, "since") ||
			strings.Contains(body, "one agent") != strings.HasPrefix(path, "/v1/stats") {
			t.Errorf("%s = %d %s, want 503 stats_too_slow and what to narrow", path, code, body)
		}
	}
}
