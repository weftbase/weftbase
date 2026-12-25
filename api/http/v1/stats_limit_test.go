package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// TestStatsLimitBeforeTheStatistics: a request whose time is up while the
// agents are read, before any statistics, is told the same.
func TestStatsLimitBeforeTheStatistics(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	f := ledgerOver(t, slowStats{db})
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for _, serve := range []http.HandlerFunc{f.srv.serveTools, func(w http.ResponseWriter, r *http.Request) { f.srv.serveAgent(w, r, "refunds") }} {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/tools", nil))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"code":"stats_too_slow"`) {
			t.Errorf("%d %s, want 503 stats_too_slow", w.Code, w.Body)
		}
	}
}

// heldStats is a store whose statistics each go on until freed.
type heldStats struct {
	slowStats
	free chan struct{}
	mu   sync.Mutex
	now  int
	most int
}

func (h *heldStats) Stats(ctx context.Context, q obsdb.StatsQuery) (obsdb.StatsPage, error) {
	h.mu.Lock()
	h.now++
	h.most = max(h.most, h.now)
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.now--
		h.mu.Unlock()
	}()
	select {
	case <-h.free:
		return obsdb.StatsPage{By: q.By, Since: q.Since, Until: q.Until, Buckets: 1}, nil
	case <-ctx.Done():
		return obsdb.StatsPage{}, ctx.Err()
	}
}

// TestTwoStatisticsAtOnce: of the reads of statistics two run at once and
// the others wait, on every route; the time of one that waits runs too, and
// one whose client left no longer waits.
func TestTwoStatisticsAtOnce(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	held := &heldStats{slowStats: slowStats{db}}
	f := ledgerOver(t, held)
	paths := []string{"/v1/stats?by=agent", "/v1/stats?by=tool", "/v1/agents?include=summary", "/v1/tools"}
	synctest.Test(t, func(t *testing.T) {
		held.free = make(chan struct{})
		f.srv.statsReads = make(chan struct{}, cap(f.srv.statsReads)) // the bubble's own
		ask := func(ctx context.Context, path string) chan int {
			done := make(chan int, 1)
			go func() {
				w := httptest.NewRecorder()
				f.h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
				done <- w.Code
			}()
			return done
		}
		var asked []chan int
		for _, p := range paths {
			asked = append(asked, ask(t.Context(), p))
		}
		synctest.Wait()
		if held.now != 2 {
			t.Fatalf("%d reads of statistics at once, want 2", held.now)
		}
		if code := <-ask(t.Context(), "/v1/agents"); code != http.StatusOK { // reads none
			t.Errorf("the agents without their statistics = %d", code)
		}
		gone, leave := context.WithCancel(t.Context())
		left := ask(gone, paths[0])
		synctest.Wait()
		leave()
		synctest.Wait()
		select {
		case <-left:
		default:
			t.Error("a client that left is still waited for")
		}
		close(held.free)
		for i, done := range asked {
			if code := <-done; code != http.StatusOK {
				t.Errorf("%s = %d once there is room", paths[i], code)
			}
		}
		if held.most != 2 {
			t.Errorf("%d reads of statistics at once, want 2", held.most)
		}

		held.free = make(chan struct{})
		began := time.Now()
		asked = asked[:0]
		for _, p := range paths {
			asked = append(asked, ask(t.Context(), p))
		}
		for i, done := range asked {
			if code := <-done; code != http.StatusServiceUnavailable {
				t.Errorf("%s = %d when its time is up", paths[i], code)
			}
		}
		if took := time.Since(began); took != f.srv.statsLimit {
			t.Errorf("answered after %v, want %v with the wait", took, f.srv.statsLimit)
		}
	})
}
