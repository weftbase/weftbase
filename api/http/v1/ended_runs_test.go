package v1

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// traced stores the trace of a run that ended a second after at, as
// stopped says; from is the run it resumes.
func (c *clocked) traced(t *testing.T, id, from, session, stopped string, at time.Time) {
	t.Helper()
	n := fmt.Sprintf("%032x", rand.Uint64())
	attrs := map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.record.v": int64(2), "weft.run.id": id, "gen_ai.agent.name": "support",
		"weft.run.stopped_by": stopped, "weft.run.stop_reason": stopped}
	if stopped == "pending" {
		attrs["weft.run.pending"] = int64(1)
	}
	if from != "" {
		attrs["weft.resumed_from"] = from
	}
	if session != "" {
		attrs["gen_ai.conversation.id"] = session
	}
	if err := c.traces.Write(t.Context(), obsdb.Batch{Spans: []obsdb.Span{{TraceID: n, SpanID: n[16:], Name: "invoke_agent support",
		Start: at, End: at.Add(time.Second), Attrs: attrs, Resource: map[string]any{}}}}); err != nil {
		t.Fatal(err)
	}
}

// parked is a run that waits for a person since at, traced.
func (c *clocked) parked(t *testing.T, session string, at time.Time) string {
	t.Helper()
	id := c.wasRun(t, session, at, at.Add(time.Second), ackParked)
	c.traced(t, id, "", session, "pending", at)
	return id
}

// decided decides the run's one approval; its resume's id.
func (c *clocked) decided(t *testing.T, id, decision string) string {
	t.Helper()
	page, err := c.ledger.Approvals(t.Context(), c.s, sessions.ApprovalQuery{RunID: id})
	if err != nil || len(page.Approvals) != 1 {
		t.Fatalf("approvals of %s: %v, %v", id, page.Approvals, err)
	}
	a := page.Approvals[0]
	if a, err = c.ledger.Decide(t.Context(), c.s, events.System, a.ID, decision, "", "", a.ArgsSHA256); err != nil {
		t.Fatal(err)
	}
	return a.ResumedBy
}

// TestRetentionTakesWhatWaitsNoMore: the trace of a run canceled while it
// waited stops at the wait, as that of a run whose resume left none; the
// ledger knows both are over. One that still waits stays.
func TestRetentionTakesWhatWaitsNoMore(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		c := newClocked(t, db)
		old := time.Now().Add(-60 * 24 * time.Hour)
		over := map[string]bool{}
		for _, session := range []string{"", "s-canceled"} {
			id := c.parked(t, session, old)
			over[id] = true
			c.now = old.Add(time.Hour)
			if _, err := c.ledger.Cancel(t.Context(), c.s, events.System, id, "no"); err != nil {
				t.Fatal(err)
			}
		}
		lost := c.parked(t, "", old)
		over[lost] = true
		c.decided(t, lost, "approve")
		_, end := c.begin(t, old.Add(time.Hour))
		end(old.Add(2*time.Hour), ackLost)
		for _, session := range []string{"", "s-waits"} {
			over[c.parked(t, session, old)] = false
		}
		if _, err := db.Sweep(t.Context(), time.Now().Add(-30*24*time.Hour), c.ledger.Over); err != nil {
			t.Fatal(err)
		}
		for id, gone := range over {
			if _, err := db.Run(t.Context(), id); (err != nil) != gone {
				t.Errorf("run %s: %v, want deleted %v", id, err, gone)
			}
		}
	})
}

// TestRunsByHowTheyEnded: a run that was resumed is found by how its last
// run ended, and not by how it stopped to wait.
func TestRunsByHowTheyEnded(t *testing.T) {
	c := newClocked(t, newLedgerFixture(t).traces.DB)
	at := time.Now().Add(-time.Hour)
	id := c.parked(t, "", at)
	c.now = at.Add(time.Minute)
	next := c.decided(t, id, "approve")
	_, end := c.begin(t, at.Add(time.Minute))
	end(at.Add(2*time.Minute), ackOK)
	c.traced(t, next, id, "", "final_answer", at.Add(time.Minute))
	for stopped, want := range map[string]int{"final_answer": 1, "pending": 0} {
		rows := rowsOf(c.ok(t, "/v1/runs?stopped_by="+stopped), "runs")
		if len(rows) != want || want == 1 && rows[0]["id"] != id {
			t.Errorf("stopped_by=%s lists %v, want %d", stopped, rows, want)
		}
	}
}

// TestDeletedRunIsGoneEverywhere: no page of a run and no statistic tells
// of one that retention deleted.
func TestDeletedRunIsGoneEverywhere(t *testing.T) {
	c := newClocked(t, newLedgerFixture(t).traces.DB)
	old := time.Now().Add(-60 * 24 * time.Hour)
	id := c.parked(t, "", old)
	c.now = old.Add(time.Hour)
	next := c.decided(t, id, "deny")
	_, end := c.begin(t, old.Add(time.Hour))
	end(old.Add(2*time.Hour), ackOK)
	c.traced(t, next, id, "", "final_answer", old.Add(time.Hour))
	pages := []string{"", "/spans?tree=1&chain=1", "/issues", "/steps", "/family"}
	denied := func() any {
		doc := c.ok(t, "/v1/stats?by=total&since="+url.QueryEscape(old.Add(-time.Hour).UTC().Format(time.RFC3339)))
		return doc["total"].(map[string]any)["approvals_denied"]
	}
	for _, page := range pages {
		if code, doc := c.get(t, "/v1/runs/"+id+page); code != http.StatusOK {
			t.Errorf("before: %q answers %d %v", page, code, doc)
		}
	}
	if n := denied(); n != 1.0 {
		t.Errorf("before: %v denied", n)
	}
	if _, err := c.traces.Sweep(t.Context(), time.Now().Add(-30*24*time.Hour), c.ledger.Over); err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		if code, doc := c.get(t, "/v1/runs/"+id+page); code != http.StatusNotFound {
			t.Errorf("after: %q answers %d %v", page, code, doc)
		}
	}
	if n := denied(); n != 0.0 {
		t.Errorf("after: %v denied", n)
	}
}

// stuckWriter is a client that does not take its answer.
type stuckWriter struct {
	*httptest.ResponseRecorder
	writing, let chan struct{}
}

func (w stuckWriter) Write(b []byte) (int, error) {
	w.writing <- struct{}{}
	<-w.let
	return len(b), nil
}

// TestSlowClientHoldsUpNoStatistics: a place among the reads of statistics
// is free again while its answer is on its way.
func TestSlowClientHoldsUpNoStatistics(t *testing.T) {
	s := &Server{statsLimit: 5 * time.Second, statsReads: make(chan struct{}, 1)}
	h := s.timed(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, r, http.StatusOK, "x") })
	slow := stuckWriter{httptest.NewRecorder(), make(chan struct{}, 1), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h(slow, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	}()
	<-slow.writing
	next := httptest.NewRecorder()
	s.statsLimit = 100 * time.Millisecond
	h(next, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	if next.Code != http.StatusOK {
		t.Errorf("the next read answers %d %s", next.Code, next.Body)
	}
	close(slow.let)
	<-done
	if len(s.statsReads) != 0 {
		t.Errorf("%d places still taken", len(s.statsReads))
	}
}
