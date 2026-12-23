package weftbase

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/tenant"
)

// Local builds end to end (plan §9 step 6): a real child process built
// from a fixture agent (worker/local/testdata/refunds, wefttest scripted
// models) runs what the node dispatches; a run
// parked on build A survives a new build B and a restart, and resumes
// on A's child (started again from the build store); work admitted on
// a node without a scheduler is reclaimed by the next node.

var (
	fixtureOnce sync.Once
	fixtureDir  string
	fixtureBins map[string]string
	fixtureErr  error
)

// TestMain removes the fixture's binaries (some 45 MB) when the tests
// are done.
func TestMain(m *testing.M) {
	code := m.Run()
	if fixtureDir != "" {
		_ = os.RemoveAll(fixtureDir)
	}
	os.Exit(code)
}

// fixture builds the refunds fixture as build tag ("A", "B"): two tags
// are two digests of one agent definition.
func fixture(t *testing.T, tag string) string {
	t.Helper()
	fixtureOnce.Do(func() {
		dir, err := os.MkdirTemp("", "wb-fixture")
		fixtureDir = dir
		if err != nil {
			fixtureErr = err
			return
		}
		fixtureBins = map[string]string{}
		gobin, err := exec.LookPath("go")
		if err != nil {
			fixtureErr = fmt.Errorf("the go tool builds the fixture: %w", err)
			return
		}
		for _, tg := range []string{"A", "B"} {
			out := filepath.Join(dir, "refunds-"+tg)
			cmd := exec.Command(gobin, "build", "-o", out, "-ldflags", "-X main.build="+tg, "./worker/local/testdata/refunds")
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
			if b, err := cmd.CombinedOutput(); err != nil {
				fixtureErr = fmt.Errorf("building the fixture: %v\n%s", err, b)
				return
			}
			fixtureBins[tg] = out
		}
	})
	if fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	return fixtureBins[tag]
}

func refundLog(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func TestParkedLocalRunSurvivesANewBuild(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(t.TempDir(), "refunds.log")
	// A build restored from the build store runs with the node's
	// environment only (per-build env is the deployment object's, later):
	// the log path rides the node's.
	t.Setenv("REFUND_LOG", log)
	quiet := LocalOutput(io.Discard)

	// Node 1 runs build A as a local child; a refund parks on it.
	app, ts, stop := startApp(t, dir)
	vsA, err := app.Local(fixture(t, "A"), quiet)
	if err != nil || len(vsA) != 1 || vsA[0].Agent != "refunds" {
		t.Fatalf("Local(A) = %+v, %v", vsA, err)
	}
	verA := vsA[0].ID
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 42"}})
	parkedID := run["id"].(string)
	parked := waitRun(t, app, parkedID, sessions.StatusParked, sessions.StatusFailed)
	if parked.Status != sessions.StatusParked || parked.AgentVersion != verA || len(parked.Pending) != 1 || parked.Pending[0].Tool != "refund" {
		t.Fatalf("parked = %+v", parked)
	}
	stop()

	// Node 2 serves the API only: what it admits waits in the queue.
	app, ts, stop = startApp(t, dir, Roles(RoleAPI))
	res := decide(t, ts.URL, parkedID, "approve")
	if agv(res) != verA || res["resolved_via"] != registry.ViaPin {
		t.Fatalf("resume: %v", res)
	}
	resID := res["id"].(string)
	_, hello := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "hello"}})
	helloID := hello["id"].(string)
	if _, err := app.Local(fixture(t, "A")); err == nil {
		t.Error("an api-only node ran a local build")
	}
	stop()

	// Node 3: a new build B of the same agent is deployed and promoted.
	// A is restored from the build store without starting; the work
	// node 2 admitted is reclaimed and runs on A, its pin.
	app, ts, _ = startApp(t, dir)
	vsB, err := app.Local(fixture(t, "B"), quiet)
	if err != nil || len(vsB) != 1 {
		t.Fatalf("Local(B) = %+v, %v", vsB, err)
	}
	verB := vsB[0].ID
	if verB == verA || vsB[0].ManifestHash != vsA[0].ManifestHash || vsB[0].BuildDigest == vsA[0].BuildDigest {
		t.Fatalf("B = %+v, A = %+v: want one manifest, two builds, two versions", vsB[0], vsA[0])
	}
	if code, _ := postJSON(t, ts.URL+"/v1/agents/refunds/labels/prod", map[string]any{"version": verB}); code != 200 {
		t.Fatalf("promote B: %d", code)
	}
	done := waitRun(t, app, resID, sessions.StatusSucceeded, sessions.StatusFailed)
	if done.Status != sessions.StatusSucceeded || done.AgentVersion != verA || done.ResumeOf != parkedID {
		t.Fatalf("resume = %+v", done)
	}
	if h := waitRun(t, app, helloID, sessions.StatusSucceeded, sessions.StatusFailed); h.Status != sessions.StatusSucceeded || h.AgentVersion != verA {
		t.Fatalf("the reclaimed run = %+v", h)
	}
	if got := refundLog(t, log); !slices.Equal(got, []string{"A", "42"}) {
		t.Fatalf("refund log = %v, want the refund on A", got)
	}

	// A new run takes prod: B's child.
	code, fresh := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "refund 7"}})
	if code != 202 || agv(fresh) != verB || fresh["resolved_via"] != "label:prod" {
		t.Fatalf("new run: %d %v", code, fresh)
	}
	p7 := waitRun(t, app, fresh["id"].(string), sessions.StatusParked)
	r7 := decide(t, ts.URL, p7.ID, "approve")
	if d := waitRun(t, app, r7["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); d.Status != sessions.StatusSucceeded || d.AgentVersion != verB {
		t.Fatalf("B's resume = %+v", d)
	}
	if got := refundLog(t, log); !slices.Equal(got, []string{"A", "42", "B", "7"}) {
		t.Fatalf("refund log = %v", got)
	}
	assertEveryRunHasAVersion(t, app)
}

// TestALocalBuildEndToEnd: what a run can be asked for reaches the
// child (cancel, steer), and a crash of it loses its run and nothing
// more.
func TestALocalBuildEndToEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir())
	if _, err := app.Local(fixture(t, "A"), LocalOutput(io.Discard)); err != nil {
		t.Fatal(err)
	}
	if ws := app.hub.Router().Workers(); len(ws) != 1 || ws[0].Registration.Placement != wire.PlacementLocal {
		t.Fatalf("workers = %+v", ws)
	}
	_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "hello"}})
	if r := waitRun(t, app, run["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded {
		t.Fatalf("run = %+v", r)
	}
	_, slow := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "wait"}})
	id := slow["id"].(string)
	waitRun(t, app, id, sessions.StatusRunning)
	msg := map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "and be quick"}}}
	if code, body := postJSON(t, ts.URL+"/v1/runs/"+id+"/steer", map[string]any{"messages": []any{msg}}); code != 202 {
		t.Fatalf("steer a local run: %d %v", code, body)
	}
	waitRun(t, app, id, sessions.StatusSucceeded)
	_, slow = postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "wait"}})
	id = slow["id"].(string)
	waitRun(t, app, id, sessions.StatusRunning)
	if code, _ := postJSON(t, ts.URL+"/v1/runs/"+id+"/cancel", map[string]any{}); code != 202 {
		t.Fatalf("cancel a local run: %d", code)
	}
	if r := waitRun(t, app, id, sessions.StatusCancelled, sessions.StatusSucceeded); r.Status == sessions.StatusCancelled && r.CancelCause != wire.CauseUser {
		t.Fatalf("canceled = %+v", r)
	}
	// A crash ends the child's run worker_lost and writes
	// worker.disconnected; the build restarts and serves again.
	_, crash := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "crash"}})
	lost := waitRun(t, app, crash["id"].(string), sessions.StatusFailed, sessions.StatusSucceeded)
	if !strings.HasPrefix(lost.Error, sessions.ErrWorkerLost) {
		t.Fatalf("crashed = %+v", lost)
	}
	_, again := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "hello"}})
	if r := waitRun(t, app, again["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded {
		t.Fatalf("after the restart = %+v", r)
	}
	var n int
	if err := app.control.Read(context.Background(), func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT COUNT(*) FROM events WHERE type = 'worker.disconnected'`).Scan(&n)
	}); err != nil || n == 0 {
		t.Errorf("worker.disconnected events = %d (%v)", n, err)
	}
	assertEveryRunHasAVersion(t, app)
}

func assertEveryRunHasAVersion(t *testing.T, app *App) {
	t.Helper()
	var bare int
	if err := app.control.Read(context.Background(), func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT COUNT(*) FROM runs r LEFT JOIN agent_versions v ON v.id = r.agent_version
			WHERE v.id IS NULL OR r.resolved_via = ''`).Scan(&bare)
	}); err != nil || bare != 0 {
		t.Errorf("runs without an AgentVersion: %d (%v)", bare, err)
	}
}

// TestAnUpgradeRefusesStoredOldBuilds: a node is upgraded over runs
// pinned to a stored build made with weft before 0.27. The build is
// started once, refused, and never again. A queued run and a decided one
// end failed, before anything of them ran, with what to do; a run that
// still waits moves to the rebuilt, promoted version at its maximum pin
// age and resumes there.
func TestAnUpgradeRefusesStoredOldBuilds(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(t.TempDir(), "refunds.log")
	t.Setenv("REFUND_LOG", log)
	quiet := LocalOutput(io.Discard)
	app, ts, stop := startApp(t, dir)
	if _, err := app.Local(fixture(t, "A"), quiet); err != nil {
		t.Fatal(err)
	}
	admit := func(prompt string) string {
		t.Helper()
		code, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": prompt}})
		if code != 202 {
			t.Fatalf("admit: %d %v", code, run)
		}
		return run["id"].(string)
	}
	decided, waits := admit("refund 1"), admit("refund 2")
	waitRun(t, app, decided, sessions.StatusParked)
	waitRun(t, app, waits, sessions.StatusParked)
	stop()
	_, ts, stop = startApp(t, dir, Roles(RoleAPI))
	queued := admit("hello")
	stop()

	// The upgraded node: A's stored build now counts as one on an old weft.
	t.Setenv("REFUNDS_WEFT", "v0.24.2")
	app, ts, _ = startApp(t, dir, TimerPoll(20*time.Millisecond))
	refused := func(id string) sessions.Run {
		t.Helper()
		r := waitRun(t, app, id, sessions.StatusFailed, sessions.StatusSucceeded)
		if !strings.HasPrefix(r.Error, "rejected: ") || !strings.Contains(r.Error, "weft v0.24.2") ||
			!strings.Contains(r.Error, "rebuild it") || !strings.Contains(r.Error, "promote") || r.StartedAt != nil {
			t.Errorf("run %s = %s %q, want it rejected with what to do", id, r.Status, r.Error)
		}
		return r
	}
	refused(queued)
	resume := decide(t, ts.URL, decided, "approve")["id"].(string)
	if r := refused(resume); !strings.Contains(r.Error, "none of the decided calls ran") {
		t.Errorf("the decided run's error = %q, want it to say that its calls did not run", r.Error)
	}

	// Rebuilt and promoted: the run that still waits moves at its
	// maximum pin age.
	vs, err := app.Local(fixture(t, "B"), quiet, LocalEnv("REFUNDS_WEFT="))
	if err != nil {
		t.Fatal(err)
	}
	if code, doc := postJSON(t, ts.URL+"/v1/agents/refunds/labels/prod", map[string]any{"version": vs[0].ID}); code != 200 {
		t.Fatalf("promote: %d %v", code, doc)
	}
	if err := app.control.InTx(context.Background(), func(tx store.Tx) error {
		_, err := store.Exec(tx, `UPDATE timers SET due_at = created_at WHERE kind = ? AND ref = ?`, sessions.TimerMaxPinAge, waits)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r, err := app.Ledger().Get(context.Background(), tenant.Default(), waits)
		if err != nil {
			t.Fatal(err)
		}
		if r.MigratedTo == vs[0].ID && r.Status == sessions.StatusParked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the waiting run never moved: %+v", r)
		}
	}
	moved := decide(t, ts.URL, waits, "approve")
	if r := waitRun(t, app, moved["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded || r.AgentVersion != vs[0].ID {
		t.Fatalf("the moved run's resume = %+v", r)
	}
	if got := refundLog(t, log); !slices.Equal(got, []string{"A", "refused", "B", "2"}) {
		t.Errorf("log = %v, want the old build refused once and only the moved run's refund, on B", got)
	}
}

// TestLocalKeepsTheRunsOfARestoredBuild: a node starts again and gives
// runs to the build it restored, then the app calls Local for that same
// build, as an app does at every start. The runs go on: in the child
// that has them when it is as Local wants it, else in that child until
// they end, beside a new one.
func TestLocalKeepsTheRunsOfARestoredBuild(t *testing.T) {
	quiet := LocalOutput(io.Discard)
	for _, tc := range []struct {
		name    string
		opts    []LocalOption
		started bool // Local is called once the run is running, else at once
		workers int  // attached when Local returns
	}{
		{"same", []LocalOption{quiet}, true, 1},
		{"another environment", []LocalOption{quiet, LocalEnv("X=1")}, true, 2},
		{"while the build starts", []LocalOption{quiet}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			app, _, stop := startApp(t, dir)
			first, err := app.Local(fixture(t, "A"), quiet)
			if err != nil {
				t.Fatal(err)
			}
			stop()

			app, ts, _ := startApp(t, dir, Drain(5*time.Second))
			_, run := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "wait"}})
			id := run["id"].(string)
			if tc.started {
				waitRun(t, app, id, sessions.StatusRunning)
			}
			vs, err := app.Local(fixture(t, "A"), tc.opts...)
			if err != nil || len(vs) != 1 || vs[0].ID != first[0].ID {
				t.Fatalf("Local = %+v, %v, want the version it had, %s", vs, err, first[0].ID)
			}
			if n := len(app.hub.Router().Workers()); tc.workers > 0 && n != tc.workers {
				t.Errorf("%d workers, want %d", n, tc.workers)
			}
			if r := waitRun(t, app, id, sessions.StatusSucceeded, sessions.StatusFailed, sessions.StatusCancelled); r.Status != sessions.StatusSucceeded {
				t.Fatalf("the run it had = %s %q", r.Status, r.Error)
			}
			_, next := postJSON(t, ts.URL+"/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": "hello"}})
			if r := waitRun(t, app, next["id"].(string), sessions.StatusSucceeded, sessions.StatusFailed); r.Status != sessions.StatusSucceeded {
				t.Fatalf("the next run = %+v", r)
			}
			for deadline := time.Now().Add(10 * time.Second); len(app.hub.Router().Workers()) != 1; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the replaced child is still attached")
				}
			}
		})
	}
}
