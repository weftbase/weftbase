package weftbase

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/tenant"
)

// The scheduler's timers and the run-scoped verbs end to end: the
// queue time-to-live fails a run nobody serves, a silent worker loses
// its run (and writes worker.disconnected only when its link ends), a
// parked run nobody decides is denied at its approval expiry, and a
// steer reaches a running run.

func TestQueueTTLEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), QueueTTL(200*time.Millisecond), TimerPoll(20*time.Millisecond))
	agent := core.New(wefttest.Script(wefttest.Say("never")), core.Name("unserved"))
	m, err := core.Manifest(agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Registry().RegisterIn(context.Background(), tenant.Default(), digestB, wire.BuildBinary,
		[]registry.AgentSpec{{Name: "unserved", Manifest: m, ManifestHash: registry.ManifestHash(m)}}); err != nil {
		t.Fatal(err)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "unserved", "input": map[string]any{"prompt": "x"}})
	lost := waitRun(t, app, run["id"].(string), sessions.StatusFailed)
	if !strings.HasPrefix(lost.Error, sessions.ErrWorkerLost) || !strings.Contains(lost.Error, "time-to-live") {
		t.Fatalf("run = %+v", lost)
	}
}

// TestQueueTTLOfABuildThatNeverStarts: the time-to-live passes while a
// build is being started, which fails, again and again.
func TestQueueTTLOfABuildThatNeverStarts(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), QueueTTL(200*time.Millisecond), TimerPoll(20*time.Millisecond))
	if _, err := app.attach(&unstarting{newStub("stuck")}); err != nil {
		t.Fatal(err)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "stuck", "input": map[string]any{"prompt": "x"}})
	lost := waitRun(t, app, run["id"].(string), sessions.StatusFailed)
	if !strings.Contains(lost.Error, "time-to-live") {
		t.Fatalf("run = %+v", lost)
	}
}

// unstarting answers busy after half a second: a build that does not
// come up.
type unstarting struct{ *stubExec }

func (unstarting) Dispatch(_ context.Context, c wire.Command) (wire.Ack, error) {
	time.Sleep(500 * time.Millisecond)
	return wire.Ack{CommandID: c.CommandID, State: wire.AckBusy}, nil
}

func TestSilentWorkerLosesItsRun(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), silence(300*time.Millisecond), leaseTTL(100*time.Millisecond))
	if _, err := app.attach(newStub("mute")); err != nil {
		t.Fatal(err)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "mute", "input": map[string]any{"prompt": "x"}})
	lost := waitRun(t, app, run["id"].(string), sessions.StatusFailed)
	if !strings.Contains(lost.Error, "no ack from the worker") {
		t.Fatalf("run = %+v", lost)
	}
}

func TestApprovalExpiryEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), ApprovalExpiry(300*time.Millisecond), TimerPoll(20*time.Millisecond))
	var refunded atomic.Int32
	model := wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "refund", Args: `{"order":42}`}), wefttest.Say("not refunded"))
	serveAgents(t, app, digestA, refunds(model, &refunded))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
	id := run["id"].(string)
	parked := waitRun(t, app, id, sessions.StatusParked)
	deadline := time.Now().Add(10 * time.Second)
	for parked.ResumedBy == "" {
		if time.Now().After(deadline) {
			t.Fatal("the approval never expired")
		}
		time.Sleep(20 * time.Millisecond)
		parked, _ = app.Ledger().Get(context.Background(), tenant.Default(), id)
	}
	res := waitRun(t, app, parked.ResumedBy, sessions.StatusSucceeded, sessions.StatusFailed)
	if res.Status != sessions.StatusSucceeded || refunded.Load() != 0 {
		t.Fatalf("the expiry's resume = %+v (refunded %d)", res, refunded.Load())
	}
	if got := strings.Join(runEvents(t, app, id), ","); got != "run.queued,run.started,run.parked" {
		t.Errorf("run events = %s", got)
	}
	// The expiry is the approval's own event, one per approval.
	sel := events.ForScope(tenant.Default(), false)
	sel.ResourceKind = "approval"
	evs, err := app.Events().List(context.Background(), sel, 0, 100)
	var types []string
	for _, e := range evs {
		types = append(types, e.Type)
	}
	if err != nil || strings.Join(types, ",") != "approval.requested,approval.expired" {
		t.Errorf("approval events = %v (%v)", types, err)
	}
}

// TestArgumentsThatAreNotJSONEndToEnd: a gated call whose arguments the
// model cut short waits for a person like any other, over the API: they
// are shown as a JSON string and hashed as shown. Approved, the tool
// refuses them and the model reads why.
func TestArgumentsThatAreNotJSONEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	var refunded atomic.Int32
	model := wefttest.Script(wefttest.Raw(
		core.ModelToolCall{ID: "call_1", Name: "refund", Args: json.RawMessage(`{"order":4`)},
		core.ModelFinish{Reason: core.StopToolCalls},
	), wefttest.Say("sorry"))
	serveAgents(t, app, digestA, refunds(model, &refunded))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
	id := run["id"].(string)
	waitRun(t, app, id, sessions.StatusParked)
	_, page := getJSON(t, ts.URL+"/v1/approvals?status=pending&run="+id)
	a := page["approvals"].([]any)[0].(map[string]any)
	if a["args"] != `{"order":4` || a["args_sha256"] != sessions.ArgsSHA256(json.RawMessage(`"{\"order\":4"`)) {
		t.Errorf("approval = %v", a)
	}
	res := decide(t, ts.URL, id, "approve")
	if r := waitRun(t, app, res["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded || refunded.Load() != 0 {
		t.Fatalf("the resume = %+v (refunded %d)", r, refunded.Load())
	}
	last := model.LastRequest().Messages
	if b, _ := json.Marshal(last[len(last)-1]); !strings.Contains(string(b), "INVALID_INPUT") {
		t.Errorf("the model read %s", b)
	}
}

func TestSteerEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	started, gate := make(chan struct{}, 1), make(chan struct{})
	wait := core.Tool("wait", "Wait.", func(context.Context, struct{}) (string, error) {
		started <- struct{}{}
		<-gate
		return "ok", nil
	}, core.NoApproval())
	model := wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "wait"}), wefttest.Say("done"))
	serveAgents(t, app, digestA, core.New(model, core.Name("slow"), wait))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "slow", "input": map[string]any{"prompt": "go"}})
	id := run["id"].(string)
	<-started
	waitRun(t, app, id, sessions.StatusRunning)
	msg := map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "only EU orders"}}}
	if code, body := postJSON(t, ts.URL+"/v1/runs/"+id+"/steer", map[string]any{"messages": []any{msg}}); code != 202 || body["steered"] != float64(1) {
		t.Fatalf("steer: %d %v", code, body)
	}
	bad := map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "x"}}}
	if code, body := postJSON(t, ts.URL+"/v1/runs/"+id+"/steer", map[string]any{"messages": []any{bad}}); code != 400 ||
		body["error"].(map[string]any)["code"] != "invalid_steer" {
		t.Errorf("an assistant steer: %d %v", code, body)
	}
	close(gate)
	waitRun(t, app, id, sessions.StatusSucceeded)
	if got := model.LastRequest().LastText(); got != "only EU orders" {
		t.Errorf("the model's last user text = %q", got)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+id+"/steer", map[string]any{"messages": []any{msg}}); code != 409 {
		t.Errorf("steer of a finished run: %d, want 409", code)
	}
	if got := strings.Join(runEvents(t, app, id), ","); got != "run.queued,run.started,run.steered,run.finished" {
		t.Errorf("events = %s", got)
	}
}
