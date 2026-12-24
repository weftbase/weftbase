package sessions

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/store/sqlite"
	"github.com/weftbase/weftbase/tenant"
)

// The ledger's runs of a page are found by their ids, their chains and
// their sessions: a read of every run of the project made a list over
// 100,000 sessions take 22 s.
func TestRunsUseTheirIndexes(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	plan := func(sql string, args []any) (out []string) {
		if err := db.Read(ctx, func(tx store.Tx) error {
			rows, err := store.Query(tx, `EXPLAIN QUERY PLAN `+sql, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					return err
				}
				out = append(out, detail)
			}
			return rows.Err()
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	ofSessions := plan(runsOf(tenant.Default(), []string{"s1", "s2"}))
	if got := strings.Join(ofSessions, "; "); !strings.Contains(got, "USING INDEX runs_session") || !strings.Contains(got, "session_id=?") {
		t.Errorf("the plan is %q, want a search of runs_session by session_id", got)
	}
	for _, step := range plan(byID(tenant.Default(), make([]string, 200))) { // of fewer the plan is another
		if (strings.HasPrefix(step, "SEARCH runs") || strings.HasPrefix(step, "SCAN runs")) && !strings.Contains(step, "(id=?)") && !strings.Contains(step, "chain_id=?") {
			t.Errorf("a step of the plan is %q, want a search by id or by chain", step)
		}
	}
}
