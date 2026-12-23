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
	if s := string(out["approval_denied_decided"]); strings.Count(s, `"outcome":"denied"`) != 2 || !strings.Contains(s, `"reason":"over the limit"`) {
		t.Errorf("approval_denied = %s, want two denied calls and the reason of the first", s)
	}
	res := decisionsServer(t, "resumed")
	out["resumed_decided"], _ = runBlocks(t, res, waited, "srv")
	_, out["resumed_resumes"] = runBlocks(t, res, resume, "srv")
	if s := string(out["resumed_decided"]); !strings.Contains(s, `"actor":"op_42"`) || !strings.Contains(s, `"outcome":"resolved"`) {
		t.Errorf("resumed = %s, want the actor and the resolve", s)
	}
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
