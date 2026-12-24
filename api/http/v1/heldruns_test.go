package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// admit queues a run of a session the trace store holds turn turns of.
func (f *ledgerFixture) admit(t testing.TB, session, prompt string, turn int) string {
	t.Helper()
	run, err := f.ledger.Admit(context.Background(), f.s, events.System,
		sessions.AdmitRequest{Agent: "support", SessionID: session, TraceTurn: turn, Input: wire.Input{Prompt: prompt}, Metadata: map[string]string{"team": "refunds"}})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// traceTurn writes the start of a session's run, at at.
func (f *ledgerFixture) traceTurn(t *testing.T, id, session string, turn int64, at time.Time) (key string) {
	t.Helper()
	key = obsdb.TurnTrace(obsdb.SessionKey{ID: session}, "t:"+id)
	if err := f.traces.Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{{Time: at, EventName: "weft.event", TraceID: key,
		SpanID: "0102030405060708", Severity: 9, Body: `{"type":"run_start","id":"` + id + `"}`, Service: "support",
		Attrs: map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": "run_start", "weft.event.pos": int64(0),
			"gen_ai.agent.name": "support", "weft.session.id": session, "weft.turn": turn},
		Resource: map[string]any{"service.name": "support"}}}}); err != nil {
		t.Fatal(err)
	}
	return key
}

// ok is get of a route that must answer 200.
func (f *ledgerFixture) ok(t *testing.T, path string) map[string]any {
	t.Helper()
	code, doc := f.get(t, path)
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, code, doc)
	}
	return doc
}

func rowsOf(doc map[string]any, key string) (out []map[string]any) {
	list, _ := doc[key].([]any)
	for _, v := range list {
		out = append(out, v.(map[string]any))
	}
	return out
}

const lost = "worker_lost: the worker stopped answering"

// A run lost inside a tool: its trace stops at its start and says
// nothing of an end. What became of it is the ledger's: the error and
// when, on the turn, the conversation, the run and its chain.
func TestLostRunEndsWhereTheLedgerSays(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s1", "refund", 0)
	id := f.run(t, wire.Ack{Status: wire.StatusFailed, Error: lost})
	started := time.Now().Add(-time.Minute)
	key := f.traceTurn(t, id, "s1", 1, started)
	lr, err := f.ledger.Get(context.Background(), f.s, id)
	if err != nil {
		t.Fatal(err)
	}
	end := lr.FinishedAt.UTC().Format(time.RFC3339Nano)

	turn := f.ok(t, "/v1/sessions/s1/turns/"+key)["turn"].(map[string]any)
	if turn["status"] != "failed" || turn["finished"] != end || turn["err"] != lost || turn["error_type"] != "worker_lost" {
		t.Errorf("the turn = %v at %v, err %v (%v); want failed at %s: %s", turn["status"], turn["finished"], turn["err"], turn["error_type"], end, lost)
	}
	if run := f.ok(t, "/v1/runs/"+id); run["status"] != "failed" || run["finished"] != end || run["err"] != lost || run["error_type"] != "worker_lost" {
		t.Errorf("the run = %v at %v, err %v (%v); want failed at %s: %s", run["status"], run["finished"], run["err"], run["error_type"], end, lost)
	}
	conv := rowsOf(f.ok(t, "/v1/sessions/s1/conversation"), "turns")
	if want := float64(lr.FinishedAt.Sub(started).Milliseconds()); len(conv) != 1 || conv[0]["duration_ms"] != want {
		t.Errorf("the conversation = %v; want one turn of %v ms", conv, want)
	}
}

// A run nothing is stored of was lost all the same: its row and its
// turn's say so. One that failed by itself was not lost.
func TestLostRunNothingIsStoredOf(t *testing.T) {
	f := newLedgerFixture(t)
	for session, c := range map[string]struct{ err, typ string }{"s_lost": {lost, "worker_lost"}, "s_failed": {"no such agent", ""}} {
		f.admit(t, session, "refund", 0)
		id := f.run(t, wire.Ack{Status: wire.StatusFailed, Error: c.err})
		row := rowsOf(f.ok(t, "/v1/sessions/"+session+"/turns"), "turns")[0]
		if typ, _ := row["error_type"].(string); row["err"] != c.err || typ != c.typ {
			t.Errorf("%s: the turn has err %v, error_type %v; want %q, %q", session, row["err"], row["error_type"], c.err, c.typ)
		}
		run := f.ok(t, "/v1/runs/"+id)
		if typ, _ := run["error_type"].(string); run["err"] != c.err || typ != c.typ {
			t.Errorf("%s: the run has err %v, error_type %v; want %q, %q", session, run["err"], run["error_type"], c.err, c.typ)
		}
	}
}

// A session says whether Weftbase ran it, and in which app it first ran.
func TestWhereASessionRuns(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s_here", "refund", 0)
	f.traceTurn(t, f.run(t, wire.Ack{Status: wire.StatusSucceeded}), "s_here", 1, time.Now().Add(-time.Minute))
	f.traceTurn(t, "run_apps", "s_app", 1, time.Now().Add(-time.Minute))
	f.admit(t, "s_queued", "refund", 0) // no worker has it: no app is known
	want := map[string]string{"s_here": "true support", "s_app": "false support", "s_queued": "true <nil>"}
	for _, row := range append(rowsOf(f.ok(t, "/v1/sessions"), "sessions"), f.ok(t, "/v1/sessions/s_here"), f.ok(t, "/v1/sessions/s_app")) {
		id := row["session_id"].(string)
		if got := fmt.Sprint(row["here"], " ", row["service"]); got != want[id] {
			t.Errorf("%s: here, service = %s; want %s", id, got, want[id])
		}
	}
}

// The step a lost run stopped in reads unknown, and says why nothing more
// is recorded, whatever the trace still takes the run for.
func TestLostRunsLastStep(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s1", "refund", 0)
	id := f.run(t, wire.Ack{Status: wire.StatusFailed, Error: lost})
	at := time.Now().Add(-time.Second)
	key := f.traceTurn(t, id, "s1", 1, at)
	var recs []obsdb.Record
	for i, e := range []struct {
		step string
		body string
	}{
		{"step_start", `{"type":"step_start","run_id":"` + id + `","index":0}`},
		{"tool_start", `{"type":"tool_start","run_id":"` + id + `","seq":1,"call_id":"c1","name":"refund","args":{}}`},
	} {
		recs = append(recs, obsdb.Record{Time: at, EventName: "weft.event", TraceID: key, SpanID: "0102030405060708", Severity: 9, Body: e.body, Service: "support",
			Attrs: map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": e.step, "weft.event.pos": int64(i + 1), "weft.step.index": int64(0),
				"weft.session.id": "s1", "weft.turn": int64(1)}, Resource: map[string]any{"service.name": "support"}})
	}
	if err := f.traces.Write(context.Background(), obsdb.Batch{Records: recs}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/sessions/s1/turns/" + key + "/steps", "/v1/runs/" + id + "/steps"} {
		steps := rowsOf(f.ok(t, path), "steps")
		if len(steps) != 1 {
			t.Fatalf("GET %s: %v; want one step", path, steps)
		}
		if st := steps[0]; st["status"] != "unknown" || st["error_type"] != "worker_lost" || st["error"] != lost {
			t.Errorf("GET %s: the step is %v, %v: %v; want unknown, worker_lost: %s", path, st["status"], st["error_type"], st["error"], lost)
		}
		if calls := rowsOf(steps[0], "calls"); len(calls) != 1 || calls[0]["status"] != "unknown" {
			t.Errorf("GET %s: its calls are %v; want one, unknown", path, calls)
		}
	}
}

// TestLostRunsFailureAndUsage: the failure of a run lost with its worker is
// one issue wherever issues are counted or listed, and its usage is what
// the step that ended used, said to be a part. One nothing is stored of
// has the same issue.
func TestLostRunsFailureAndUsage(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s1", "refund", 0)
	id := f.run(t, wire.Ack{Status: wire.StatusFailed, Error: lost})
	at := time.Now().Add(-time.Second)
	key := f.traceTurn(t, id, "s1", 1, at)
	var recs []obsdb.Record
	for i, e := range []struct {
		step int64
		kind string
		body string
	}{
		{0, "step_start", `{"type":"step_start","run_id":"` + id + `","index":0}`},
		{0, "step_finish", `{"type":"step_finish","run_id":"` + id + `","index":0,"reason":"tool_calls","usage":{"input_tokens":30,"output_tokens":4}}`},
		{1, "step_start", `{"type":"step_start","run_id":"` + id + `","index":1}`},
	} {
		recs = append(recs, obsdb.Record{Time: at, EventName: "weft.event", TraceID: key, SpanID: "0102030405060708", Severity: 9, Body: e.body, Service: "support",
			Attrs: map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": e.kind, "weft.event.pos": int64(i + 1), "weft.step.index": e.step,
				"gen_ai.response.model": "scripted", "weft.session.id": "s1", "weft.turn": int64(1)}, Resource: map[string]any{"service.name": "support"}})
	}
	if err := f.traces.Write(context.Background(), obsdb.Batch{Records: recs}); err != nil {
		t.Fatal(err)
	}
	f.admit(t, "s2", "refund", 0)
	unseen := f.run(t, wire.Ack{Status: wire.StatusFailed, Error: lost})

	run := f.ok(t, "/v1/runs/"+id)
	turn := rowsOf(f.ok(t, "/v1/sessions/s1/turns"), "turns")[0]
	for what, doc := range map[string]map[string]any{"run": run, "turn": turn, "session": f.ok(t, "/v1/sessions/s1")} {
		if u, _ := doc["usage"].(map[string]any); u["input_tokens"] != 30.0 || u["output_tokens"] != 4.0 {
			t.Errorf("the %s's usage = %v, want 30 and 4", what, u)
		}
	}
	if run["usage_partial"] != true || turn["cost_usd"] != nil || turn["cost_known"] != false {
		t.Errorf("the run's usage_partial is %v, the turn's cost %v (known: %v); want a part, and unknown", run["usage_partial"], turn["cost_usd"], turn["cost_known"])
	}

	last := func(path string) map[string]any {
		steps := rowsOf(f.ok(t, path), "steps")
		return steps[len(steps)-1]
	}
	for what, doc := range map[string]map[string]any{
		"run": run, "turn": turn,
		"listed run":         rowsOf(f.ok(t, "/v1/runs"), "runs")[0],
		"session's turn":     f.ok(t, "/v1/sessions/s1/turns/"+key)["turn"].(map[string]any),
		"conversation":       rowsOf(f.ok(t, "/v1/sessions/s1/conversation"), "turns")[0],
		"family's node":      rowsOf(f.ok(t, "/v1/sessions/s1/family"), "nodes")[0],
		"turn's step":        last("/v1/sessions/s1/turns/" + key + "/steps"),
		"run's step":         last("/v1/runs/" + id + "/steps"),
		"unseen run":         f.ok(t, "/v1/runs/"+unseen),
		"unseen run's turn":  rowsOf(f.ok(t, "/v1/sessions/s2/turns"), "turns")[0],
		"unseen run's nodes": rowsOf(f.ok(t, "/v1/sessions/s2/family"), "nodes")[0],
	} {
		if doc["issues"] != 1.0 {
			t.Errorf("the %s has %v issues, want 1", what, doc["issues"])
		}
	}
	for path, of := range map[string]string{"/v1/runs/" + id: id, "/v1/sessions/s1": id, "/v1/runs/" + unseen: unseen, "/v1/sessions/s2": unseen} {
		doc := f.ok(t, path+"/issues")
		rows := rowsOf(doc, "issues")
		if doc["total"] != 1.0 || len(rows) != 1 || rows[0]["kind"] != "run_failed" || rows[0]["run_id"] != of || rows[0]["text"] != lost {
			t.Errorf("GET %s/issues = %v; want the run's failure", path, doc)
		}
	}
}

// A run cancelled while it waited: the time a person had it is not the
// turn's own.
func TestRunCancelledWhileItWaits(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s1", "refund", 0)
	id := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
		Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
	started := time.Now().Add(-time.Minute)
	key := f.traceTurn(t, id, "s1", 1, started)
	time.Sleep(20 * time.Millisecond)
	if _, err := f.ledger.Cancel(context.Background(), f.s, events.System, id, ""); err != nil {
		t.Fatal(err)
	}
	lr, err := f.ledger.Get(context.Background(), f.s, id)
	if err != nil {
		t.Fatal(err)
	}
	waited := lr.FinishedAt.Sub(*lr.ParkedAt).Milliseconds()
	own := lr.FinishedAt.Sub(started).Milliseconds() - waited
	turn := f.ok(t, "/v1/sessions/s1/turns/"+key)["turn"].(map[string]any)
	if turn["status"] != "cancelled" || turn["waited_ms"] != float64(waited) || turn["duration_ms"] != float64(own) || waited < 20 {
		t.Errorf("the turn = %v, waited %v ms, own time %v ms; want cancelled, %d, %d", turn["status"], turn["waited_ms"], turn["duration_ms"], waited, own)
	}
}

// The ledger's word per turn is taken before anything is read off the
// turns: the status, the strip, the counts, the filters and the total
// say the same.
func TestSessionFiltersTakeTheLedgersWord(t *testing.T) {
	f := newLedgerFixture(t)
	at := time.Now().Add(-time.Hour) // a trace this old reads interrupted
	for _, c := range []struct {
		session string
		ack     wire.Ack
	}{
		{"s_failed", wire.Ack{Status: wire.StatusFailed, Error: lost}},
		{"s_cancelled", wire.Ack{Status: wire.StatusCanceled, Cause: "weftbase.cancel"}},
		{"s_done", wire.Ack{Status: wire.StatusSucceeded}},
	} {
		f.admit(t, c.session, "hi", 0)
		f.traceTurn(t, f.run(t, c.ack), c.session, 1, at)
	}
	f.traceTurn(t, "run_apps", "s_apps", 1, at) // no run of the ledger's
	for q, want := range map[string]string{
		"status=failed": "s_failed", "failed=1": "s_failed", "status=cancelled": "s_cancelled", "cancelled=1": "s_cancelled",
		"status=succeeded": "s_done", "status=interrupted": "s_apps", "status=running": "", "status=queued": "",
	} {
		doc := f.ok(t, "/v1/sessions?"+q)
		rows := rowsOf(doc, "sessions")
		got := ""
		if len(rows) == 1 {
			got = rows[0]["session_id"].(string)
		}
		if got != want || doc["total"] != float64(len(rows)) || len(rows) > 1 {
			t.Errorf("?%s = %d of %v, %v; want %q", q, len(rows), doc["total"], rows, want)
		}
	}
	row := f.ok(t, "/v1/sessions/s_failed")
	if out, _ := row["outcomes"].([]any); row["status"] != "failed" || row["failed_turns"] != 1.0 || len(out) != 1 || out[0] != "failed" {
		t.Errorf("s_failed = %v, failed_turns %v, outcomes %v", row["status"], row["failed_turns"], row["outcomes"])
	}
}

// A run nothing is stored of yet is a turn with no runs, in a new
// session and in an old one, on every view, and stays one when it is
// cancelled there. When its trace arrives it is the same turn: once, and
// still found by the id it had.
func TestQueuedRunIsATurn(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.traceTurn(t, "run_old", "s_old", 1, time.Now().Add(-time.Hour))
	for _, session := range []string{"s_new", "s_old"} {
		t.Run(session, func(t *testing.T) {
			before := 0
			if session == "s_old" {
				before = 1
			}
			id := f.admit(t, session, "where is my order?", before)
			check := func(status string) {
				t.Helper()
				if row := f.ok(t, "/v1/sessions/"+session); row["status"] != status || row["turns"] != float64(before+1) || row["agent"] != "support" {
					t.Errorf("session = %v, %v turns, agent %v", row["status"], row["turns"], row["agent"])
				}
				for _, view := range []string{"turns", "timeline", "conversation"} {
					turns := rowsOf(f.ok(t, "/v1/sessions/"+session+"/"+view), "turns")
					if len(turns) != before+1 {
						t.Errorf("%s has %d turns, want %d", view, len(turns), before+1)
						continue
					}
					last := turns[before]
					if runs, _ := last["runs"].([]any); last["key"] != id || last["status"] != status || len(runs) != 0 ||
						last["turn"] != float64(before+1) || last["prompt_preview"] != "where is my order?" || last["agent_version"] == nil ||
						(last["finished"] != nil) != (status == "cancelled") {
						t.Errorf("%s: the turn = %v", view, last)
					}
				}
				if turn := f.ok(t, "/v1/sessions/"+session+"/turns/"+id)["turn"].(map[string]any); turn["status"] != status {
					t.Errorf("the turn by its id = %v", turn)
				}
				doc := f.ok(t, "/v1/sessions?agent=support&tag.team=refunds&status="+status)
				if rows := rowsOf(doc, "sessions"); len(rows) != 1 || rows[0]["session_id"] != session || doc["total"] != 1.0 {
					t.Errorf("the filtered list = %v", doc)
				}
			}
			check("queued")
			if _, err := f.ledger.Cancel(ctx, f.s, events.System, id, ""); err != nil {
				t.Fatal(err)
			}
			check("cancelled")

			key := f.traceTurn(t, id, session, int64(before+1), time.Now())
			turns := rowsOf(f.ok(t, "/v1/sessions/"+session+"/turns"), "turns")
			if len(turns) != before+1 || turns[before]["key"] != key || turns[before]["status"] != "cancelled" {
				t.Errorf("once its trace is here, the turns = %v; want the one turn %s, cancelled", turns, key)
			}
			if turn := f.ok(t, "/v1/sessions/"+session+"/turns/"+id)["turn"].(map[string]any); turn["key"] != key {
				t.Errorf("the turn by the id it had = %v, want %s", turn["key"], key)
			}
			if _, _, _, err := f.ledger.Delete(ctx, f.s, events.System, []string{id}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Under a retention, a ledger run that was over before the horizon is
// one whose trace was swept: it does not come back as an empty turn.
func TestSweptTurnStaysGone(t *testing.T) {
	f := newLedgerFixture(t)
	f.admit(t, "s1", "hi", 0)
	f.run(t, wire.Ack{Status: wire.StatusSucceeded})
	srv := New(DB(f.traces), Ledger(f.ledger), Retain(24*time.Hour))
	f.h = srv.Handler()
	if doc := f.ok(t, "/v1/sessions"); doc["total"] != 1.0 {
		t.Errorf("sessions = %v, want the one the ledger holds", doc)
	}
	srv.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	if doc := f.ok(t, "/v1/sessions"); doc["total"] != 0.0 {
		t.Errorf("sessions past the horizon = %v, want none", doc)
	}
	if code, _ := f.get(t, "/v1/sessions/s1"); code != http.StatusNotFound {
		t.Errorf("the session past the horizon: %d, want 404", code)
	}
}

// A call the ledger holds says when nobody can decide it any more, on
// every answer that shows the wait; one that never expires says no time,
// and names nothing as missing.
func TestLedgerWaitSaysWhenItExpires(t *testing.T) {
	for _, expiry := range []time.Duration{time.Hour, 0} {
		f := newLedgerFixture(t, sessions.WithPolicy(sessions.Policy{ApprovalExpiry: expiry}))
		f.admit(t, "s1", "refund", 0)
		id := f.run(t, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
			Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{"order":1}`)}}})
		key := f.traceTurn(t, id, "s1", 1, time.Now().Add(-time.Minute))
		lr, err := f.ledger.Get(context.Background(), f.s, id)
		if err != nil {
			t.Fatal(err)
		}
		var want any
		if expiry > 0 {
			want = lr.ParkedAt.Add(expiry).UTC().Format(time.RFC3339Nano)
		}
		approval := rowsOf(f.ok(t, "/v1/approvals"), "approvals")[0]
		run := f.ok(t, "/v1/runs/"+id)
		turn := f.ok(t, "/v1/sessions/s1/turns/"+key)["turn"].(map[string]any)
		conv := rowsOf(f.ok(t, "/v1/sessions/s1/conversation"), "turns")[0]
		held := rowsOf(turn, "waits")[0]
		for where, got := range map[string]any{
			"/v1/approvals":      approval["expires_at"],
			"/v1/approvals/{id}": f.ok(t, "/v1/approvals/"+approval["id"].(string))["expires_at"],
			"the run's approval": rowsOf(run, "approvals")[0]["expires_at"],
			"the turn's call":    held["expires_at"],
			"the turn":           turn["waiting"].(map[string]any)["expires"],
			"the conversation":   rowsOf(conv, "waits")[0]["expires_at"],
			"the session":        f.ok(t, "/v1/sessions/s1")["waiting"].(map[string]any)["expires"],
			"a row of the runs":  rowsOf(rowsOf(rowsOf(f.ok(t, "/v1/runs"), "runs")[0]["chain"].(map[string]any), "waits")[0], "approvals")[0]["expires_at"],
		} {
			if got != want {
				t.Errorf("expiry %v: %s says %v, want %v", expiry, where, got, want)
			}
		}
		if missing, _ := held["not_recorded"].([]any); slices.Contains(missing, any("expires_at")) {
			t.Errorf("expiry %v: the call's expiry reads not recorded", expiry)
		}
	}
}

// TestCancelKeepsItsReason: the reason a person gave stays the run's, its
// turn's and its last step's once the trace says "context canceled".
func TestCancelKeepsItsReason(t *testing.T) {
	const reason = "cancelled from the Console"
	f := newLedgerFixture(t)
	ctx := context.Background()
	cancelled := func(session, reason string) (id, turn string) {
		f.admit(t, session, "refund", 0)
		id = f.runWith(t, wire.Ack{Status: wire.StatusCanceled, Cause: wire.CauseUser}, func(id string) {
			if _, err := f.ledger.Cancel(ctx, f.s, events.System, id, reason); err != nil {
				t.Fatal(err)
			}
		})
		return id, f.traceTurn(t, id, session, 1, time.Now().Add(-time.Minute))
	}
	is := func(session, id, turn, want string) {
		t.Helper()
		run := f.ok(t, "/v1/runs/"+id)
		if run["status"] != "cancelled" || run["err"] != want {
			t.Errorf("the run = %v: %v, want cancelled: %s", run["status"], run["err"], want)
		}
		for path, list := range map[string]string{"/v1/runs?limit=5": "runs", "/v1/sessions/" + session + "/turns": "turns"} {
			for _, row := range rowsOf(f.ok(t, path), list) {
				if (row["id"] == nil || row["id"] == id) && row["err"] != want {
					t.Errorf("GET %s: err %v, want %s", path, row["err"], want)
				}
			}
		}
		for _, at := range []string{"/v1/runs/" + id, "/v1/sessions/" + session + "/turns/" + turn} {
			steps := rowsOf(f.ok(t, at+"/steps"), "steps")
			if len(steps) == 0 {
				continue // no step is stored yet
			}
			if last := steps[len(steps)-1]; last["status"] != "error" || last["error"] != want {
				t.Errorf("the last step at %s = %v: %v, want %s", at, last["status"], last["error"], want)
			}
		}
	}
	// The end of the trace: the model call and the run were cut off.
	ends := func(session, id, turn string) {
		at := time.Now().Add(-30 * time.Second)
		span := func(sid, parent, name, op, message string, more map[string]any) obsdb.Span {
			attrs := map[string]any{"gen_ai.operation.name": op, "weft.record.v": int64(2), "weft.run.id": id, "gen_ai.agent.name": "support",
				"weft.session.id": session, "weft.turn": int64(1), "error.type": "context.Canceled"}
			for k, v := range more {
				attrs[k] = v
			}
			return obsdb.Span{TraceID: turn, SpanID: sid, ParentSpanID: parent, Name: name, StatusCode: 2, StatusMessage: message, Start: at, End: at.Add(time.Second), Attrs: attrs, Resource: map[string]any{}}
		}
		if err := f.traces.Write(ctx, obsdb.Batch{Spans: []obsdb.Span{
			span("00000000000000cc", "00000000000000aa", "chat m", "chat", "context canceled", map[string]any{"weft.step.index": int64(0)}),
			span("00000000000000aa", "", "invoke_agent support", "invoke_agent", "weft: run failed at step 0: context canceled",
				map[string]any{"weft.run.steps": int64(0), "weft.run.stopped_by": "canceled", "weft.cancel.cause": "user"}),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	id, turn := cancelled("s1", reason)
	is("s1", id, turn, reason)
	ends("s1", id, turn)
	is("s1", id, turn, reason)

	// Nobody gave a reason: what the trace says is all there is.
	id, turn = cancelled("s2", "")
	ends("s2", id, turn)
	if run := f.ok(t, "/v1/runs/"+id); run["err"] != "weft: run failed at step 0: context canceled" {
		t.Errorf("without a reason: err %v", run["err"])
	}
	if steps := rowsOf(f.ok(t, "/v1/runs/"+id+"/steps"), "steps"); len(steps) != 1 || steps[0]["error"] != "context canceled" {
		t.Errorf("without a reason: %v", steps)
	}
}
