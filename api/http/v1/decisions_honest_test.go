package v1

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

// ingestEdited ingests one contract fixture into a server of its own
// with only the attributes edit keeps (edit may change a value in
// place) — the records as another writer, an older core or a stock
// collector would have sent them. logs false sends the spans alone.
func ingestEdited(t testing.TB, fixture string, logs bool, edit func(kv map[string]any) bool) http.Handler {
	t.Helper()
	srv := New(Open(t.TempDir() + "/dec.db"))
	t.Cleanup(func() { _ = srv.Close() })
	h := srv.Handler()
	kinds := []string{"traces"}
	if logs {
		kinds = append(kinds, "logs")
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				x[k] = walk(c)
			}
		case []any:
			out := x[:0]
			for _, c := range x {
				if m, ok := c.(map[string]any); ok {
					if _, kv := m["key"].(string); kv && m["value"] != nil && !edit(m) {
						continue
					}
				}
				out = append(out, walk(c))
			}
			return out
		}
		return v
	}
	for _, k := range kinds {
		b, err := os.ReadFile("../../../obsdb/testdata/contract/" + fixture + "/" + k + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(walk(doc))
		if err != nil {
			t.Fatal(err)
		}
		if code, _, body := post(t, h, "/weftbase/otlp/v1/"+k, "application/json", string(out)); code != http.StatusOK {
			t.Fatalf("ingest %s/%s: %d %s", fixture, k, code, body)
		}
	}
	return h
}

// dropKeys is an ingestEdited edit leaving out the named attributes.
func dropKeys(keys ...string) func(map[string]any) bool {
	return func(kv map[string]any) bool { return !slices.Contains(keys, kv["key"].(string)) }
}

// readDoc decodes a decisions block.
func readDoc(t testing.TB, raw json.RawMessage) decisionDoc {
	t.Helper()
	var d decisionDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("decisions block %s: %v", raw, err)
	}
	return d
}

// callLines is a block's calls as "<id>=<outcome>[ derived]".
func callLines(d decisionDoc) string {
	var out []string
	for _, c := range d.Calls {
		s := c.CallID + "=" + c.Outcome
		if c.Derived {
			s += " derived"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func firstOf(a, _ json.RawMessage) json.RawMessage { return a }

// TestDecisionsSupportDesk: rw.support-desk's own shape — a plain
// Generate the arena resumes with Approve and ResumeOf, no
// weft.approval.actor — reads approved with no decider: the `resumed`
// fixture without its actor (decisions_support_desk.golden.json, read
// by parity.test.ts: "✓ approved → <run>").
func TestDecisionsSupportDesk(t *testing.T) {
	h := ingestEdited(t, "resumed", true, dropKeys("weft.approval.actor"))
	decided, _ := runBlocks(t, h, "a1100000000000000000000000000001", "srv")
	_, resumes := runBlocks(t, h, "a1100000000000000000000000000002", "srv")
	d := readDoc(t, decided)
	if d.Actor != "" || callLines(d) != "call_1=approved call_2=resolved" || d.Calls[0].Who != "" {
		t.Errorf("support-desk decided = %s, want approved + resolved, no actor, no who", decided)
	}
	b, err := json.Marshal(map[string]json.RawMessage{"support_desk_decided": decided, "support_desk_resumes": resumes})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "decisions_support_desk.golden.json", string(b))
}

// TestDecisionsWithoutResumeCalls (U13.2-fix 1, 4a, 5): a resume
// recorded before weft.resume.calls lists its calls from the pre-step
// results; with no transcript either (spans alone) the step-0 execute_tool spans list
// them — a denied span's flag read as a bool or as the string "true" a
// stock collector into ClickHouse leaves —; with nothing that names a
// call the block is a not_recorded hole, never an empty list alone.
func TestDecisionsWithoutResumeCalls(t *testing.T) {
	h := ingestEdited(t, "approval_denied", true, dropKeys("weft.resume.calls"))
	// The second deny gave no reason: its result is "DENIED" alone.
	d := readDoc(t, firstOf(runBlocks(t, h, "a1100000000000000000000000000001", "srv")))
	if d.Source != "transcript" || callLines(d) != "call_1=denied derived call_2=denied derived" ||
		d.Calls[0].Reason != "over the limit" || d.Calls[1].Reason != "" || d.Calls[1].ReasonBadge != "" {
		t.Errorf("without weft.resume.calls = %+v, want the transcript's two denied calls", d)
	}
	// Nothing but weft.resume.calls says that a call was resolved, and a
	// call after the model's first words may be its own (the fixture's
	// clock puts them first, and the model reuses the id call_1).
	h = ingestEdited(t, "resumed", true, dropKeys("weft.resume.calls"))
	d = readDoc(t, firstOf(runBlocks(t, h, "a1100000000000000000000000000001", "srv")))
	if d.Source != "transcript" || callLines(d) != "call_1=not_recorded derived call_2=not_recorded derived" {
		t.Errorf("without weft.resume.calls = %+v, want neither guessed", d)
	}
	stringly := func(kv map[string]any) bool {
		switch kv["key"] {
		case "weft.resume.calls":
			return false
		case "weft.tool.denied":
			kv["value"] = map[string]any{"stringValue": "true"}
		}
		return true
	}
	for name, edit := range map[string]func(map[string]any) bool{"bool": dropKeys("weft.resume.calls"), "string": stringly} {
		h := ingestEdited(t, "approval_denied", false, edit)
		d := readDoc(t, firstOf(runBlocks(t, h, "a1100000000000000000000000000001", "srv")))
		if d.Source != "spans" || callLines(d) != "call_1=denied derived call_2=denied derived" || d.Hole != "" {
			t.Errorf("%s: spans alone = %+v, want both calls from their denied spans", name, d)
			continue
		}
		for _, c := range d.Calls {
			if c.At == nil {
				t.Errorf("%s: %s has no time: the denied span's flag was not read", name, c.CallID)
			}
		}
	}
	none := ingestEdited(t, "resumed", false, dropKeys("weft.resume.calls", "gen_ai.tool.call.id"))
	d = readDoc(t, firstOf(runBlocks(t, none, "a1100000000000000000000000000001", "srv")))
	if d.Source != "none" || d.Hole != "not_recorded" || len(d.Calls) != 0 {
		t.Errorf("nothing names a call = %+v, want source none, hole not_recorded", d)
	}
}

// ingestWithoutChat ingests a fixture's spans alone with its chat spans
// and weft.resume.calls left out: a resume no model call followed (it
// parked again, or failed, before one), recorded with no transcript.
func ingestWithoutChat(t *testing.T, fixture string) http.Handler {
	t.Helper()
	srv := New(Open(t.TempDir() + "/dec.db"))
	t.Cleanup(func() { _ = srv.Close() })
	h := srv.Handler()
	b, err := os.ReadFile("../../../obsdb/testdata/contract/" + fixture + "/traces.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ResourceSpans []struct {
			Resource   any `json:"resource"`
			ScopeSpans []struct {
				Scope any              `json:"scope"`
				Spans []map[string]any `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for i := range doc.ResourceSpans {
		for j := range doc.ResourceSpans[i].ScopeSpans {
			ss := &doc.ResourceSpans[i].ScopeSpans[j]
			var keep []map[string]any
			for _, sp := range ss.Spans {
				if name, _ := sp["name"].(string); strings.HasPrefix(name, "chat") {
					continue
				}
				attrs, _ := sp["attributes"].([]any)
				var kept []any
				for _, a := range attrs {
					if m, _ := a.(map[string]any); m["key"] != "weft.resume.calls" {
						kept = append(kept, a)
					}
				}
				sp["attributes"] = kept
				keep = append(keep, sp)
			}
			ss.Spans = keep
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, body := post(t, h, "/weftbase/otlp/v1/traces", "application/json", string(out)); code != http.StatusOK {
		t.Fatalf("ingest %s: %d %s", fixture, code, body)
	}
	return h
}

// TestDecisionsNoModelCall (U13.2-fix2 3): a resume with no step-0 chat
// span ran no model call, so every step-0 execute_tool span is a
// decided call — listed approved (derived), never skipped into a
// not_recorded hole.
func TestDecisionsNoModelCall(t *testing.T) {
	h := ingestWithoutChat(t, "resumed")
	d := readDoc(t, firstOf(runBlocks(t, h, "a1100000000000000000000000000001", "srv")))
	if d.Source != "spans" || callLines(d) != "call_1=approved derived" || d.Hole != "" {
		t.Errorf("no model call = %+v, want call_1 approved from its span", d)
	}
}

// TestDecisionsResolvedResult (U13.2-fix2 2): core emits no tool event
// or span for a resolve, so a resolved call's result is served on the
// decided call from the resume's pre-step result — under the content
// policy: not_recorded with no transcript.
func TestDecisionsResolvedResult(t *testing.T) {
	res := decisionsServer(t, "resumed")
	d := readDoc(t, firstOf(runBlocks(t, res, "a1100000000000000000000000000001", "srv")))
	if c := d.Calls[1]; c.Outcome != "resolved" || c.Result != "noted by hand" || c.ResultBadge != "" {
		t.Errorf("resumed call_2 = %+v, want resolved with the result noted by hand", c)
	}
	if c := d.Calls[0]; c.Result != "" || c.ResultBadge != "" {
		t.Errorf("an approved call carries its result in the fold, not here: %+v", c)
	}
	spans := ingestEdited(t, "resumed", false, func(map[string]any) bool { return true })
	d = readDoc(t, firstOf(runBlocks(t, spans, "a1100000000000000000000000000001", "srv")))
	if c := d.Calls[1]; c.Outcome != "resolved" || c.Result != "" || c.ResultBadge != "not_recorded" {
		t.Errorf("spans alone: call_2 = %+v, want resolved, result not_recorded", c)
	}
}
