package v1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// decisionsServer ingests one contract fixture into a server of its own
// (with a server token, so a scoped token can be minted against it).
func decisionsServer(t testing.TB, fixture string) http.Handler {
	t.Helper()
	srv := New(Open(t.TempDir() + "/dec.db"))
	t.Cleanup(func() { _ = srv.Close() })
	h := srv.Handler()
	for _, k := range []string{"traces", "logs"} {
		ingestFile(t, h, "/weftbase/otlp/v1/"+k, "../../../obsdb/testdata/contract/"+fixture+"/"+k+".json")
	}
	return h
}

// runBlocks reads one run document's decided and resumes blocks.
func runBlocks(t testing.TB, h http.Handler, id, bearer string) (decided, resumes json.RawMessage) {
	t.Helper()
	code, _, body := getWith(t, h, "/weftbase/v1/runs/"+esc(id), bearer, "")
	if code != http.StatusOK {
		t.Fatalf("run %s: %d %s", id, code, body)
	}
	var d struct {
		Decided json.RawMessage `json:"decided"`
		Resumes json.RawMessage `json:"resumes"`
	}
	decode(t, body, &d)
	return d.Decided, d.Resumes
}

// TestRunDecisions pins the run document's decided / resumes blocks
// (U13.2; UX-B-03, UX-H-17, UX-S3-04) of a run that waited and the run
// that resumed it, over the record contract's fixtures: a deny with its
// reason and one without (approval_denied); rw.support-desk's approve +
// resolve with the actor in metadata (resumed). A run that neither waited
// nor resumed one carries neither block. A session's decisions are
// TestSessionDecisions'.
func TestRunDecisions(t *testing.T) {
	const waited, resume = "a1100000000000000000000000000001", "a1100000000000000000000000000002"
	out := map[string]json.RawMessage{}
	den := decisionsServer(t, "approval_denied")
	out["approval_denied_decided"], _ = runBlocks(t, den, waited, "srv")
	obsdbtest.Pending(t, "S1", func(t testing.TB) {
		if s := string(out["approval_denied_decided"]); strings.Count(s, `"outcome":"denied"`) != 2 || !strings.Contains(s, `"reason":"over the limit"`) {
			t.Errorf("approval_denied = %s, want two denied calls and the reason of the first", s)
		}
	})
	res := decisionsServer(t, "resumed")
	out["resumed_decided"], _ = runBlocks(t, res, waited, "srv")
	_, out["resumed_resumes"] = runBlocks(t, res, resume, "srv")
	obsdbtest.Pending(t, "S1", func(t testing.TB) {
		if s := string(out["resumed_decided"]); !strings.Contains(s, `"actor":"op_42"`) || !strings.Contains(s, `"outcome":"resolved"`) {
			t.Errorf("resumed = %s, want the actor and the resolve", s)
		}
	})
	if d, r := runBlocks(t, decisionsServer(t, "plain"), waited, "srv"); d != nil || r != nil {
		t.Errorf("a run that never waited: decided %s, resumes %s", d, r)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	// The second deny gave no reason: "DENIED" alone is not one.
	obsdbtest.Pending(t, "S3", func(t testing.TB) { golden(t, "decisions.golden.json", string(b)) })
}

// TestSessionDecisions: a session has no resume run, so the run whose
// step asked for the call states its decision, from the session's own
// records: who and why, the signing key, a grant, and with content off
// neither who nor why.
func TestSessionDecisions(t *testing.T) {
	run := func(n int) string { return fmt.Sprintf("a11%029x", n) }
	obsdbtest.Pending(t, "S3", func(t testing.TB) {
		for _, c := range []struct {
			fixture string
			run     int
			want    []string
			not     string
		}{
			{"wait_closed", 1, []string{`"outcome":"denied"`, `"who":"agent-7"`, `"reason":"need a photo of the damage"`}, ""},
			{"wait_closed", 3, []string{`"outcome":"approved"`, `"via":"signed"`, `"key_id":"k_alice"`}, ""},
			{"wait_closed", 7, []string{`"outcome":"resolved"`, `"who":"agent-7"`}, ""},
			{"wait_closed_content_off", 1, []string{`"outcome":"denied"`, `"reason_badge":"not_recorded"`}, `"who"`},
			{"thread_grants", 1, []string{`"outcome":"approved"`, `"via":"grant"`, `"grant_id":"g00000000000000000000000000000001"`}, ""},
		} {
			d, _ := runBlocks(t, decisionsServer(t, c.fixture), run(c.run), "srv")
			for _, w := range c.want {
				if !strings.Contains(string(d), w) {
					t.Errorf("%s run %d decided = %s, want %s", c.fixture, c.run, d, w)
				}
			}
			if c.not != "" && strings.Contains(string(d), c.not) {
				t.Errorf("%s run %d decided = %s, want no %s", c.fixture, c.run, d, c.not)
			}
		}
	})
}

// TestDecisionsFromTranscript: a resume recorded before
// weft.resume.calls (U13.1) still states its calls — derived from its
// pre-step results (the step-0 output batch before the model's first
// message): core's "DENIED: no decision", thread's "DENIED: expired: …",
// any other DENIED a deny, else approved; a later tool batch is the
// model's own, never a decision.
func TestDecisionsFromTranscript(t *testing.T) {
	batches := []obsdb.TranscriptBatch{
		{Step: 0, Input: true, Messages: json.RawMessage(`[{"role":"assistant","content":[` +
			`{"type":"tool_call","id":"a","name":"refund"},{"type":"tool_call","id":"b","name":"refund"},` +
			`{"type":"tool_call","id":"c","name":"email"},{"type":"tool_call","id":"d","name":"email"}]}]`)},
		{Step: 0, Messages: json.RawMessage(`[{"role":"tool","content":[` +
			`{"type":"tool_result","call_id":"a","content":"refunded","is_error":false},` +
			`{"type":"tool_result","call_id":"b","content":"DENIED: over the limit","is_error":true},` +
			`{"type":"tool_result","call_id":"c","content":"DENIED: no decision","is_error":true},` +
			`{"type":"tool_result","call_id":"d","content":"DENIED: expired: no decision before 09:00","is_error":true}]}]`)},
		{Step: 0, Messages: json.RawMessage(`[{"role":"assistant","content":[{"type":"tool_call","id":"m","name":"lookup"}]},` +
			`{"role":"tool","content":[{"type":"tool_result","call_id":"m","content":"DENIED: by policy","is_error":true}]}]`)},
	}
	res, names := preStepResults(batches)
	var got []string
	for _, id := range res.order {
		got = append(got, id+"="+derivedOutcome(res.by[id])+":"+names[id])
	}
	want := "a=approved:refund b=denied:refund c=no_decision:email d=expired:email"
	if strings.Join(got, " ") != want {
		t.Errorf("derived = %v, want %s", got, want)
	}
}

// TestTimelineDecisionActorChained (P9-pre-web-fix2 1): thread files a
// decision under the parked run, so its actor is the resume's — never
// the parked run's own, which names who decided the run before it. t3
// parks; t4 resumes it as alice and parks again; t5 resumes t4 as bob:
// t3's marks read alice, t4's bob. An app stamping an actor on every
// turn (t3's own "carol") changes nothing. A run no stored turn resumed
// has no actor yet (P9-pre-web-fix3 F1: its own names who decided the
// run before it, never its decisions). One resume deciding several calls (t6 resumes t5 as
// "bob,k_dave") names each call's own — the key its record names, else
// its who — and otherwise the list, as the resume's (actor_of).
func TestTimelineDecisionActorChained(t *testing.T) {
	const sess = "01K00000000000000000000009"
	run := func(n int, actor, from string) obsdb.RunRow {
		rr := obsdb.RunRow{ID: fmt.Sprintf("%s-t%d", sess, n), Turn: n, ResumedFrom: from, Meta: map[string]string{}}
		if actor != "" {
			rr.Meta[approvalActorKey] = actor
		}
		return rr
	}
	t3, t4, t5, t6 := run(3, "carol", ""), run(4, "alice", sess+"-t3"), run(5, "bob", sess+"-t4"), run(6, "bob,k_dave", sess+"-t5")
	lone := run(8, "erin", "")
	det := obsdb.SessionDetail{SessionRow: obsdb.SessionRow{ID: sess}, Runs: []obsdb.RunRow{t3, t4, t5, t6, lone}}
	srv := &Server{}
	mark := func(runID, body string) sessionEntry {
		mb := srv.newMarkBuilder(det)
		m, ok := mb.mark(obsdb.SessionEvent{SessionID: sess, RunID: runID, Kind: obsdb.RecordThread, Name: "weft.thread.approval.decision", Body: json.RawMessage(body)})
		if !ok {
			t.Fatalf("mark %s left out", runID)
		}
		return m
	}
	plain := `{"kind":"approval.decision","call_id":"c1","outcome":"approve"}`
	for _, c := range []struct {
		run, body  string
		actor, off string
	}{
		{t3.ID, plain, "alice", ""},
		{t4.ID, plain, "bob", ""},
		{t5.ID, `{"kind":"approval.decision","call_id":"c1","outcome":"approve","key_id":"k_dave","content":{"who":"dave"}}`, "k_dave", ""},
		{t5.ID, `{"kind":"approval.decision","call_id":"c2","outcome":"deny","content":{"who":"bob"}}`, "bob", ""},
		{t5.ID, `{"kind":"approval.decision","call_id":"c2","outcome":"deny","content":{"who":"erin"}}`, "bob,k_dave", "resume"},
		{t5.ID, `not json`, "bob,k_dave", "resume"},
		{lone.ID, plain, "", ""},
		{t6.ID, plain, "", ""},
	} {
		m := mark(c.run, c.body)
		if m.Actor != c.actor || m.ActorOf != c.off {
			t.Errorf("%s %s: actor %q of %q, want %q of %q", c.run[len(sess):], c.body, m.Actor, m.ActorOf, c.actor, c.off)
		}
	}
	// Any other kind carries no actor.
	mb := srv.newMarkBuilder(det)
	if m, _ := mb.mark(obsdb.SessionEvent{SessionID: sess, RunID: t3.ID, Kind: obsdb.RecordThread, Name: "weft.thread.approval.request", Body: json.RawMessage(plain)}); m.Actor != "" {
		t.Errorf("a request mark carries actor %q", m.Actor)
	}
}

// TestTimelineDecisionActorBeforeResume (P9-pre-web-fix3 F1): t3 parks;
// t4 resumes it as alice and parks; bob's decision on t4 is recorded
// (a Quorum(2) approval while still parked, or Decide before Resume)
// before t5 is stored. t4's mark names no actor — never alice, whose
// actor names who decided t3: the decider is not recorded yet. t3's
// stays alice's.
func TestTimelineDecisionActorBeforeResume(t *testing.T) {
	const sess = "01K0000000000000000000000A"
	t3 := obsdb.RunRow{ID: sess + "-t3", Turn: 3, Pending: 1, StoppedBy: "parked", Meta: map[string]string{}}
	t4 := obsdb.RunRow{ID: sess + "-t4", Turn: 4, Pending: 1, StoppedBy: "parked", ResumedFrom: t3.ID,
		Meta: map[string]string{approvalActorKey: "alice"}}
	det := obsdb.SessionDetail{SessionRow: obsdb.SessionRow{ID: sess}, Runs: []obsdb.RunRow{t3, t4}}
	srv := &Server{}
	body := `{"kind":"approval.decision","call_id":"c1","outcome":"approve","content":{"who":"bob"}}`
	{
		mb := srv.newMarkBuilder(det)
		for run, want := range map[string]string{t3.ID: "alice", t4.ID: ""} {
			m, ok := mb.mark(obsdb.SessionEvent{SessionID: sess, RunID: run, Kind: obsdb.RecordThread, Name: "weft.thread.approval.decision", Body: json.RawMessage(body)})
			if !ok {
				t.Fatalf("mark %s left out", run)
			}
			if m.Actor != want || m.ActorOf != "" {
				t.Errorf("%s: actor %q of %q, want %q", run[len(sess):], m.Actor, m.ActorOf, want)
			}
		}
	}
}
