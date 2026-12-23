//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/weftbase/weftbase"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/tenant"
)

// goBuild builds pkg to out.
func goBuild(t *testing.T, out, pkg string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", pkg, err, b)
	}
}

// served is the real binary: `weftbase serve` with a local build, in a
// process group of its own as a shell starts it.
type served struct {
	t         *testing.T
	cmd       *exec.Cmd
	url, data string
	log       string // the node's and its builds' output: a file, which outlives the node as a pipe does not
	exited    chan struct{}
}

func serveBinary(t *testing.T, bin, build string) *served {
	t.Helper()
	addr := loop(freeBase(t, 1))
	s := &served{t: t, url: "http://" + addr, data: t.TempDir(), log: filepath.Join(t.TempDir(), "log"), exited: make(chan struct{})}
	s.cmd = exec.Command(bin, "serve", "--addr", addr, "--data", s.data, "--build", build)
	s.cmd.Env = append(os.Environ(), "WEFTBASE_BOOTSTRAP_KEY="+tok, "WEFTBASE_ADDR=", "WEFTBASE_DATA=", "WEFT_LOG_LEVEL=")
	log, err := os.Create(s.log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	s.cmd.Stdout, s.cmd.Stderr = log, log
	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.cmd.Wait(); close(s.exited) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		for _, pid := range s.builds() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		<-s.exited
		if t.Failed() {
			t.Logf("the node said:\n%s", s.said())
		}
	})
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(s.said(), "weftbase: build "); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the node did not start")
		}
	}
	return s
}

func (s *served) said() string {
	b, _ := os.ReadFile(s.log)
	return string(b)
}

// builds are the pids of the node's builds: the processes that run a
// file of its build store.
func (s *served) builds() []int {
	b, _ := exec.Command("pgrep", "-f", "^"+filepath.Join(s.data, "builds")+"/").Output()
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		pid, _ := strconv.Atoi(f)
		pids = append(pids, pid)
	}
	return pids
}

func (s *served) do(method, path string, body, out any) {
	s.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, s.url+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ = io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 || json.Unmarshal(b, out) != nil {
		s.t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, b)
	}
}

// run starts a run and waits until it is status.
func (s *served) run(prompt, status string) string {
	s.t.Helper()
	var run struct{ ID, Status string }
	s.do("POST", "/v1/runs", map[string]any{"agent": "refunds", "input": map[string]any{"prompt": prompt}}, &run)
	for deadline := time.Now().Add(15 * time.Second); run.Status != status; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("run %s is %s, want %s", run.ID, run.Status, status)
		}
		s.do("GET", "/v1/runs/"+run.ID+"/status", nil, &run)
	}
	return run.ID
}

func (s *served) awaitExit() {
	s.t.Helper()
	select {
	case <-s.exited:
	case <-time.After(30 * time.Second):
		s.t.Fatal("the node did not exit")
	}
}

// TestStopWithALocalBuild runs the real binary. Stopped while a build
// holds a run, by SIGTERM or by the terminal's Ctrl-C (SIGINT to the
// whole process group), the node ends the run cancelled, has every span
// of it, and says nothing of a restart, a loss or a kill. Killed, it
// leaves no build behind.
func TestStopWithALocalBuild(t *testing.T) {
	dir := t.TempDir()
	bin, build := filepath.Join(dir, "weftbase"), filepath.Join(dir, "refunds")
	goBuild(t, bin, ".")
	goBuild(t, build, "../../worker/executor/local/testdata/refunds")

	for name, stop := range map[string]func(pid int) error{
		"SIGTERM":             func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) },
		"SIGINT to the group": func(pid int) error { return syscall.Kill(-pid, syscall.SIGINT) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := serveBinary(t, bin, build)
			id := s.run("hold", "running")
			if err := stop(s.cmd.Process.Pid); err != nil {
				t.Fatal(err)
			}
			s.awaitExit()
			if left := s.builds(); len(left) != 0 {
				t.Errorf("builds left: %v", left)
			}
			for _, bad := range []string{"restarting", "starting it again", "records lost", "killing it", "weftbase: shutdown:"} {
				if strings.Contains(s.said(), bad) {
					t.Errorf("the node said %q", bad)
				}
			}
			app, err := weftbase.New(weftbase.DataDir(s.data), weftbase.Roles(weftbase.RoleAPI))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = app.Shutdown(context.Background()) }()
			run, err := app.Ledger().Get(context.Background(), tenant.Default(), id)
			if err != nil || run.Status != sessions.StatusCancelled || run.CancelCause != wire.CauseShutdown {
				t.Errorf("run = %s, cause %q, error %q (%v), want cancelled by the shutdown", run.Status, run.CancelCause, run.Error, err)
			}
			spans, err := app.Traces().RunSpans(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, sp := range spans {
				names = append(names, sp.Name)
			}
			for _, want := range []string{"invoke_agent refunds", "execute_tool hold"} {
				if !slices.Contains(names, want) {
					t.Errorf("spans = %q, want %q", names, want)
				}
			}
		})
	}

	t.Run("SIGKILL", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("only Linux tells a build that its node was killed; elsewhere it gives up redialling after two minutes")
		}
		t.Parallel()
		s := serveBinary(t, bin, build)
		s.run("hello", "succeeded")
		if len(s.builds()) != 1 {
			t.Fatalf("builds = %v, want one", s.builds())
		}
		_ = s.cmd.Process.Kill()
		s.awaitExit()
		for deadline := time.Now().Add(20 * time.Second); len(s.builds()) > 0; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("builds left behind: %v", s.builds())
			}
		}
	})
}
