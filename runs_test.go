package weftbase

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/tenant/keys"
)

// Runs through a whole node: every run carries an
// AgentVersion; an agent runs end to end through the hub; a parked run survives a new build and resumes on its pin;
// a restart claims queued items again and lets leases expire.

const (
	digestA = "sha256:aaaa"
	digestB = "sha256:bbbb"
)

// startApp runs an app over dir until the test ends (or stop).
func startApp(t *testing.T, dir string, opts ...Option) (*App, *httptest.Server, func()) {
	t.Helper()
	app, err := New(append([]Option{DataDir(dir), BootstrapKey(bootstrap), Drain(50 * time.Millisecond)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	ts := httptest.NewServer(app.Handler())
	var once sync.Once
	stop := func() {
		once.Do(func() {
			ts.Close()
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run: %v", err)
			}
			if err := app.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return app, ts, stop
}

func waitRun(t *testing.T, app *App, id string, want ...string) sessions.Run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, err := app.Ledger().Get(context.Background(), tenant.Default(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if run.Status == w {
				return run
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s is %s (%s), want %v", id, run.Status, run.Error, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runEvents(t *testing.T, app *App, id string) []string {
	t.Helper()
	sel := events.ForScope(tenant.Default(), false)
	sel.ResourceKind, sel.ResourceID = "run", id
	evs, err := app.Events().List(context.Background(), sel, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func postJSON(t *testing.T, url string, v any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(v)
	code, body := call(t, "POST", url, bootstrap, "application/json", b)
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	return code, out
}

// agv is a document's agent_version id ({id, number, labels}).
func agv(doc map[string]any) string {
	v, _ := doc["agent_version"].(map[string]any)
	id, _ := v["id"].(string)
	return id
}

// decide decides every pending approval of a parked run over the API
// (POST /v1/approvals/{id}/decision, the one door a parked run resumes
// through) and returns the resume's ledger row (GET /v1/runs/{id}/status).
func decide(t *testing.T, base, runID, decision string) map[string]any {
	t.Helper()
	code, page := getJSON(t, base+"/v1/approvals?status=pending&run="+runID)
	apps, _ := page["approvals"].([]any)
	if code != 200 || len(apps) == 0 {
		t.Fatalf("pending approvals of %s: %d %v", runID, code, page)
	}
	var resumed string
	for _, a := range apps {
		a := a.(map[string]any)
		code, got := postJSON(t, base+"/v1/approvals/"+a["id"].(string)+"/decision",
			map[string]any{"decision": decision, "args_sha256": a["args_sha256"]})
		if code != 200 {
			t.Fatalf("decide %s: %d %v", a["id"], code, got)
		}
		resumed, _ = got["resumed_by"].(string)
	}
	code, res := getJSON(t, base+"/v1/runs/"+resumed+"/status")
	if code != 200 {
		t.Fatalf("the resume %q: %d %v", resumed, code, res)
	}
	return res
}

func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	code, body := call(t, "GET", url, bootstrap, "", nil)
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	return code, out
}

type orderIn struct {
	Order int `json:"order"`
}

// refunds is one agent definition: built twice from this function, it
// has the same manifest (and so, on one digest, the same version).
func refunds(model core.Model, refunded *atomic.Int32) *core.Agent {
	refund := core.Tool("refund", "Refund an order.", func(_ context.Context, in orderIn) (string, error) {
		refunded.Add(1)
		return fmt.Sprintf("refunded %d", in.Order), nil
	}, core.RequireApproval())
	return core.New(model, core.Name("refunds"), core.Instructions("Refund orders."), refund)
}

func TestRunEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	agent := core.New(wefttest.Script(wefttest.Say("hello"), wefttest.Say("again")), core.Name("support"))
	serveAgents(t, app, digestA, agent)

	code, agents := getJSON(t, ts.URL+"/v1/agents")
	if code != 200 || len(agents["agents"].([]any)) != 1 {
		t.Fatalf("GET /v1/agents: %d %v", code, agents)
	}
	code, vs := getJSON(t, ts.URL+"/v1/agents/support/versions")
	versions, _ := vs["versions"].([]any)
	if code != 200 || len(versions) != 1 {
		t.Fatalf("GET versions: %d %v", code, vs)
	}
	v := versions[0].(map[string]any)
	if v["build_digest"] != digestA || !strings.HasPrefix(v["id"].(string), "agv_") || v["number"].(float64) != 1 {
		t.Errorf("version = %v", v)
	}
	if code, m := getJSON(t, ts.URL+"/v1/manifests/"+v["manifest_hash"].(string)); code != 200 || m["agent"] != "support" {
		t.Errorf("the registered manifest does not resolve: %d %v", code, m)
	}
	if code, _ := getJSON(t, ts.URL+"/v1/agents/nobody/versions"); code != 404 {
		t.Errorf("unknown agent's versions: %d", code)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support"}); code != 400 {
		t.Errorf("a run without input: %d", code)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "nobody", "input": map[string]any{"prompt": "hi"}}); code != 404 {
		t.Errorf("a run of an unknown agent: %d", code)
	}

	code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "input": map[string]any{"prompt": "hi"}})
	if code != 202 || run["status"] != "queued" || agv(run) != v["id"] || run["resolved_via"] != registry.ViaLatest {
		t.Fatalf("POST /v1/runs: %d %v", code, run)
	}
	id := run["id"].(string)
	done := waitRun(t, app, id, sessions.StatusSucceeded, sessions.StatusFailed)
	if done.Status != sessions.StatusSucceeded || done.Usage.OutputTokens != 5 || done.StartedAt == nil {
		t.Fatalf("run = %+v", done)
	}
	if got := strings.Join(runEvents(t, app, id), ","); got != "run.queued,run.started,run.finished" {
		t.Errorf("events = %s", got)
	}
	code, st := getJSON(t, ts.URL+"/v1/runs/"+id+"/status")
	if code != 200 || st["status"] != "succeeded" {
		t.Errorf("GET status: %d %v", code, st)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", map[string]any{}); code != 409 {
		t.Errorf("cancel of a finished run: %d, want 409", code)
	}

	// Promote, then a run by label.
	code, p := postJSON(t, ts.URL+"/v1/agents/support/labels/prod", map[string]any{"version": v["id"], "reason": "ship"})
	if code != 200 || p["id"] != v["id"] {
		t.Fatalf("promote: %d %v", code, p)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/agents/support/labels/prod", map[string]any{"version": v["id"]}); code != 409 {
		t.Errorf("promote with a stale expected: %d, want 409", code)
	}
	code, run = postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "version": "label:prod", "input": map[string]any{"prompt": "hi"}})
	if code != 202 || run["resolved_via"] != "label:prod" {
		t.Fatalf("run by label: %d %v", code, run)
	}
	waitRun(t, app, run["id"].(string), sessions.StatusSucceeded)

	// Every run carries an AgentVersion that exists.
	var bare int
	if err := app.control.Read(context.Background(), func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT COUNT(*) FROM runs r LEFT JOIN agent_versions v ON v.id = r.agent_version
			WHERE v.id IS NULL OR r.resolved_via = ''`).Scan(&bare)
	}); err != nil || bare != 0 {
		t.Errorf("runs without an AgentVersion: %d (%v)", bare, err)
	}
}

func TestCancelARunningRun(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	started := make(chan struct{}, 1)
	wait := core.Tool("wait", "Wait.", func(ctx context.Context, _ struct{}) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}, core.NoApproval())
	agent := core.New(wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "wait"}), wefttest.Say("never")), core.Name("slow"), wait)
	serveAgents(t, app, digestA, agent)
	code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "slow", "input": map[string]any{"prompt": "go"}})
	if code != 202 {
		t.Fatalf("admit: %d %v", code, run)
	}
	id := run["id"].(string)
	<-started
	waitRun(t, app, id, sessions.StatusRunning)
	code, c := postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", map[string]any{"reason": "stop"})
	if code != 202 || c["cancel_requested"] != true {
		t.Fatalf("cancel: %d %v", code, c)
	}
	done := waitRun(t, app, id, sessions.StatusCancelled, sessions.StatusFailed, sessions.StatusSucceeded)
	if done.Status != sessions.StatusCancelled || done.CancelCause != wire.CauseUser {
		t.Fatalf("after cancel = %+v", done)
	}
	if got := strings.Join(runEvents(t, app, id), ","); got != "run.queued,run.started,run.cancelled" {
		t.Errorf("events = %s", got)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", nil); code != 409 {
		t.Errorf("second cancel: %d, want 409", code)
	}
}

// TestParkedRunSurvivesANewBuild: a run parks on an approval under
// build A; the node restarts as build B (a new AgentVersion of the same
// agent, promoted to prod). The resume pins A's version: it waits while
// nothing serves A, runs once A's build is attached again, and new runs
// go to B.
func TestParkedRunSurvivesANewBuild(t *testing.T) {
	dir := t.TempDir()
	var refundedA, refundedB atomic.Int32
	script := func() core.Model {
		return wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "refund", Args: `{"order":42}`}), wefttest.Say("refunded"))
	}

	app, ts, stop := startApp(t, dir)
	serveAgents(t, app, digestA, refunds(script(), &refundedA))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
	parkedID := run["id"].(string)
	verA := agv(run)
	parked := waitRun(t, app, parkedID, sessions.StatusParked, sessions.StatusFailed)
	if parked.Status != sessions.StatusParked || len(parked.Pending) != 1 || parked.Pending[0].Tool != "refund" || refundedA.Load() != 0 {
		t.Fatalf("parked = %+v (refunded %d)", parked, refundedA.Load())
	}
	stop()

	// The new build: same agent definition, another digest.
	app, ts, _ = startApp(t, dir)
	modelB := script()
	serveAgents(t, app, digestB, refunds(modelB, &refundedB))
	code, vs := getJSON(t, ts.URL+"/v1/agents/refunds/versions")
	versions, _ := vs["versions"].([]any)
	if code != 200 || len(versions) != 2 {
		t.Fatalf("versions after the new build: %d %v", code, vs)
	}
	verB := versions[0].(map[string]any)["id"].(string)
	if verB == verA {
		t.Fatal("the new build did not make a new version")
	}
	if code, _ := postJSON(t, ts.URL+"/v1/agents/refunds/labels/prod", map[string]any{"version": verB}); code != 200 {
		t.Fatalf("promote B: %d", code)
	}

	res := decide(t, ts.URL, parkedID, "approve")
	if agv(res) != verA || res["resolved_via"] != registry.ViaPin || res["resume_of"] != parkedID || res["chain_id"] != parkedID {
		t.Fatalf("resume: %v", res)
	}
	resID := res["id"].(string)
	time.Sleep(300 * time.Millisecond) // claim loop polls; nothing serves A
	if r := waitRun(t, app, resID, sessions.StatusQueued, sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusQueued {
		t.Fatalf("the resume ran with no worker of its version: %+v", r)
	}

	// A new run takes prod (B) and runs on the new build.
	code, fresh := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 7"}})
	if code != 202 || agv(fresh) != verB || fresh["resolved_via"] != "label:prod" {
		t.Fatalf("new run: %d %v", code, fresh)
	}
	waitRun(t, app, fresh["id"].(string), sessions.StatusParked)

	// Build A comes back (a second executor on this node): the resume
	// runs there, on its pin, and the approved call runs.
	modelA := wefttest.Script(wefttest.Say("refunded"))
	if vsA := serveAgents(t, app, digestA, refunds(modelA, &refundedA)); len(vsA) != 1 || vsA[0].ID != verA {
		t.Fatalf("re-attached A = %+v", vsA)
	}
	done := waitRun(t, app, resID, sessions.StatusSucceeded, sessions.StatusFailed)
	if done.Status != sessions.StatusSucceeded || refundedA.Load() != 1 || refundedB.Load() != 0 {
		t.Fatalf("resume = %+v; refunded on A %d, on B %d", done, refundedA.Load(), refundedB.Load())
	}
	if got := strings.Join(runEvents(t, app, parkedID), ","); got != "run.queued,run.started,run.parked" {
		t.Errorf("parked run events = %s", got)
	}
	if got := strings.Join(runEvents(t, app, resID), ","); got != "run.queued,run.started,run.finished" {
		t.Errorf("resume events = %s", got)
	}
	if code, body := postJSON(t, ts.URL+"/v1/runs/"+parkedID+"/cancel", map[string]any{}); code != 409 || body["error"].(map[string]any)["code"] != "already_resumed" {
		t.Errorf("cancel of the resumed parked run: %d %v, want 409 already_resumed", code, body)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+parkedID+"/resume", map[string]any{}); code != 404 {
		t.Errorf("POST /resume: %d, want 404 (the route is gone: approvals resume a run)", code)
	}
}

// stubExec accepts every command and never answers again: a worker
// that went away (or a node that crashed) with the run in its hands.
type stubExec struct {
	reg        wire.Registration
	dispatched atomic.Int32
}

func newStub(name string) *stubExec {
	body := []byte(`{"weft":1,"agents":[{"name":"` + name + `"}]}`)
	return &stubExec{reg: wire.Registration{Placement: wire.PlacementRemote, Build: wire.Build{Digest: "sha256:5ab", WeftVersion: "v0.29.0"},
		Agents: []wire.AgentRegistration{{Name: name, Manifest: body, ManifestHash: registry.ManifestHash(body)}}}}
}

func (s *stubExec) Register(context.Context) (wire.Registration, error) { return s.reg, nil }
func (s *stubExec) Dispatch(_ context.Context, c wire.Command) (wire.Ack, error) {
	s.dispatched.Add(1)
	return wire.Ack{CommandID: c.CommandID, State: wire.AckAccepted}, nil
}
func (s *stubExec) Cancel(context.Context, wire.Cancel) error { return nil }
func (s *stubExec) Events(ctx context.Context) iter.Seq2[wire.Frame, error] {
	return func(func(wire.Frame, error) bool) { <-ctx.Done() }
}
func (s *stubExec) Steer(_ context.Context, st wire.Steer) (wire.Ack, error) {
	return wire.Ack{CommandID: st.CommandID, State: wire.AckRejected, Error: "stub"}, nil
}
func (s *stubExec) Drain(context.Context, time.Time) error { return nil }

// TestRestartClaimsAgain: close and reopen the kernel over one data
// dir. A run queued for a version nobody served is claimed and runs
// after the restart; a run that was in a (now gone) worker's hands is
// claimed again only once its lease expired, and is then marked lost,
// never sent twice.
func TestRestartClaimsAgain(t *testing.T) {
	dir := t.TempDir()
	ttl := leaseTTL(400 * time.Millisecond)
	app, ts, stop := startApp(t, dir, ttl)
	gone := newStub("slow")
	if _, err := app.attach(gone); err != nil {
		t.Fatal(err)
	}
	// "later" is registered (a pushed build) but nothing serves it yet.
	agentLater := core.New(wefttest.Script(wefttest.Say("ran after the restart")), core.Name("later"))
	m, err := core.Manifest(agentLater)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Registry().RegisterIn(context.Background(), tenant.Default(), digestB, wire.BuildBinary,
		[]registry.AgentSpec{{Name: "later", Manifest: m, ManifestHash: registry.ManifestHash(m)}}); err != nil {
		t.Fatal(err)
	}
	_, inHand := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "slow", "input": map[string]any{"prompt": "x"}})
	_, queued := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "later", "input": map[string]any{"prompt": "y"}})
	deadline := time.Now().Add(5 * time.Second)
	for gone.dispatched.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gone.dispatched.Load() != 1 {
		t.Fatal("the stub never got its command")
	}
	stop()

	app, _, _ = startApp(t, dir, ttl)
	back := newStub("slow") // the same version is served again
	if _, err := app.attach(back); err != nil {
		t.Fatal(err)
	}
	serveAgents(t, app, digestB, agentLater)
	if r := waitRun(t, app, queued["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded {
		t.Fatalf("the queued run after the restart = %+v", r)
	}
	lost := waitRun(t, app, inHand["id"].(string), sessions.StatusFailed, sessions.StatusSucceeded)
	if !strings.HasPrefix(lost.Error, sessions.ErrWorkerLost) || back.dispatched.Load() != 0 {
		t.Fatalf("the in-hand run = %+v; re-dispatched %d times", lost, back.dispatched.Load())
	}
	if got := strings.Join(runEvents(t, app, inHand["id"].(string)), ","); got != "run.queued,run.failed" {
		t.Errorf("lost run events = %s", got)
	}
}

// TestARunIsLostWithItsBuildGone: a node dies with one run in a worker's
// hands and one it had claimed and not yet handed over, and starts again
// without their build. The first is lost once its lease expires; the
// second, which no worker had, is back in the queue.
func TestARunIsLostWithItsBuildGone(t *testing.T) {
	dir := t.TempDir()
	ttl := leaseTTL(300 * time.Millisecond)
	app, ts, stop := startApp(t, dir, ttl)
	gone := newStub("slow")
	if _, err := app.attach(gone); err != nil {
		t.Fatal(err)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "slow", "input": map[string]any{"prompt": "x"}})
	id := run["id"].(string)
	for deadline := time.Now().Add(5 * time.Second); gone.dispatched.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stub never got its command")
		}
	}
	if err := app.control.InTx(context.Background(), func(tx store.Tx) error {
		return app.ledger.Started(tx, tenant.Default(), id)
	}); err != nil {
		t.Fatal(err)
	}
	stop()
	app, ts, stop = startApp(t, dir, Roles(RoleAPI))
	_, run = postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "slow", "input": map[string]any{"prompt": "y"}})
	claimed := run["id"].(string)
	var l queue.Lease // the first run's item may still be there to claim
	for got := ""; got != claimed; got, _ = sessions.ItemRunID(l.Payload) {
		var err error
		if l, err = app.queue.Claim(context.Background(), queue.ClaimFilter{Owner: "died", TTL: 300 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}
	}
	stop()

	app, _, _ = startApp(t, dir, ttl)
	if lost := waitRun(t, app, id, sessions.StatusFailed); !strings.HasPrefix(lost.Error, sessions.ErrWorkerLost) {
		t.Errorf("the run in hand = %+v", lost)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		it, err := app.queue.Get(context.Background(), tenant.Default(), l.ID)
		if err == nil && it.Status == queue.StatusReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the claimed run's item = %+v, %v; want it ready again", it, err)
		}
	}
	if r := waitRun(t, app, claimed, sessions.StatusQueued); r.Error != "" {
		t.Errorf("the claimed run = %+v", r)
	}
}

// A run the ledger admitted and no worker took (no trace names it yet)
// is still a row where runs are listed, with its true state; so is its
// own document, and it leaves the list's queued word once cancelled.
func TestQueuedRunIsListed(t *testing.T) {
	// The first node registers the agent; the second serves the API
	// only, so what it admits waits.
	dir := t.TempDir()
	app, _, stop := startApp(t, dir)
	serveAgents(t, app, digestA, core.New(wefttest.Script(), core.Name("support")))
	stop()
	_, ts, _ := startApp(t, dir, Roles(RoleAPI))
	code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "input": map[string]any{"prompt": "are you there?"}})
	if code != 202 {
		t.Fatalf("admit: %d %v", code, run)
	}
	id := run["id"].(string)
	for _, path := range []string{"/v1/runs", "/v1/runs?status=queued", "/v1/runs?chains=1&agent=support"} {
		code, page := getJSON(t, ts.URL+path)
		rows, _ := page["runs"].([]any)
		if code != 200 || len(rows) != 1 || page["total"].(float64) != 1 {
			t.Fatalf("GET %s: %d %v", path, code, page)
		}
		row := rows[0].(map[string]any)
		if row["id"] != id || row["status"] != "queued" || row["ledger_only"] != true || row["prompt_preview"] != "are you there?" ||
			row["resolved_via"] != registry.ViaLatest || row["placement"] != wire.PlacementLocal ||
			row["agent_version"].(map[string]any)["number"].(float64) != 1 {
			t.Errorf("GET %s row = %v", path, row)
		}
	}
	if code, page := getJSON(t, ts.URL+"/v1/runs?status=running"); code != 200 || len(page["runs"].([]any)) != 0 {
		t.Errorf("status=running: %d %v", code, page)
	}
	if code, doc := getJSON(t, ts.URL+"/v1/runs/"+id); code != 200 || doc["status"] != "queued" || doc["children"] == nil {
		t.Errorf("GET the queued run: %d %v", code, doc)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", map[string]any{}); code != 202 {
		t.Fatalf("cancel: %d", code)
	}
	if code, page := getJSON(t, ts.URL+"/v1/runs?status=queued"); code != 200 || len(page["runs"].([]any)) != 0 {
		t.Errorf("after the cancel, queued: %d %v", code, page)
	}
	if code, doc := getJSON(t, ts.URL+"/v1/runs/"+id); code != 200 || doc["status"] != "cancelled" {
		t.Errorf("GET the cancelled run: %d %v", code, doc)
	}
	if code, page := getJSON(t, ts.URL+"/v1/runs?status=bogus"); code != 400 {
		t.Errorf("a bogus status: %d %v", code, page)
	}
}

// The approvals routes over HTTP: the codes a client branches on.
func TestApprovalRoutes(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	var refunded atomic.Int32
	model := wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "refund", Args: `{"order":42}`}), wefttest.Say("refunded"))
	serveAgents(t, app, digestA, refunds(model, &refunded))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
	waitRun(t, app, run["id"].(string), sessions.StatusParked)
	code, inbox := getJSON(t, ts.URL+"/v1/approvals?status=pending&tool=refund")
	items, _ := inbox["approvals"].([]any)
	if code != 200 || len(items) != 1 || inbox["pending"].(float64) != 1 {
		t.Fatalf("GET /v1/approvals: %d %v", code, inbox)
	}
	a := items[0].(map[string]any)
	// The ledger knows of the park before the trace store has the
	// run's end (here it never gets one): the run still reads waiting,
	// with the wait and what the ack reported, never an empty chain.
	if code, doc := getJSON(t, ts.URL+"/v1/runs/"+run["id"].(string)); code != 200 || doc["status"] != "waiting" {
		t.Errorf("the parked run: %d %v", code, doc)
	} else {
		chain, _ := doc["chain"].(map[string]any)
		waits, _ := chain["waits"].([]any)
		usage, _ := doc["usage"].(map[string]any)
		if len(waits) != 1 || waits[0].(map[string]any)["from"] == nil || len(waits[0].(map[string]any)["approvals"].([]any)) != 1 ||
			waits[0].(map[string]any)["to"] != nil || usage["output_tokens"].(float64) != 5 {
			t.Errorf("the parked run's chain = %v, usage %v", chain, usage)
		}
	}
	// A run in hand is not deleted: cancel it first.
	if code, body := call(t, "DELETE", ts.URL+"/v1/runs/"+run["id"].(string), bootstrap, "", nil); code != 409 || !strings.Contains(body, `"run_active"`) {
		t.Errorf("delete of a waiting run: %d %s", code, body)
	}
	url := ts.URL + "/v1/approvals/" + a["id"].(string)
	if a["run_id"] != run["id"] || a["object"] != "approval" || a["args"].(map[string]any)["order"].(float64) != 42 {
		t.Errorf("approval = %v", a)
	}
	errCode := func(body map[string]any) any { e, _ := body["error"].(map[string]any); return e["code"] }
	if code, body := postJSON(t, url+"/decision", map[string]any{"decision": "approve", "args_sha256": "abc"}); code != 409 || errCode(body) != "args_changed" {
		t.Errorf("another hash: %d %v", code, body)
	}
	if code, body := postJSON(t, url+"/decision", map[string]any{"decision": "maybe", "args_sha256": a["args_sha256"]}); code != 400 {
		t.Errorf("a bad decision: %d %v", code, body)
	}
	if code, _ := getJSON(t, ts.URL+"/v1/approvals/appr_nope"); code != 404 {
		t.Errorf("an unknown approval: %d", code)
	}
	if code, _ := getJSON(t, ts.URL+"/v1/approvals?status=bogus"); code != 400 {
		t.Errorf("a bogus status: %d", code)
	}
	code, decided := postJSON(t, url+"/decision", map[string]any{"decision": "approve", "reason": "ok", "args_sha256": a["args_sha256"]})
	if code != 200 || decided["status"] != "approved" || decided["resumed_by"] == nil || decided["actor"].(map[string]any)["kind"] != "key" {
		t.Fatalf("decide: %d %v", code, decided)
	}
	if code, again := postJSON(t, url+"/decision", map[string]any{"decision": "approve", "reason": "ok", "args_sha256": a["args_sha256"]}); code != 200 || again["decided_at"] != decided["decided_at"] {
		t.Errorf("the same answer again: %d %v", code, again)
	}
	if code, body := postJSON(t, url+"/decision", map[string]any{"decision": "approve", "args_sha256": a["args_sha256"]}); code != 409 || errCode(body) != "not_pending" {
		t.Errorf("the same decision with another reason: %d %v", code, body)
	}
	if code, body := postJSON(t, url+"/decision", map[string]any{"decision": "deny", "args_sha256": a["args_sha256"]}); code != 409 || errCode(body) != "not_pending" {
		t.Errorf("another decision: %d %v", code, body)
	}
	if done := waitRun(t, app, decided["resumed_by"].(string), sessions.StatusSucceeded, sessions.StatusFailed); done.Status != sessions.StatusSucceeded || refunded.Load() != 1 {
		t.Errorf("the resume = %+v, refunded %d", done, refunded.Load())
	}
	if got := runEvents(t, app, run["id"].(string)); !strings.Contains(strings.Join(got, ","), "run.parked") {
		t.Errorf("events = %v", got)
	}
	// Deleting either run of the chain removes the whole logical run:
	// both ledger rows and the approval, audited.
	code, body := call(t, "DELETE", ts.URL+"/v1/runs/"+decided["resumed_by"].(string), bootstrap, "", nil)
	var del struct {
		RunIDs     []string `json:"run_ids"`
		LedgerRuns int      `json:"ledger_runs"`
		Approvals  int      `json:"approvals"`
	}
	if err := json.Unmarshal([]byte(body), &del); code != 200 || err != nil || len(del.RunIDs) != 2 || del.RunIDs[0] != run["id"] || del.LedgerRuns != 2 || del.Approvals != 1 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if code, page := getJSON(t, ts.URL+"/v1/runs?all=1"); code != 200 || len(page["runs"].([]any)) != 0 {
		t.Errorf("after the delete, runs: %d %v", code, page)
	}
	if code, page := getJSON(t, ts.URL+"/v1/approvals"); code != 200 || page["total"].(float64) != 0 {
		t.Errorf("after the delete, approvals: %d %v", code, page)
	}
	if code, _ := getJSON(t, ts.URL+"/v1/runs/"+run["id"].(string)+"/status"); code != 404 {
		t.Errorf("the deleted run's status: %d", code)
	}
	if code, _ := call(t, "DELETE", ts.URL+"/v1/runs/"+run["id"].(string), bootstrap, "", nil); code != 404 {
		t.Errorf("a second delete: %d", code)
	}
	var n int
	if err := app.control.Read(context.Background(), func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT COUNT(*) FROM events WHERE type = 'run.deleted' AND audited = 1`).Scan(&n)
	}); err != nil || n != 1 {
		t.Errorf("run.deleted events = %d (%v)", n, err)
	}
}

// A run that parks twice is one chain of three runs with two waits,
// each with its approval and who decided, from either end of the chain.
func TestChainWithTwoWaits(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	gated := func(name string) *core.ToolDef {
		return core.Tool(name, "Needs a person.", func(_ context.Context, in orderIn) (string, error) { return "done", nil }, core.RequireApproval())
	}
	model := wefttest.Script(
		wefttest.ToolCalls(wefttest.Call{ID: "c1", Name: "refund", Args: `{"order":7}`}),
		wefttest.ToolCalls(wefttest.Call{ID: "c2", Name: "close", Args: `{"order":7}`}),
		wefttest.Say("refunded and closed"))
	serveAgents(t, app, digestA, core.New(model, core.Name("refunds"), gated("refund"), gated("close")))
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 7 and close"}})
	id := run["id"].(string)
	for _, tool := range []string{"refund", "close"} {
		waitRun(t, app, id, sessions.StatusParked)
		_, inbox := getJSON(t, ts.URL+"/v1/approvals?status=pending")
		a := inbox["approvals"].([]any)[0].(map[string]any)
		if a["tool"] != tool || a["run_id"] != id {
			t.Fatalf("pending = %v, want %s on %s", a, tool, id)
		}
		code, decided := postJSON(t, ts.URL+"/v1/approvals/"+a["id"].(string)+"/decision", map[string]any{"decision": "approve", "args_sha256": a["args_sha256"]})
		if code != 200 {
			t.Fatalf("decide %s: %d %v", tool, code, decided)
		}
		id = decided["resumed_by"].(string)
	}
	waitRun(t, app, id, sessions.StatusSucceeded)
	for _, of := range []string{run["id"].(string), id} {
		code, doc := getJSON(t, ts.URL+"/v1/runs/"+of)
		chain, _ := doc["chain"].(map[string]any)
		runs, _ := chain["runs"].([]any)
		waits, _ := chain["waits"].([]any)
		if code != 200 || len(runs) != 3 || len(waits) != 2 || chain["status"] != "succeeded" || runs[0].(map[string]any)["id"] != run["id"] {
			t.Fatalf("chain of %s: %d %v", of, code, chain)
		}
		for i, tool := range []string{"refund", "close"} {
			w := waits[i].(map[string]any)
			a := w["approvals"].([]any)[0].(map[string]any)
			if a["tool"] != tool || a["status"] != "approved" || w["decided_by"].([]any)[0].(map[string]any)["kind"] != "key" || w["resumed_by"] == nil {
				t.Errorf("wait %d of %s = %v", i, of, w)
			}
		}
	}
	// One row for the three runs: the list's default is the logical
	// run. Nothing exports here, so the three runs' starts are written
	// to the trace store as a worker's exporter would (each resume
	// naming the run it resumes); chains=0 lists the three.
	chainIDs := []string{run["id"].(string)}
	for at := run["id"].(string); ; {
		next, _ := app.Ledger().Get(context.Background(), tenant.Default(), at)
		if next.ResumedBy == "" {
			break
		}
		chainIDs, at = append(chainIDs, next.ResumedBy), next.ResumedBy
	}
	var recs []obsdb.Record
	for i, rid := range chainIDs {
		attrs := map[string]any{"weft.record": "event", "weft.run.id": rid, "weft.event.type": "run_start", "weft.event.pos": int64(0),
			"gen_ai.agent.name": "refunds"}
		if i > 0 {
			attrs["weft.resumed_from"] = chainIDs[i-1]
		}
		recs = append(recs, obsdb.Record{Time: time.Now().Add(time.Duration(i) * time.Millisecond), EventName: "weft.event",
			TraceID: fmt.Sprintf("%032x", i+1), SpanID: "0102030405060708", Severity: 9, Body: `{"type":"run_start","id":"` + rid + `"}`,
			Service: "refunds", Attrs: attrs, Resource: map[string]any{"service.name": "refunds"}})
	}
	if err := app.Traces().Write(context.Background(), obsdb.Batch{Records: recs}); err != nil {
		t.Fatal(err)
	}
	code, page := getJSON(t, ts.URL+"/v1/runs")
	rows, _ := page["runs"].([]any)
	if code != 200 || len(rows) != 1 {
		t.Fatalf("logical runs: %d %v, want one row for the three runs", code, page)
	}
	row := rows[0].(map[string]any)
	chain, _ := row["chain"].(map[string]any)
	if row["id"] != run["id"] || len(chain["runs"].([]any)) != 3 || row["status"] != "succeeded" {
		t.Errorf("the chain's row = %v", row)
	}
	if _, raw := getJSON(t, ts.URL+"/v1/runs?chains=0"); len(raw["runs"].([]any)) != 3 {
		t.Errorf("chains=0: %v, want the three runs", raw)
	}
}

// POST /v1/runs with session_id makes the run the session's next turn,
// and a session's runs the trace store never saw (queued) are still
// its runs: deleting the session refuses while they wait and removes
// them once they have ended.
func TestSessionTurnsAndDeleteOfQueuedRuns(t *testing.T) {
	dir := t.TempDir()
	app, _, stop := startApp(t, dir)
	serveAgents(t, app, digestA, core.New(wefttest.Script(), core.Name("support")))
	stop()
	_, ts, _ := startApp(t, dir, Roles(RoleAPI)) // no scheduler: what is admitted waits
	var ids []string
	for turn := 1; turn <= 2; turn++ {
		code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "ses_a%b_c", "input": map[string]any{"prompt": "hi"},
			"metadata": map[string]string{"plan": "pro"}})
		md, _ := run["metadata"].(map[string]any)
		if code != 202 || md["weft.session.id"] != "ses_a%b_c" || md["weft.turn"] != fmt.Sprint(turn) || md["plan"] != "pro" {
			t.Fatalf("turn %d: %d %v", turn, code, run)
		}
		ids = append(ids, run["id"].(string))
		// The next turn waits for this one: it is queued (the ledger
		// knows; the trace store cannot), so a turn now is refused.
		code, busy := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "ses_a%b_c", "input": map[string]any{"prompt": "again"}})
		if e, _ := busy["error"].(map[string]any); code != 409 || e["code"] != "session_busy" {
			t.Fatalf("a turn while turn %d is queued: %d %v, want 409 session_busy", turn, code, busy)
		}
		if turn == 1 {
			if code, _ := postJSON(t, ts.URL+"/v1/runs/"+ids[0]+"/cancel", map[string]any{}); code != 202 {
				t.Fatalf("cancel turn 1: %d", code)
			}
		}
	}
	// Another session whose id the first one's is a LIKE pattern of.
	if code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "ses_aXb_c", "input": map[string]any{"prompt": "hi"}}); code != 202 ||
		run["metadata"].(map[string]any)["weft.turn"] != "1" {
		t.Fatalf("the other session's first turn: %d %v", code, run)
	}
	if code, body := call(t, "DELETE", ts.URL+"/v1/sessions/ses_a%25b_c", bootstrap, "", nil); code != 409 || !strings.Contains(body, `"run_active"`) {
		t.Errorf("deleting a session with queued runs: %d %s", code, body)
	}
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+ids[1]+"/cancel", map[string]any{}); code != 202 {
		t.Fatalf("cancel turn 2: %d", code)
	}
	code, body := call(t, "DELETE", ts.URL+"/v1/sessions/ses_a%25b_c", bootstrap, "", nil)
	var del struct {
		RunIDs     []string `json:"run_ids"`
		LedgerRuns int      `json:"ledger_runs"`
	}
	if err := json.Unmarshal([]byte(body), &del); code != 200 || err != nil || del.LedgerRuns != 2 || len(del.RunIDs) != 2 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if code, _ := getJSON(t, ts.URL+"/v1/runs/"+ids[0]+"/status"); code != 404 {
		t.Errorf("a deleted run's status: %d", code)
	}
	if code, page := getJSON(t, ts.URL+"/v1/runs?status=queued"); code != 200 || len(page["runs"].([]any)) != 1 {
		t.Errorf("the other session's run should still wait: %d %v", code, page)
	}
	if code, _ := call(t, "DELETE", ts.URL+"/v1/sessions/ses_nope", bootstrap, "", nil); code != 404 {
		t.Errorf("an unknown session: %d", code)
	}
}

// apiNode registers the support agent on a first node, then serves the
// API alone over the same data: what it admits waits in the queue.
func apiNode(t *testing.T) (*App, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	app, _, stop := startApp(t, dir)
	serveAgents(t, app, digestA, core.New(wefttest.Script(), core.Name("support")))
	stop()
	app, ts, _ := startApp(t, dir, Roles(RoleAPI))
	return app, ts
}

// tenantKey mints a secret key of a tenant.
func tenantKey(t *testing.T, app *App, tenantID string) string {
	t.Helper()
	sc, err := tenant.NewScope(tenant.DefaultProject, tenant.DefaultEnv, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := app.Keys().Mint(context.Background(), sc, keys.Secret, tenantID, events.Actor{Kind: "test", ID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// A project-level key reads every tenant's ledger runs (as it reads
// their events); a tenant's key reads its own and no other's.
func TestProjectKeyReadsTenantRuns(t *testing.T) {
	app, ts := apiNode(t)
	acme, other := tenantKey(t, app, "ten_acme"), tenantKey(t, app, "ten_other")
	b, _ := json.Marshal(map[string]any{"agent": "support", "input": map[string]any{"prompt": "acme here"}})
	code, body := call(t, "POST", ts.URL+"/v1/runs", acme, "application/json", b)
	var run map[string]any
	if json.Unmarshal([]byte(body), &run) != nil || code != 202 || run["tenant_id"] != "ten_acme" {
		t.Fatalf("admit as acme: %d %s", code, body)
	}
	list := func(key string) []any {
		code, body := call(t, "GET", ts.URL+"/v1/runs", key, "", nil)
		var page struct {
			Runs []any `json:"runs"`
		}
		if json.Unmarshal([]byte(body), &page) != nil || code != 200 {
			t.Fatalf("list: %d %s", code, body)
		}
		return page.Runs
	}
	if rows := list(bootstrap); len(rows) != 1 || rows[0].(map[string]any)["id"] != run["id"] {
		t.Errorf("the project key's list = %v, want acme's queued run", rows)
	}
	if rows := list(acme); len(rows) != 1 {
		t.Errorf("acme's list = %v", rows)
	}
	if rows := list(other); len(rows) != 0 {
		t.Errorf("another tenant's list = %v, want none of acme's", rows)
	}
	if code, _ := call(t, "GET", ts.URL+"/v1/runs/"+run["id"].(string)+"/status", bootstrap, "", nil); code != 200 {
		t.Errorf("the project key's status of acme's run: %d", code)
	}
}

// Queued runs page honestly — limit honoured, a cursor, the count.
func TestQueuedListIsPaged(t *testing.T) {
	_, ts := apiNode(t)
	for i := range 150 {
		if code, _ := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "input": map[string]any{"prompt": fmt.Sprint(i)}}); code != 202 {
			t.Fatal(code)
		}
	}
	for _, path := range []string{"/v1/runs?status=queued&limit=10", "/v1/runs?limit=10", "/v1/runs?limit=10&oldest=1"} {
		_, page := getJSON(t, ts.URL+path)
		if rows := page["runs"].([]any); len(rows) != 10 || page["total"] != float64(150) || page["next_before"] == nil {
			t.Errorf("GET %s: %d rows, total %v, next_before %v; want 10 of 150 and a cursor", path, len(rows), page["total"], page["next_before"])
		}
	}
	seen := map[string]bool{}
	for path := "/v1/runs?limit=40"; ; {
		_, page := getJSON(t, ts.URL+path)
		for _, r := range page["runs"].([]any) {
			seen[r.(map[string]any)["id"].(string)] = true
		}
		next, _ := page["next_before"].(string)
		if next == "" {
			break
		}
		path = "/v1/runs?limit=40&before=" + next + "&before_id=" + page["next_before_id"].(string)
	}
	if len(seen) != 150 {
		t.Errorf("paged through %d queued runs, want 150", len(seen))
	}
}

// A deleted turn's number is never reused.
func TestTurnNumberNotReusedAfterDelete(t *testing.T) {
	_, ts := apiNode(t)
	var ids []string
	msg := map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi"}}}}}
	for range 2 {
		_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "s1", "input": msg})
		if run["id"] == nil {
			t.Fatalf("admit: %v", run)
		}
		ids = append(ids, run["id"].(string))
		postJSON(t, ts.URL+"/v1/runs/"+run["id"].(string)+"/cancel", map[string]any{})
	}
	if code, body := call(t, "DELETE", ts.URL+"/v1/runs/"+ids[0], bootstrap, "", nil); code != 200 {
		t.Fatalf("delete turn 1: %d %s", code, body)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "session_id": "s1", "input": map[string]any{"prompt": "third"}})
	if md, _ := run["metadata"].(map[string]any); md["weft.turn"] != "3" {
		t.Errorf("the third turn is numbered %v (%v); turn 2 (%s) still holds 2", md["weft.turn"], run, ids[1])
	}
}

// A tenant's key cannot delete a run another tenant (here the project)
// holds, though the trace store, not tenant-scoped yet, has its rows.
func TestTenantCannotDeleteAnotherTenantsRun(t *testing.T) {
	app, ts := apiNode(t)
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "support", "input": map[string]any{"prompt": "project secret"}})
	id := run["id"].(string)
	postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", map[string]any{})
	attrs := map[string]any{"weft.record": "event", "weft.run.id": id, "weft.event.type": "run_start", "weft.event.pos": int64(0), "gen_ai.agent.name": "support"}
	if err := app.Traces().Write(context.Background(), obsdb.Batch{Records: []obsdb.Record{{Time: time.Now(), EventName: "weft.event",
		TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "0102030405060708", Severity: 9, Body: `{"type":"run_start","id":"` + id + `"}`,
		Service: "support", Attrs: attrs, Resource: map[string]any{"service.name": "support"}}}}); err != nil {
		t.Fatal(err)
	}
	acme := tenantKey(t, app, "ten_acme")
	if code, body := call(t, "DELETE", ts.URL+"/v1/runs/"+id, acme, "", nil); code != 404 {
		t.Errorf("acme deletes the project's run: %d %s", code, body)
	}
	if code, _ := call(t, "GET", ts.URL+"/v1/runs/"+id+"/status", bootstrap, "", nil); code != 200 {
		t.Errorf("the project's run after acme's delete: %d", code)
	}
}

// eventsOf is every event of a tenant's scope, oldest first.
func eventsOf(t *testing.T, app *App, tenantID string) []events.Event {
	t.Helper()
	sc, err := tenant.NewScope(tenant.DefaultProject, tenant.DefaultEnv, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := app.Events().List(context.Background(), events.ForScope(sc, false), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// A project-level key acts on a tenant's run it can see — cancels a
// queued one, decides a parked one's approval — and every change is
// the tenant's (its events under the run's tenant, the actor the
// project's key); a tenant's key gets 404 on another tenant's run and
// approval, reading or writing.
func TestProjectKeyActsOnTenantRuns(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	var refunded atomic.Int32
	// Two runs one after the other: the first parks and its resume
	// answers, the second parks.
	park := wefttest.ToolCalls(wefttest.Call{Name: "refund", Args: `{"order":42}`})
	model := wefttest.Script(park, wefttest.Say("refunded"), park)
	serveAgents(t, app, digestA, refunds(model, &refunded))
	acme, other := tenantKey(t, app, "ten_acme"), tenantKey(t, app, "ten_other")
	admit := func(key string) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
		code, body := call(t, "POST", ts.URL+"/v1/runs", key, "application/json", b)
		var run map[string]any
		if json.Unmarshal([]byte(body), &run) != nil || code != 202 {
			t.Fatalf("admit: %d %s", code, body)
		}
		return run
	}
	acmeScope, _ := tenant.NewScope(tenant.DefaultProject, tenant.DefaultEnv, "ten_acme")
	parked := func(id string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			r, err := app.Ledger().Get(context.Background(), acmeScope, id)
			if err == nil && r.Status == sessions.StatusParked {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("acme's run did not park: %+v %v", r, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	run := admit(acme)
	id := run["id"].(string)
	parked(id)
	// Another tenant: 404 on acme's run and approval, read or write.
	code, inbox := getJSON(t, ts.URL+"/v1/approvals?status=pending&run="+id)
	apps, _ := inbox["approvals"].([]any)
	if code != 200 || len(apps) != 1 {
		t.Fatalf("the project key's inbox: %d %v", code, inbox)
	}
	a := apps[0].(map[string]any)
	decision, _ := json.Marshal(map[string]any{"decision": "approve", "args_sha256": a["args_sha256"]})
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/runs/" + id + "/status"},
		{"POST", "/v1/runs/" + id + "/cancel"},
		{"GET", "/v1/approvals/" + a["id"].(string)},
		{"POST", "/v1/approvals/" + a["id"].(string) + "/decision"},
		{"DELETE", "/v1/runs/" + id},
	} {
		var body []byte
		if strings.HasSuffix(c.path, "/decision") {
			body = decision
		}
		if code, resp := call(t, c.method, ts.URL+c.path, other, "application/json", body); code != 404 {
			t.Errorf("another tenant: %s %s = %d %s, want 404", c.method, c.path, code, resp)
		}
	}
	// The project key decides acme's approval: the run resumes under acme.
	code, body := call(t, "POST", ts.URL+"/v1/approvals/"+a["id"].(string)+"/decision", bootstrap, "application/json", decision)
	var decided map[string]any
	if json.Unmarshal([]byte(body), &decided) != nil || code != 200 || decided["resumed_by"] == nil {
		t.Fatalf("the project key decides acme's approval: %d %s", code, body)
	}
	resumed, err := app.Ledger().Get(context.Background(), acmeScope, decided["resumed_by"].(string))
	if err != nil || resumed.TenantID != "ten_acme" {
		t.Fatalf("the resume = %+v, %v; want acme's", resumed, err)
	}
	if done := waitRun(t, app, resumed.ID, sessions.StatusSucceeded, sessions.StatusFailed); done.Status != sessions.StatusSucceeded {
		t.Fatalf("acme's resume = %+v", done)
	}
	// And cancels another acme run waiting on a person.
	queued := admit(acme)
	parked(queued["id"].(string))
	if code, body := call(t, "POST", ts.URL+"/v1/runs/"+queued["id"].(string)+"/cancel", bootstrap, "application/json", nil); code != 202 {
		t.Fatalf("the project key cancels acme's run: %d %s", code, body)
	}
	// And deletes it, audited.
	if code, body := call(t, "DELETE", ts.URL+"/v1/runs/"+queued["id"].(string), bootstrap, "", nil); code != 200 {
		t.Fatalf("the project key deletes acme's run: %d %s", code, body)
	}
	// Every change is acme's, by the project's key.
	var decidedEv, cancelledEv, deletedEv *events.Event
	evs := eventsOf(t, app, "ten_acme")
	for i, e := range evs {
		switch {
		case e.Type == events.ApprovalDecided && e.ResourceID == a["id"]:
			decidedEv = &evs[i]
		case e.Type == events.RunCancelled && e.ResourceID == queued["id"]:
			cancelledEv = &evs[i]
		case e.Type == events.RunDeleted && e.ResourceID == queued["id"]:
			deletedEv = &evs[i]
		}
	}
	if deletedEv == nil || !deletedEv.Audited || deletedEv.Actor.Kind != "key" {
		t.Errorf("run.deleted = %+v, want acme's, audited, by the project key", deletedEv)
	}
	if decidedEv == nil || decidedEv.Actor.Kind != "key" || decidedEv.TenantID != "ten_acme" {
		t.Errorf("approval.decided = %+v, want acme's, by the project key", decidedEv)
	}
	if cancelledEv == nil || cancelledEv.Actor.Kind != "key" || cancelledEv.TenantID != "ten_acme" {
		t.Errorf("run.cancelled = %+v, want acme's, by the project key", cancelledEv)
	}
	for _, e := range eventsOf(t, app, tenant.ProjectTenant) {
		if e.ResourceID == id || e.ResourceID == a["id"] || e.ResourceID == queued["id"] {
			t.Errorf("an event of acme's run under the project tenant: %+v", e)
		}
	}
}
