package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// The sessions list's states (U16; UX-B-15, UX-B-16, UX-B-28): a row
// carries what its newest turn waits for (pending), its outcome strip
// and its failed / ended counts, and /v1/sessions filters by awaiting, failed, compacted, lineage and
// since — a
// malformed value a 400 naming the parameter.
func TestSessionStatesAndFilters(t *testing.T) {
	const serverTok = "srv-token"
	db, err := sqlite.Open(t.TempDir() + "/states.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedRun(t, db, "s_park-t1", "pub_p", "s_park", `{"type":"run_finish","run_id":"s_park-t1","usage":{"input_tokens":1,"output_tokens":1},"steps":1,"tool_approvals":[{"call":{"id":"c1"}}]}`, nil)
	seedRun(t, db, "s_plain-t1", "pub_q", "s_plain", "", nil)
	srv := New(DB(db))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	type row struct {
		ID       string   `json:"id"`
		Status   string   `json:"status"`
		Pending  int      `json:"pending"`
		Outcomes []string `json:"outcomes"`
	}
	list := func(path string) []row {
		t.Helper()
		code, out := b4Do(t, http.MethodGet, ts.URL+path, serverTok, "")
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, code, out)
		}
		var page struct {
			Sessions []row `json:"sessions"`
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatal(err)
		}
		return page.Sessions
	}
	byID := map[string]row{}
	for _, r := range list("/v1/sessions") {
		byID[r.ID] = r
	}
	// The row's status is the newest turn's outcome — ?status='s rule,
	// so a parked newest turn reads parked, never succeeded, and
	// ?status=succeeded (below) leaves it out (P9-pre-web-fix2 11).
	if p := byID["s_park"]; p.Status != "waiting" || p.Pending != 1 || !slices.Equal(p.Outcomes, []string{"waiting"}) {
		t.Errorf("s_park = %+v; want waiting, pending 1, outcomes [waiting]", p)
	}
	if p := byID["s_plain"]; p.Status != "succeeded" {
		t.Errorf("s_plain status = %q; want succeeded", p.Status)
	}
	if p := byID["s_plain"]; p.Pending != 0 || !slices.Equal(p.Outcomes, []string{"succeeded"}) {
		t.Errorf("s_plain = %+v; want no pending, outcomes [succeeded]", p)
	}
	if got := list("/v1/sessions?awaiting=1"); len(got) != 1 || got[0].ID != "s_park" {
		t.Errorf("awaiting=1 = %+v; want s_park alone", got)
	}
	if got := list("/v1/sessions?failed=true"); len(got) != 0 {
		t.Errorf("failed=true = %+v; want none", got)
	}
	// status= is the newest turn's outcome, the session page's word: a
	// parked newest turn is not succeeded (P9-pre-web-fix).
	if got := list("/v1/sessions?status=succeeded"); len(got) != 1 || got[0].ID != "s_plain" {
		t.Errorf("status=succeeded = %+v; want s_plain alone", got)
	}
	if got := list("/v1/sessions?status=failed"); len(got) != 0 {
		t.Errorf("status=failed = %+v; want none", got)
	}
	if got := list("/v1/sessions?compacted=1"); len(got) != 0 {
		t.Errorf("compacted=1 = %+v; want none", got)
	}
	if got := list("/v1/sessions?lineage=fork"); len(got) != 0 {
		t.Errorf("lineage=fork = %+v; want none", got)
	}
	for _, q := range []string{"awaiting=maybe", "failed=2", "compacted=x", "status=parked", "status=nope", "lineage=cousin", "since=yesterday"} {
		if code, out := b4Do(t, http.MethodGet, ts.URL+"/v1/sessions?"+q, serverTok, ""); code != http.StatusBadRequest {
			t.Errorf("?%s = %d %s; want 400", q, code, out)
		}
	}
	// The session document carries the same facts.
	code, out := b4Do(t, http.MethodGet, ts.URL+"/v1/sessions/s_park", serverTok, "")
	var doc row
	if code != http.StatusOK || json.Unmarshal([]byte(out), &doc) != nil || doc.Pending != 1 {
		t.Errorf("GET /v1/sessions/s_park = %d %s; want pending 1", code, out)
	}
}

// TestSessionRowStatus: a session row's status is its newest turn's,
// the word SessionQuery.Status filters by, and display_status the word a
// list draws for it.
func TestSessionRowStatus(t *testing.T) {
	for st, display := range map[obsdb.TurnStatus]string{
		obsdb.TurnSucceeded: "succeeded", obsdb.TurnFailed: "failed", obsdb.TurnRunning: "running",
		obsdb.TurnInterrupted: "interrupted", obsdb.TurnCancelled: "cancelled", obsdb.TurnWaiting: "waiting",
		obsdb.TurnEnded: "cancelled", obsdb.TurnDropped: "cancelled", obsdb.TurnUnknown: "interrupted",
	} {
		if r := sessRow(obsdb.SessionRow{Status: st}); r.Status != string(st) || r.DisplayStatus != display {
			t.Errorf("%s: status %q, display %q, want display %q", st, r.Status, r.DisplayStatus, display)
		}
	}
}
