package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// The investigation tools' promises, each on fixed server bodies
// (fakeServer): the
// explain_failure walk, its own-text rule, decided parks, compact rows
// and compact spans. make mcp-check proves the same on real recorded
// runs (sub.failed, agentic.chaos, a denied thread turn, a nine-turn
// session).

func explainOn(t *testing.T, f fakeServer, id string) (string, explanation) {
	t.Helper()
	res, _, err := (&mcpReader{s: f}).explainFailure(context.Background(), nil, mcpRunIn{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	got := texts(t, res)
	var ex explanation
	if err := json.Unmarshal([]byte(got[1]), &ex); err != nil {
		t.Fatalf("%v\n%s", err, got[1])
	}
	return got[0], ex
}

// TestMCPExplainOwnTextOnly: a thread turn's input carries
// the previous turn's answer; a turn that produced no text of its own
// answers no text — never the earlier turn's.
func TestMCPExplainOwnTextOnly(t *testing.T) {
	line, ex := explainOn(t, fakeServer{
		"/v1/runs/s-t3":         {200, `{"id":"s-t3","agent":"a","status":"succeeded","steps":1,"holes":[]}`},
		"/v1/runs/s-t3/steps/0": {200, `{"status":"ok","tool_calls":[],"holes":[]}`},
		"/v1/runs/s-t3/transcript": {200, `{"batches":[` +
			`{"index":0,"step":0,"input":true,"messages":[{"role":"user","content":[{"type":"text","text":"deploy"}]},{"role":"assistant","content":[{"type":"text","text":"Done: deployed to prod."}]},{"role":"user","content":[{"type":"text","text":"status?"}]}]},` +
			`{"index":1,"step":0,"input":false,"messages":[{"role":"assistant","content":[{"type":"tool_call","id":"c","name":"status","args":{}}]}]}]}`},
	}, "s-t3")
	if ex.LastAssistantText != nil || ex.LastAssistantNote == "" || strings.Contains(line, "Done: deployed") ||
		!strings.Contains(line, "no assistant text this run") {
		t.Errorf("line %q, text %v note %q: want no text, never the earlier turn's", line, ex.LastAssistantText, ex.LastAssistantNote)
	}
	_, ex = explainOn(t, fakeServer{
		"/v1/runs/r":            {200, `{"id":"r","agent":"a","status":"succeeded","steps":1,"holes":[]}`},
		"/v1/runs/r/steps/0":    {200, `{"status":"ok","holes":[]}`},
		"/v1/runs/r/transcript": {200, `{"batches":[{"input":true,"messages":[{"role":"assistant","content":[{"type":"text","text":"old"}]}]},{"input":false,"messages":[{"role":"assistant","content":[{"type":"text","text":"mine"}]}]}]}`},
	}, "r")
	if ex.LastAssistantText == nil || *ex.LastAssistantText != "mine" {
		t.Errorf("own text = %v, want mine", ex.LastAssistantText)
	}
}

// TestMCPExplainDecided: a parked run a resume decided reads
// decided — the call's outcome, who and why, and the resume — never
// "awaiting a decision"; the resume names the calls it decided.
func TestMCPExplainDecided(t *testing.T) {
	decided := `{"run":"s-t2","actor":"","source":"resume_calls","calls":[{"call_id":"d1","name":"deploy","outcome":"denied","via":"user","who":"alice","reason":"change freeze"}]}`
	line, ex := explainOn(t, fakeServer{
		"/v1/runs/s-t1":            {200, `{"id":"s-t1","agent":"ops","status":"succeeded","steps":1,"pending":1,"resumed_by":"s-t2","holes":[],"decided":` + decided + `}`},
		"/v1/runs/s-t1/steps/0":    {200, `{"status":"ok","tool_calls":[{"call_id":"d1","name":"deploy","result":{"content":"DENIED","is_error":true}}],"holes":[]}`},
		"/v1/runs/s-t1/transcript": {200, `{"batches":[]}`},
	}, "s-t1")
	for _, want := range []string{"parked, decided: deploy denied by alice: change freeze → resumed as s-t2", "tool calls: deploy denied by alice"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "awaiting") || strings.Contains(strings.Join(ex.Digest, "|"), "awaiting") {
		t.Errorf("a decided park reads awaiting: %q %q", line, ex.Digest)
	}
	if len(ex.Decisions) != 1 || ex.ResumedBy != "s-t2" {
		t.Errorf("decisions %q resumed_by %q", ex.Decisions, ex.ResumedBy)
	}
	line, _ = explainOn(t, fakeServer{
		"/v1/runs/s-t2":            {200, `{"id":"s-t2","agent":"ops","status":"succeeded","steps":1,"resumed_from":"s-t1","holes":[],"resumes":` + decided + `}`},
		"/v1/runs/s-t2/steps/0":    {200, `{"status":"ok","holes":[]}`},
		"/v1/runs/s-t2/transcript": {200, `{"batches":[]}`},
	}, "s-t2")
	if !strings.Contains(line, "resumed s-t1: deploy denied by alice: change freeze") {
		t.Errorf("resume line %q", line)
	}
	// A weft session's step: its run is over, and its call waits.
	line, _ = explainOn(t, fakeServer{
		"/v1/runs/h":            {200, `{"id":"h","agent":"ops","status":"succeeded","steps":1,"pending":0,"holes":[]}`},
		"/v1/runs/h/steps/0":    {200, `{"status":"waiting","tool_calls":[{"call_id":"d1","name":"deploy","pending":true}],"holes":[]}`},
		"/v1/runs/h/transcript": {200, `{"batches":[]}`},
	}, "h")
	if !strings.Contains(line, "its turn waits: 1 call awaiting a decision (deploy)") {
		t.Errorf("a session's waiting step reads %q", line)
	}
	// An undecided park still reads awaiting.
	line, _ = explainOn(t, fakeServer{
		"/v1/runs/p":            {200, `{"id":"p","agent":"ops","status":"succeeded","steps":1,"pending":1,"holes":[]}`},
		"/v1/runs/p/steps/0":    {200, `{"status":"waiting","tool_calls":[{"call_id":"d1","name":"deploy","pending":true}],"holes":[]}`},
		"/v1/runs/p/transcript": {200, `{"batches":[]}`},
	}, "p")
	if !strings.Contains(line, "parked: 1 call awaiting a decision (deploy)") {
		t.Errorf("undecided line %q", line)
	}
}

// TestMCPExplainWalksStepsAndChildren: a run that succeeded
// after a failed delegation: the walk reads every step, the error in
// step 0 — not the last step — and descends into the child: the first
// error is the child's own, naming the child run and its step.
func TestMCPExplainWalksStepsAndChildren(t *testing.T) {
	line, ex := explainOn(t, fakeServer{
		"/v1/runs/r": {200, `{"id":"r","agent":"lead","status":"succeeded","steps":2,"holes":[],` +
			`"children":[{"id":"r/0/w1","parent_call_id":"w1","agent":"worker","status":"failed","err":"weft: run failed at step 0: worker crashed","steps":1}]}`},
		"/v1/runs/r/steps/0": {200, `{"status":"ok","reason":"tool_calls","attempts":[{"attempt":1,"outcome":"ok"}],` +
			`"tool_calls":[{"call_id":"w1","name":"work","child_run_id":"r/0/w1","result":{"content":"SUBAGENT_FAILED: worker crashed","is_error":true}}],"holes":[]}`},
		"/v1/runs/r/steps/1":             {200, `{"status":"ok","reason":"stop","holes":[]}`},
		"/v1/runs/r/transcript":          {200, `{"batches":[{"input":false,"messages":[{"role":"assistant","content":[{"type":"text","text":"worker failed, handling it myself"}]}]}]}`},
		"/v1/runs/r%2F0%2Fw1":            {200, `{"id":"r/0/w1","agent":"worker","status":"failed","err":"weft: run failed at step 0: worker crashed","steps":1,"holes":[]}`},
		"/v1/runs/r%2F0%2Fw1/steps/0":    {200, `{"status":"error","attempts":[{"attempt":1,"outcome":"error","error":"worker crashed"}],"holes":[]}`},
		"/v1/runs/r%2F0%2Fw1/transcript": {200, `{"batches":[]}`},
	}, "r")
	f := ex.FirstError
	if f == nil || f.Run != "r/0/w1" || f.Step == nil || *f.Step != 0 || !strings.Contains(f.Error, "worker crashed") || f.Via != "step 0 work" {
		t.Fatalf("first_error %+v, want the child's step 0", f)
	}
	if !strings.Contains(line, "first error: step 0 work → child r/0/w1 (worker) step 0: model attempt 1: worker crashed") {
		t.Errorf("line %q", line)
	}
	digest := strings.Join(ex.Digest, "\n")
	for _, want := range []string{`step 0: ok (tool_calls): work error "SUBAGENT_FAILED: worker crashed"`, "step 1: ok (stop)",
		`child r/0/w1 (worker) ← work: failed "weft: run failed at step 0: worker crashed"`} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest lacks %q:\n%s", want, digest)
		}
	}
}

// TestMCPCompactRows: a list answer omits empty fields and
// the bulky ones, cuts hashes, keeps what says a figure is unknown
// (cost_known false, a cache that is not exact), and says each cost
// reason once with the ids of the rows that gave it.
func TestMCPCompactRows(t *testing.T) {
	row := func(id, cache string) string {
		return `{"id":"` + id + `","parent_run_id":"","trace_id":"7ace0000000000000000000000000001","agent":"support",` +
			`"model":{"provider":"wefttest","name":"script"},"manifest_hash":"3a21f0000000000000000000000000000000","session_id":"s1",` +
			`"public_id":"pub","turn":1,"meta":{"k":"v"},"started":"2026-10-01T09:00:00Z","finished":"2026-10-01T09:00:01.5Z",` +
			`"status":"failed","err":"` + strings.Repeat("e", 300) + `","steps":2,"pending":0,"usage":{"input_tokens":10,"output_tokens":0},` +
			`"cost_usd":null,"cost_known":false,"cost_badge":"unpriced","cost_reason":"no price for x/y","unpriced_models":["x/y"],` +
			`"cache":"` + cache + `","delegated_cost_usd":0,"delegated_cost_known":true,"weft_version":"v1","service":"svc",` +
			`"forked_from_hash":"abcdefabcdefabcdef","holes":[]}`
	}
	b := []byte(`{"runs":[` + row("a", "exact") + `,` + row("b", "not_reported") + `],"next_before":null}`)
	got := string(compactList(b, "runs", nil))
	var doc struct {
		Runs        []map[string]any `json:"runs"`
		CostReasons []costReason     `json:"cost_reasons"`
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.CostReasons) != 1 || doc.CostReasons[0].Reason != "no price for x/y" || strings.Join(doc.CostReasons[0].Rows, ",") != "a,b" {
		t.Errorf("cost_reasons %+v, want the one reason once, naming rows a and b", doc.CostReasons)
	}
	r := doc.Runs[0]
	for _, k := range []string{"parent_run_id", "trace_id", "manifest_hash", "meta", "pending", "cost_usd", "cost_reason",
		"unpriced_models", "holes", "finished", "cache", "delegated_cost_known", "delegated_cost_usd", "weft_version", "service"} {
		if _, ok := r[k]; ok {
			t.Errorf("compact row keeps %s: %v", k, r)
		}
	}
	if r["model"] != "wefttest/script" || r["duration_ms"] != float64(1500) || r["cost_badge"] != "unpriced" || r["cost_known"] != false ||
		r["forked_from_hash"] != "abcdefabcdef" || len([]rune(r["err"].(string))) != rowErrRunes+1 || r["agent"] != "support" {
		t.Errorf("compact row %v", r)
	}
	if doc.Runs[1]["cache"] != "not_reported" {
		t.Errorf("a cache that is not exact dropped: %v", doc.Runs[1])
	}
	if u := r["usage"].(map[string]any); len(u) != 1 || u["input_tokens"] != float64(10) {
		t.Errorf("usage %v, want the zero dropped", u)
	}
	if strings.Contains(got, "next_before") {
		t.Errorf("a null cursor kept: %s", got)
	}
	if got := string(compactList([]byte(`{"runs":[],"total":0}`), "runs", nil)); got != `{"runs":[]}` {
		t.Errorf("an empty page = %s, want its empty list", got)
	}
}

// TestMCPCompactSession: a session's turns omit what the
// session says and what turn_defaults says once; a turn that differs
// keeps it ("none" when it has none); a cost reason of every turn names
// none.
func TestMCPCompactSession(t *testing.T) {
	turn := func(key, stop string) string {
		return `{"key":"` + key + `","turn":1,"position":1,"agent":"support","model":{"provider":"p","name":"m"},"run_count":2,"first_run_id":"r1","last_run_id":"r2",` +
			`"status":"succeeded","stopped_by":"` + stop + `","cost_badge":"scripted","cost_reason":"nothing bills it","cost_known":true,` +
			`"started":"2026-10-01T09:00:00Z","finished":"2026-10-01T09:00:02Z","prompt_preview":"` + strings.Repeat("p", 200) + `"}`
	}
	b := []byte(`{"session_id":"s1","agent":"support","public_id":"pub","status":"succeeded","total_turns":3,"offset":0,"next_offset":null,` +
		`"turns":[` + turn("k1", "final") + `,` +
		turn("k2", "final") + `,` + turn("k3", "") + `]}`)
	got := string(compactList(b, "turns", turnSameAs))
	var doc struct {
		Turns        []map[string]any `json:"turns"`
		TurnDefaults map[string]any   `json:"turn_defaults"`
		CostReasons  []costReason     `json:"cost_reasons"`
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.TurnDefaults["model"] != "p/m" || doc.TurnDefaults["stopped_by"] != "final" || doc.TurnDefaults["cost_badge"] != "scripted" {
		t.Errorf("turn_defaults %v", doc.TurnDefaults)
	}
	for i, r := range doc.Turns {
		for _, k := range []string{"agent", "model", "cost_badge", "cost_reason", "finished", "position", "first_run_id"} {
			if _, ok := r[k]; ok {
				t.Errorf("turn %d keeps %s: %v", i, k, r)
			}
		}
		if n := len([]rune(r["prompt_preview"].(string))); n != promptRunes+1 || r["duration_ms"] != float64(2000) {
			t.Errorf("turn %d: prompt_preview %d runes, %v ms", i, n, r["duration_ms"])
		}
		if r["run_count"] != float64(2) || r["last_run_id"] != "r2" {
			t.Errorf("turn %d names its runs %v, %v", i, r["run_count"], r["last_run_id"])
		}
	}
	if _, ok := doc.Turns[1]["stopped_by"]; ok || doc.Turns[2]["stopped_by"] != "none" {
		t.Errorf("stopped_by: %v and %v, want the second's omitted and the third's none", doc.Turns[1]["stopped_by"], doc.Turns[2]["stopped_by"])
	}
	if len(doc.CostReasons) != 1 || doc.CostReasons[0].Reason != "nothing bills it" || doc.CostReasons[0].Rows != nil {
		t.Errorf("cost_reasons %+v, want one, every turn's", doc.CostReasons)
	}
}

// TestMCPSessionWaits: a session answer names the calls that wait, and a
// compact row keeps what is false or 0 and says something: the step 0, an
// answer that changed nothing, and that nobody can answer it here.
func TestMCPSessionWaits(t *testing.T) {
	body := []byte(`{"session_id":"s","agent":"ops","status":"waiting","total_turns":1,"offset":0,"turns":[{"key":"k","turn":1,"waits":[` +
		`{"wait_id":"w1","call_id":"d1","tool":"deploy","step":0,"state":"waiting","approvers_needed":2,"approvers_counted":0,` +
		`"decisions":[{"outcome":"approve","applied":false,"refused":"x"}],"answer":{"here":false,"reason":"the app"}}]}]}`)
	if got, want := sessionSummary("s", body), "session s (ops): waiting, 1 turn; 1 call awaiting a decision (deploy)"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	got := string(compactList(body, "turns", turnSameAs))
	for _, w := range []string{`"step":0`, `"applied":false`, `"here":false`} {
		if !strings.Contains(got, w) {
			t.Errorf("compact lacks %s: %s", w, got)
		}
	}
}

// TestMCPCompactSessionRow: a session row's outcomes strip is counted,
// its prompt cut, and its flags omitted when they say what is usual.
func TestMCPCompactSessionRow(t *testing.T) {
	got := string(compactList([]byte(`{"sessions":[{"id":"s1","cache":"exact","cost_known":true,"outcomes":["succeeded","succeeded","failed"],`+
		`"first_prompt":"`+strings.Repeat("f", 200)+`"}]}`), "sessions", nil))
	var doc struct {
		Sessions []struct {
			OutcomeCounts map[string]int `json:"outcome_counts"`
			FirstPrompt   string         `json:"first_prompt"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil || len(doc.Sessions) != 1 {
		t.Fatalf("%v: %s", err, got)
	}
	if r := doc.Sessions[0]; r.OutcomeCounts["succeeded"] != 2 || r.OutcomeCounts["failed"] != 1 || len([]rune(r.FirstPrompt)) != promptRunes+1 {
		t.Errorf("row %+v", r)
	}
	for _, k := range []string{`"cache"`, `"cost_known"`, `"outcomes"`} {
		if strings.Contains(got, k+":") {
			t.Errorf("session row keeps %s: %s", k, got)
		}
	}
}

// TestMCPCompactSpans: spans answer timing and the attributes
// that say what a span was; content attributes and events stay out.
func TestMCPCompactSpans(t *testing.T) {
	b := []byte(`{"spans":[` +
		`{"trace_id":"t","span_id":"s1","parent_span_id":"","name":"invoke_agent a","start":"2026-10-01T09:00:00Z","end":"2026-10-01T09:00:02Z","status":"unset","status_message":"","attrs":{"gen_ai.agent.name":"a","gen_ai.input.messages":"[secret]","weft.cwd":"/x"},"events":[],"run_id":"r"},` +
		`{"trace_id":"t","span_id":"s2","parent_span_id":"s1","name":"chat script","start":"2026-10-01T09:00:00.5Z","end":"2026-10-01T09:00:01Z","status":"error","status_message":"boom","attrs":{"gen_ai.usage.input_tokens":7,"error.type":"model_error"},"events":[{"name":"exception"}],"run_id":"r/0/c"}]}`)
	got := string(compactSpans(b, "r"))
	for _, want := range []string{`"dur_ms":2000`, `"start_ms":500`, `"dur_ms":500`, `"status":"error"`, `"status_message":"boom"`,
		`"gen_ai.usage.input_tokens":7`, `"error.type":"model_error"`, `"run_id":"r/0/c"`, `"events":1`, `"t0":"2026-10-01T09:00:00Z"`} {
		if !strings.Contains(got, want) {
			t.Errorf("compact spans lack %s:\n%s", want, got)
		}
	}
	for _, not := range []string{"secret", "weft.cwd", `"run_id":"r"`, `"unset"`, "trace_id"} {
		if strings.Contains(got, not) {
			t.Errorf("compact spans keep %s:\n%s", not, got)
		}
	}
}

// countingServer is fakeServer counting the reads it answered.
type countingServer struct {
	fakeServer
	n *int
}

func (c countingServer) get(ctx context.Context, path string, q url.Values) (int, []byte, error) {
	*c.n++
	return c.fakeServer.get(ctx, path, q)
}

// TestMCPExplainReusedCallIDs: call ids repeat across steps (wefttest
// and the adapters number call_1 every step), so a child is matched by
// the step's child_run_id or core's <run>/<step>/<call> id, never by
// call id alone: the first error descends into step 1's child, the
// digest names each child by its own step's tool, in step order.
func TestMCPExplainReusedCallIDs(t *testing.T) {
	_, ex := explainOn(t, fakeServer{
		"/v1/runs/r": {200, `{"id":"r","agent":"lead","status":"succeeded","steps":3,"holes":[],"children":[` +
			`{"id":"r/1/call_1","parent_call_id":"call_1","agent":"auditor","status":"failed","err":"weft: run failed at step 0: ledger locked"},` +
			`{"id":"r/0/call_1","parent_call_id":"call_1","agent":"researcher","status":"succeeded"}]}`},
		"/v1/runs/r/steps/0":              {200, `{"status":"ok","tool_calls":[{"call_id":"call_1","name":"research","result":{"content":"found it"}}],"holes":[]}`},
		"/v1/runs/r/steps/1":              {200, `{"status":"ok","tool_calls":[{"call_id":"call_1","name":"audit","result":{"content":"SUBAGENT_FAILED: ledger locked","is_error":true}}],"holes":[]}`},
		"/v1/runs/r/steps/2":              {200, `{"status":"ok","reason":"stop","holes":[]}`},
		"/v1/runs/r/transcript":           {200, `{"batches":[]}`},
		"/v1/runs/r%2F1%2Fcall_1":         {200, `{"id":"r/1/call_1","agent":"auditor","status":"failed","err":"weft: run failed at step 0: ledger locked","steps":1,"holes":[]}`},
		"/v1/runs/r%2F1%2Fcall_1/steps/0": {200, `{"status":"error","attempts":[{"attempt":1,"outcome":"error","error":"ledger locked"}],"holes":[]}`},
	}, "r")
	if f := ex.FirstError; f == nil || f.Run != "r/1/call_1" || f.Via != "step 1 audit" {
		t.Fatalf("first_error %+v, want step 1's child", ex.FirstError)
	}
	d := strings.Join(ex.Digest, "\n")
	i0, i1 := strings.Index(d, "child r/0/call_1 (researcher) ← research"), strings.Index(d, "child r/1/call_1 (auditor) ← audit")
	if i0 < 0 || i1 < 0 || i0 > i1 {
		t.Errorf("children mislabelled or out of step order:\n%s", d)
	}
}

// TestMCPExplainReusedCallIDsOneChild: the only child is not the one of a
// later step whose call has its id.
func TestMCPExplainReusedCallIDsOneChild(t *testing.T) {
	_, ex := explainOn(t, fakeServer{
		"/v1/runs/r": {200, `{"id":"r","agent":"lead","status":"succeeded","steps":2,"holes":[],"children":[` +
			`{"id":"r/0/call_1","parent_call_id":"call_1","agent":"researcher","status":"failed","err":"offline"}]}`},
		"/v1/runs/r/steps/0":              {200, `{"status":"ok","tool_calls":[{"call_id":"call_1","name":"research","child_run_id":"r/0/call_1","result":{"content":"nothing"}}],"holes":[]}`},
		"/v1/runs/r/steps/1":              {200, `{"status":"ok","tool_calls":[{"call_id":"call_1","name":"print","result":{"content":"no paper","is_error":true}}],"holes":[]}`},
		"/v1/runs/r/transcript":           {200, `{"batches":[]}`},
		"/v1/runs/r%2F0%2Fcall_1":         {200, `{"id":"r/0/call_1","agent":"researcher","status":"failed","err":"offline","steps":1,"holes":[]}`},
		"/v1/runs/r%2F0%2Fcall_1/steps/0": {200, `{"status":"error","attempts":[{"attempt":1,"outcome":"error","error":"offline"}],"holes":[]}`},
	}, "r")
	if f := ex.FirstError; f == nil || f.Run != "r" || f.Tool != "print" {
		t.Errorf("first_error %+v, want step 1's print", f)
	}
	if d := strings.Join(ex.Digest, "\n"); !strings.Contains(d, "child r/0/call_1 (researcher) ← research") {
		t.Errorf("the child is not named by its own call:\n%s", d)
	}
}

// TestMCPExplainPrefersUnrecovered: a model attempt a retry recovered
// from is not the first error when a later call failed for good; alone,
// it is, marked retried.
func TestMCPExplainPrefersUnrecovered(t *testing.T) {
	steps := `{"status":"ok","attempts":[{"attempt":1,"outcome":"error","http_status":429,"error":"rate limited"},{"attempt":2,"outcome":"ok"}],"holes":[]}`
	_, ex := explainOn(t, fakeServer{
		"/v1/runs/r":            {200, `{"id":"r","agent":"a","status":"succeeded","steps":2,"holes":[]}`},
		"/v1/runs/r/steps/0":    {200, steps},
		"/v1/runs/r/steps/1":    {200, `{"status":"ok","tool_calls":[{"call_id":"c","name":"refund","result":{"content":"card declined","is_error":true}}],"holes":[]}`},
		"/v1/runs/r/transcript": {200, `{"batches":[]}`},
	}, "r")
	if f := ex.FirstError; f == nil || f.Tool != "refund" || *f.Step != 1 {
		t.Errorf("first_error %+v, want step 1's refund", ex.FirstError)
	}
	_, ex = explainOn(t, fakeServer{
		"/v1/runs/r":            {200, `{"id":"r","agent":"a","status":"succeeded","steps":1,"holes":[]}`},
		"/v1/runs/r/steps/0":    {200, steps},
		"/v1/runs/r/transcript": {200, `{"batches":[]}`},
	}, "r")
	if f := ex.FirstError; f == nil || !strings.Contains(f.Error, "rate limited (retried, attempt 2 ok)") {
		t.Errorf("first_error %+v, want the recovered attempt marked retried", ex.FirstError)
	}
}

// TestMCPExplainDigestLineCap: a step of 200 calls is one line of at
// most ~1 KB, the rest counted; the digest sits after next and the
// text, so a cut at max_bytes takes it first.
func TestMCPExplainDigestLineCap(t *testing.T) {
	var calls []string
	for i := range 200 {
		calls = append(calls, fmt.Sprintf(`{"call_id":"c%d","name":"lookup_%03d","result":{"content":"%s","is_error":true}}`, i, i, strings.Repeat("x", 100)))
	}
	f := fakeServer{
		"/v1/runs/r":            {200, `{"id":"r","agent":"a","status":"succeeded","steps":1,"holes":[]}`},
		"/v1/runs/r/steps/0":    {200, `{"status":"ok","tool_calls":[` + strings.Join(calls, ",") + `],"holes":[]}`},
		"/v1/runs/r/transcript": {200, `{"batches":[{"input":false,"messages":[{"role":"assistant","content":[{"type":"text","text":"done"}]}]}]}`},
	}
	_, ex := explainOn(t, f, "r")
	if len(ex.Digest) == 0 || len(ex.Digest[0]) > explainLineBytes+80 || !strings.Contains(ex.Digest[0], "more (step {n:…} has them all)") {
		t.Errorf("digest line %d bytes: %.200s…", len(ex.Digest[0]), ex.Digest[0])
	}
	res, _, err := (&mcpReader{s: f}).explainFailure(context.Background(), nil, mcpRunIn{ID: "r", mcpBound: mcpBound{MaxBytes: 1500}})
	if err != nil {
		t.Fatal(err)
	}
	body := texts(t, res)[1]
	if !strings.Contains(body, `"last_assistant_text":"done"`) || !strings.Contains(body, `"next":[`) {
		t.Errorf("the cut took next or the text before the digest: %.400s", body)
	}
}

// TestMCPExplainCaps: 30 steps and 15 children, each child with three
// steps and a tool error. The walk reads at most explainFetchCap
// (transcript included), walks 25 steps, lists 12 children, and says
// every cap at the digest's end: the steps not walked, the children
// not listed by id, the children the budget left unread by id.
func TestMCPExplainCaps(t *testing.T) {
	f := fakeServer{"/v1/runs/r/transcript": {200, `{"batches":[]}`}}
	var children, calls []string
	for i := range 15 {
		id := fmt.Sprintf("r/0/c%02d", i)
		children = append(children, fmt.Sprintf(`{"id":%q,"parent_call_id":"c%02d","agent":"w","status":"succeeded","tool_errors":1,"steps":3}`, id, i))
		calls = append(calls, fmt.Sprintf(`{"call_id":"c%02d","name":"work","child_run_id":%q,"result":{"content":"ok"}}`, i, id))
		esc := strings.ReplaceAll(id, "/", "%2F")
		f["/v1/runs/"+esc] = struct {
			status int
			body   string
		}{200, fmt.Sprintf(`{"id":%q,"agent":"w","status":"succeeded","steps":3,"holes":[]}`, id)}
		for n := range 3 {
			f[fmt.Sprintf("/v1/runs/%s/steps/%d", esc, n)] = struct {
				status int
				body   string
			}{200, `{"status":"ok","tool_calls":[{"call_id":"call_1","name":"lookup","result":{"content":"nope","is_error":true}}],"holes":[]}`}
		}
	}
	f["/v1/runs/r"] = struct {
		status int
		body   string
	}{200, `{"id":"r","agent":"lead","status":"succeeded","steps":30,"holes":[],"children":[` + strings.Join(children, ",") + `]}`}
	f["/v1/runs/r/steps/0"] = struct {
		status int
		body   string
	}{200, `{"status":"ok","tool_calls":[` + strings.Join(calls, ",") + `],"holes":[]}`}
	for n := 1; n < 30; n++ {
		f[fmt.Sprintf("/v1/runs/r/steps/%d", n)] = struct {
			status int
			body   string
		}{200, `{"status":"ok","holes":[]}`}
	}
	reads := 0
	res, _, err := (&mcpReader{s: countingServer{f, &reads}}).explainFailure(context.Background(), nil, mcpRunIn{ID: "r"})
	if err != nil {
		t.Fatal(err)
	}
	var ex explanation
	if err := json.Unmarshal([]byte(texts(t, res)[1]), &ex); err != nil {
		t.Fatal(err)
	}
	if reads > explainFetchCap {
		t.Errorf("%d reads, at most %d", reads, explainFetchCap)
	}
	if ex.LastAssistantNote == "" && ex.TranscriptError == "" {
		t.Error("the transcript was not read: its read is budgeted")
	}
	d := ex.Digest
	steps := 0
	for _, l := range d {
		if strings.HasPrefix(l, "step ") {
			steps++
		}
	}
	tail := strings.Join(d[len(d)-3:], "\n")
	if steps != explainStepCap || !strings.Contains(tail, "run r: steps 25–29 not walked") ||
		!strings.Contains(tail, "3 more children not listed (at most 12): r/0/c12, r/0/c13, r/0/c14") ||
		!strings.Contains(tail, "the walk stopped at this answer's 60 reads") {
		t.Errorf("%d step lines; digest tail:\n%s", steps, tail)
	}
	if !strings.Contains(strings.Join(d, "\n"), `not walked (the read budget is spent): explain_failure {id:"r/0/c11"}`) {
		t.Errorf("a child the budget left unread is not named:\n%s", strings.Join(d, "\n"))
	}
}

// TestMCPExplainCountsFromTheRunsFirstStep: a weft session's run holds
// one step of its turn, by the turn's index: the walk starts there, not
// at 0, and names the step by it.
func TestMCPExplainCountsFromTheRunsFirstStep(t *testing.T) {
	line, ex := explainOn(t, fakeServer{
		"/v1/runs/r":            {200, `{"id":"r","agent":"a","status":"cancelled","err":"context canceled","own_first_step":3,"steps":1,"holes":[]}`},
		"/v1/runs/r/steps/3":    {200, `{"status":"error","attempts":[{"attempt":1,"outcome":"error","error":"cut off"}],"holes":[]}`},
		"/v1/runs/r/transcript": {200, `{"batches":[]}`},
	}, "r")
	if ex.Step == nil || *ex.Step != 3 || ex.StepRole != "in_flight" || ex.FirstError == nil || *ex.FirstError.Step != 3 ||
		!strings.Contains(line, "cancelled at step 3: context canceled") {
		t.Errorf("explain_failure = %q\n%+v", line, ex)
	}
}
