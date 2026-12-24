package v1

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/clickhouse"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
)

// clocked is a ledger over db whose clock the test sets.
type clocked struct {
	*ledgerFixture
	now time.Time
}

func newClocked(t *testing.T, db obsdb.DB) *clocked {
	c := &clocked{now: time.Now()}
	c.ledgerFixture = ledgerOver(t, db, sessions.Clock(func() time.Time { return c.now }))
	return c
}

func (c *clocked) admitAt(t *testing.T, at time.Time, session string) string {
	t.Helper()
	c.now = at
	run, err := c.ledger.Admit(context.Background(), c.s, events.System,
		sessions.AdmitRequest{Agent: "support", SessionID: session, Input: wire.Input{Prompt: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// begin has a worker start the next queued run at at; end ends it.
func (c *clocked) begin(t *testing.T, at time.Time) (id string, end func(time.Time, wire.Ack)) {
	t.Helper()
	ctx := context.Background()
	c.now = at
	l, err := c.q.Claim(ctx, queue.ClaimFilter{Owner: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if id, err = sessions.ItemRunID(l.Payload); err != nil {
		t.Fatal(err)
	}
	do := func(f func(tx store.Tx) error) {
		t.Helper()
		if err := c.control.InTx(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	do(func(tx store.Tx) error {
		if _, _, err := c.ledger.Prepare(tx, l.Scope, l.Payload, wire.NewCommandID(), "wk_test"); err != nil {
			return err
		}
		return c.ledger.Started(tx, l.Scope, id)
	})
	return id, func(at time.Time, ack wire.Ack) {
		t.Helper()
		c.now = at
		do(func(tx store.Tx) error {
			if err := c.ledger.Finished(tx, l.Scope, id, ack); err != nil {
				return err
			}
			return c.q.Done(tx, l)
		})
	}
}

// wasRun is a run of session begun and ended by a worker.
func (c *clocked) wasRun(t *testing.T, session string, from, to time.Time, ack wire.Ack) string {
	t.Helper()
	c.admitAt(t, from, session)
	id, end := c.begin(t, from)
	end(to, ack)
	return id
}

var (
	ackOK     = wire.Ack{Status: wire.StatusSucceeded}
	ackLost   = wire.Ack{Status: wire.StatusFailed, Error: lost}
	ackParked = wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}}
)

// shows checks that the list, the search and the statistics have the runs
// of want, by status, and no other.
func (c *clocked) shows(t *testing.T, want map[string]string) {
	t.Helper()
	window := "since=" + url.QueryEscape(time.Now().Add(-200*24*time.Hour).UTC().Format(time.RFC3339))
	count := map[string]int{}
	for _, status := range want {
		count[status]++
	}
	for _, path := range []string{"/v1/runs?limit=100", "/v1/runs?limit=100&" + window} {
		got := map[string]string{}
		for _, r := range rowsOf(c.ok(t, path), "runs") {
			got[r["id"].(string)] = r["status"].(string)
		}
		if !maps.Equal(got, want) {
			t.Errorf("GET %s = %v\nwant %v", path, got, want)
		}
	}
	words := func(b map[string]any) map[string]int {
		out := map[string]int{}
		for _, w := range runStatuses {
			if n := int(b[w].(float64)); n > 0 {
				out[w] = n
			}
		}
		return out
	}
	if got := words(c.ok(t, "/v1/stats?by=total&"+window)["total"].(map[string]any)); !maps.Equal(got, count) {
		t.Errorf("by=total counts %v, want %v", got, count)
	}
	for _, g := range rowsOf(c.ok(t, "/v1/stats?by=agent&"+window), "groups") {
		if got := words(g["outcomes"].(map[string]any)); !maps.Equal(got, count) {
			t.Errorf("by=agent counts %v, want %v", got, count)
		}
	}
}

// TestSweptRunsStayGone: what a sweep deleted does not come back from the
// ledger, on a server that was told of no retention. What is not over, and
// what ended since without a trace, is still there.
func TestSweptRunsStayGone(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		c := newClocked(t, db)
		cutoff := time.Now().Add(-30 * 24 * time.Hour)
		old := cutoff.Add(-24 * time.Hour)

		// Gone: old ones with a trace and without; one the ledger heard the
		// end of just after the cutoff, and one it gave up on days later.
		swept := []string{c.wasRun(t, "s_old", old, old.Add(2*time.Second), ackOK)}
		c.at = old
		c.finish(t, swept[0], "", "", 10)
		swept = append(swept, c.wasRun(t, "", old, old.Add(time.Second), ackLost))
		edge := c.wasRun(t, "s_edge", cutoff.Add(-3*time.Second), cutoff.Add(time.Second), ackOK)
		c.at = cutoff.Add(-3 * time.Second)
		c.finish(t, edge, "", "", 10)
		late := c.wasRun(t, "s_late", cutoff.Add(-time.Minute), cutoff.Add(48*time.Hour), ackLost)
		c.at = cutoff.Add(-time.Minute)
		c.trace(t, late, "")
		swept = append(swept, edge, late)

		// Still there, whatever their age.
		want := map[string]string{}
		c.admitAt(t, old, "")
		running, _ := c.begin(t, old)
		want[running] = "running"
		want[c.wasRun(t, "s_waiting", old, old, ackParked)] = "waiting"
		head := c.wasRun(t, "", old, old, ackParked)
		page, err := c.ledger.Approvals(t.Context(), c.s, sessions.ApprovalQuery{RunID: head})
		if err != nil {
			t.Fatal(err)
		}
		a := page.Approvals[0]
		if _, err := c.ledger.Decide(t.Context(), c.s, events.System, a.ID, "approve", "", "", a.ArgsSHA256); err != nil {
			t.Fatal(err)
		}
		c.begin(t, old) // its resume goes on
		want[head] = "running"
		since := cutoff.Add(24 * time.Hour)
		want[c.wasRun(t, "s_new", since, since, ackLost)] = "failed"
		traced := c.wasRun(t, "", since, since.Add(time.Second), ackOK)
		c.at = since
		c.finish(t, traced, "", "", 10)
		want[traced] = "succeeded"
		want[c.admitAt(t, old, "")] = "queued"

		if _, err := db.Sweep(t.Context(), cutoff, nil); err != nil {
			t.Fatal(err)
		}
		c.shows(t, want)

		got := map[string]bool{}
		for _, s := range rowsOf(c.ok(t, "/v1/sessions"), "sessions") {
			got[s["session_id"].(string)] = true
		}
		if !maps.Equal(got, map[string]bool{"s_waiting": true, "s_new": true}) {
			t.Errorf("the sessions = %v, want s_waiting and s_new", got)
		}
		for _, path := range []string{"/v1/sessions/s_edge", "/v1/sessions/s_late/turns", "/v1/sessions/s_old/export"} {
			if code, doc := c.get(t, path); code != http.StatusNotFound {
				t.Errorf("GET %s: %d %v, want 404", path, code, doc)
			}
		}
		// By its id it reads as a run DELETE removed does; what the ledger
		// has of it can still be deleted.
		for _, id := range swept {
			if code, doc := c.get(t, "/v1/runs/"+id); code != http.StatusNotFound {
				t.Errorf("GET /v1/runs/%s: %d %v, want 404", id, code, doc)
			}
			c.ok(t, "/v1/runs/"+id+"/status")
			rec := httptest.NewRecorder()
			c.h.ServeHTTP(rec, httptest.NewRequest("DELETE", "/v1/runs/"+id, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("DELETE %s: %d %s", id, rec.Code, rec.Body)
			}
		}
		for id := range want {
			c.ok(t, "/v1/runs/"+id)
		}
	})
}

// TestSweptBesideAStoredTurn: a turn the sweep kept, because its session
// waits, keeps what the ledger says of it.
func TestSweptBesideAStoredTurn(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		c := newClocked(t, db)
		cutoff := time.Now().Add(-30 * 24 * time.Hour)
		old := cutoff.Add(-24 * time.Hour)
		first := c.wasRun(t, "s1", old, old.Add(time.Minute), ackLost)
		c.traceTurn(t, first, "s1", 1, old)
		c.wasRun(t, "s1", old.Add(time.Hour), old.Add(time.Hour), ackLost) // nothing is stored of it
		waiting := c.wasRun(t, "s1", old.Add(2*time.Hour), old.Add(2*time.Hour), ackParked)
		at := old.Add(2 * time.Hour)
		n := obsdb.TurnTrace(obsdb.SessionKey{ID: "s1"}, "t:"+waiting)
		if err := db.Write(t.Context(), obsdb.Batch{Spans: []obsdb.Span{{TraceID: n, SpanID: "0102030405060709", Name: "invoke_agent support", Start: at, End: at.Add(time.Second),
			Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.record.v": int64(2), "weft.run.id": waiting, "gen_ai.agent.name": "support",
				"weft.session.id": "s1", "weft.turn": int64(3), "weft.run.pending": int64(1), "weft.run.stop_reason": "pending"}, Resource: map[string]any{}}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Sweep(t.Context(), cutoff, nil); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, turn := range rowsOf(c.ok(t, "/v1/sessions/s1/turns"), "turns") {
			got = append(got, turn["status"].(string))
		}
		if strings.Join(got, " ") != "failed waiting" {
			t.Errorf("the turns = %v, want failed waiting", got)
		}
	})
}

// TestClickHouseDropsRunsByItself: a run past the time to live of
// ClickHouse's own table is not shown from the ledger, with no sweep and no
// retention.
func TestClickHouseDropsRunsByItself(t *testing.T) {
	if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
		t.Skip("WEFT_CLICKHOUSE_DSN not set")
	}
	c := newClocked(t, freshClickHouse(t, clickhouse.TTL(clickhouse.DefaultContentTTL, clickhouse.DefaultMetaTTL)))
	day := func(n int) time.Time { return time.Now().Add(-time.Duration(n) * 24 * time.Hour) }
	c.finishAt(t, c.wasRun(t, "", day(100), day(100), ackOK), day(100))
	// Its approval ended when its row was already going.
	parked := c.wasRun(t, "", day(100), day(100), ackParked)
	c.now = day(70)
	if _, err := c.ledger.Cancel(t.Context(), c.s, events.System, parked, ""); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{c.wasRun(t, "", day(100), day(100), ackParked): "waiting"}
	kept := c.wasRun(t, "", day(80), day(80), ackOK)
	c.finishAt(t, kept, day(80))
	want[kept] = "succeeded"
	want[c.wasRun(t, "", day(80), day(80), ackLost)] = "failed"
	c.shows(t, want)
}

func (c *clocked) finishAt(t *testing.T, id string, at time.Time) {
	t.Helper()
	c.at = at
	c.finish(t, id, "", "", 10)
}

type noHorizon struct{ obsdb.DB }

func (noHorizon) KeptSince(context.Context) (time.Time, error) {
	return time.Time{}, errors.New("trace store down (test)")
}

// TestUnknownHorizonIsAnError: a server that cannot learn how far back the
// trace store goes does not show the deleted runs instead.
func TestUnknownHorizonIsAnError(t *testing.T) {
	f := newLedgerFixture(t)
	id := f.admit(t, "s1", "hi", 0)
	f.run(t, ackOK)
	f.traces.DB = noHorizon{f.traces.DB}
	for _, path := range []string{"/v1/runs", "/v1/sessions", "/v1/runs/" + id} {
		if code, doc := f.get(t, path); code != http.StatusInternalServerError {
			t.Errorf("GET %s: %d %v, want 500", path, code, doc)
		}
	}
}
