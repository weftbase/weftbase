package v1

import (
	"fmt"
	"testing"

	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// A conversation's runs page carries each session turn's marks (U16,
// UX-B-30: the Console's ⌗ and ↳ chips): the session compaction
// markers filed under it and the sessions its calls delegated — read
// only on a page narrowed by public_id or session, absent elsewhere.
func TestRunsTurnMarks(t *testing.T) {
	type row struct {
		ID                 string `json:"id"`
		SessionCompactions int    `json:"session_compactions"`
		DelegatedSessions  int    `json:"delegated_sessions"`
	}
	read := func(t testing.TB, fixture, path string) map[string]row {
		t.Helper()
		srv := New(Open(t.TempDir() + "/marks.db"))
		t.Cleanup(func() { _ = srv.Close() })
		h := srv.Handler()
		ingestFile(t, h, "/weftbase/otlp/v1/traces", "../../../obsdb/testdata/contract/"+fixture+"/traces.json")
		ingestFile(t, h, "/weftbase/otlp/v1/logs", "../../../obsdb/testdata/contract/"+fixture+"/logs.json")
		_, _, body := get(t, h, "/weftbase"+path)
		var page struct {
			Runs []row `json:"runs"`
		}
		decode(t, body, &page)
		out := map[string]row{}
		for _, r := range page.Runs {
			out[r.ID] = r
		}
		return out
	}
	run := func(n int) string { return fmt.Sprintf("a11%029x", n) }
	// thread_compaction: the marker is filed under turn 2, whose newest
	// run is the fourth.
	obsdbtest.Pending(t, "S2b", func(t testing.TB) {
		got := read(t, "thread_compaction", "/v1/runs?session=s_compact")
		if got[run(4)].SessionCompactions != 1 || got[run(3)].SessionCompactions != 0 || got[run(2)].SessionCompactions != 0 {
			t.Errorf("thread_compaction marks = %+v; want one compaction after turn 2", got)
		}
	})
	if un := read(t, "thread_compaction", "/v1/runs"); len(un) == 0 || un[run(4)].SessionCompactions != 0 {
		t.Errorf("an unnarrowed page carries marks, or nothing: %+v", un)
	}
	// helper_child: the lead's turn delegated one session, from the step
	// its first run made.
	obsdbtest.Pending(t, "S2b", func(t testing.TB) {
		if got := read(t, "helper_child", "/v1/runs?session=s_lead"); got[run(1)].DelegatedSessions != 1 || got[run(2)].DelegatedSessions != 0 {
			t.Errorf("helper_child marks = %+v; want one delegated session on the lead's first run", got)
		}
	})
}
