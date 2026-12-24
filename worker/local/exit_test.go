package local

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	buildworker "github.com/weftbase/weftbase/client/worker"
)

// fakeChildEnv starts the test binary as a raw worker-protocol child
// (TestMain): the value is its mode.
const fakeChildEnv = "WB_LOCAL_FAKE_CHILD"

// fakeChild registers over WEFTBASE_SOCKET, answers the first run
// command, and exits. Modes:
//   - "finish-exit": accepted, many heartbeats, finished, then exit at
//     once (frames still in the socket when the process is gone);
//   - "env": finished with Error = the WEFTBASE_TOKEN|WEFTBASE_URL|WEFTBASE_BOOTSTRAP_KEY it
//     was started with, then waits for the next command;
//   - "old-weft": registers as a build made with weft 0.28.1, and stops
//     with the server's words when it is refused (client/worker.Serve).
//   - "deaf": starts a process of its own, then hears no drain.
//   - "stillborn": exits before it registers;
//   - "late": registers once the file LATE names exists.
func fakeChild(mode string) {
	if mode == "stillborn" {
		os.Exit(9)
	}
	if mode == "late" {
		for {
			if _, err := os.Stat(os.Getenv("LATE")); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	conn, err := net.Dial("unix", os.Getenv(buildworker.EnvSocket))
	if err != nil {
		os.Exit(10)
	}
	weft := "v0.29.0"
	if mode == "old-weft" {
		weft = "v0.28.1"
	}
	hello := wire.Hello{Token: os.Getenv(buildworker.EnvWorkerToken), Registration: wire.Registration{
		Build:  wire.Build{Digest: os.Getenv(buildworker.EnvBuildDigest), WeftVersion: weft},
		Agents: []wire.AgentRegistration{{Name: "fake", Manifest: json.RawMessage(`{"name":"fake"}`), ManifestHash: "h1"}},
	}}
	f, _ := wire.NewFrame(wire.EventRegister, "", hello)
	if wire.WriteFrame(conn, f) != nil {
		os.Exit(11)
	}
	if mode == "deaf" {
		if exec.Command("sleep", "300").Start() != nil {
			os.Exit(15)
		}
	}
	fr := wire.NewFrameReader(conn)
	ack := func(a wire.Ack) {
		if f, err := wire.AckFrame(a); err != nil || wire.WriteFrame(conn, f) != nil {
			os.Exit(12)
		}
	}
	for {
		f, err := fr.Read()
		if err != nil {
			os.Exit(13)
		}
		if f.Event == wire.EventDrain && mode != "deaf" {
			os.Exit(0)
		}
		var w wire.Welcome
		if f.Event == wire.EventWelcome && f.Decode(&w) == nil && w.Error != "" {
			fmt.Fprintln(os.Stderr, "refused:", w.Error)
			os.Exit(1)
		}
		if f.Event != wire.EventRun {
			continue
		}
		var cmd wire.Command
		if f.Decode(&cmd) != nil {
			os.Exit(14)
		}
		ack(wire.Ack{CommandID: cmd.CommandID, State: wire.AckAccepted, RunID: cmd.RunID})
		switch mode {
		case "finish-exit":
			// More than fits the executor's event queue (1024), less
			// than would fill the socket: the child exits with frames
			// unread in the socket.
			for range 1100 {
				ack(wire.Ack{CommandID: cmd.CommandID, State: wire.AckHeartbeat, RunID: cmd.RunID})
			}
			ack(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: cmd.RunID, Status: wire.StatusSucceeded})
			os.Exit(0)
		case "env":
			ack(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: cmd.RunID, Status: wire.StatusSucceeded,
				Error: os.Getenv(buildworker.EnvToken) + "|" + os.Getenv(buildworker.EnvURL) + "|" + os.Getenv("WEFTBASE_BOOTSTRAP_KEY")})
		}
	}
}

func fakeExec(t *testing.T, mode string, c Config) (*Executor, wire.Registration) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c.Path = exe
	c.Env = append(c.Env, fakeChildEnv+"="+mode)
	e := newExec(t, c)
	reg, err := e.Register(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return e, reg
}

// TestExitDrainsTheLink: a child that writes its finished ack and exits
// at once still has the ack reach the hub, before the disconnected
// frame (lost) that ends the runs it held. The exit used to close the
// link before its reader had read what was in the socket, so a finished
// run was reported worker_lost.
func TestExitDrainsTheLink(t *testing.T) {
	e, reg := fakeExec(t, "finish-exit", Config{})
	cmd := command(reg, "hello")
	if ack, err := e.Dispatch(context.Background(), cmd); err != nil || ack.State != wire.AckAccepted {
		t.Fatalf("dispatch = %+v, %v", ack, err)
	}
	// Let the child exit with its frames still unread: the hub reads
	// nothing until the process is gone.
	e.mu.Lock()
	pid := e.proc.Process.Pid
	e.mu.Unlock()
	waitUntil(t, func() bool { return syscall.Kill(pid, 0) != nil }) // exited and reaped
	var gotFinished bool
	f := next(t, e, func(f wire.Frame) bool {
		var a wire.Ack
		if f.Event == wire.EventAck && f.Decode(&a) == nil && a.CommandID == cmd.CommandID && a.State == wire.AckFinished {
			gotFinished = true
		}
		return f.Event == wire.EventDisconnected
	})
	if !gotFinished {
		t.Fatalf("the disconnected frame (%s) came before the finished ack the child wrote", f.Data)
	}
}

// TestChildDoesNotInheritTheNodesCredential: WEFTBASE_TOKEN, WEFTBASE_URL
// and WEFTBASE_BOOTSTRAP_KEY in the node's own environment never reach a
// build; with
// Telemetry the child gets the node's pair, without it none.
func TestChildDoesNotInheritTheNodesCredential(t *testing.T) {
	t.Setenv(buildworker.EnvToken, "wb_sk_test_operators")
	t.Setenv(buildworker.EnvURL, "https://elsewhere.example")
	t.Setenv("WEFTBASE_BOOTSTRAP_KEY", "wb_sk_test_bootstrap")
	for _, c := range []struct {
		name string
		tel  func() (string, string)
		want string
	}{
		{"no telemetry", nil, "||"},
		{"telemetry", func() (string, string) { return "http://127.0.0.1:7331", "wb_wk_test_node" }, "wb_wk_test_node|http://127.0.0.1:7331|"},
	} {
		e, reg := fakeExec(t, "env", Config{Telemetry: c.tel})
		cmd := command(reg, "hello")
		if ack, err := e.Dispatch(context.Background(), cmd); err != nil || ack.State != wire.AckAccepted {
			t.Fatalf("%s: dispatch = %+v, %v", c.name, ack, err)
		}
		a := finished(t, e, cmd.CommandID)
		if a.Error != c.want {
			t.Errorf("%s: the child saw %q, want %q", c.name, a.Error, c.want)
		}
	}
}

// waitUntil polls cond (a state the test cannot be told about) for up
// to 15 s.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 15s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWelcomeIsTheLinkFirstFrame: a link is published (and a waiting
// dispatch may write to it) only after its welcome is written. It used
// to be published first, so on a slow machine a run frame reached the
// child ahead of the welcome; the child dropped the link ("expected a
// welcome, got run") and the run was lost.
func TestWelcomeIsTheLinkFirstFrame(t *testing.T) {
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	beforeWelcome = func(e *Executor) {
		once.Do(func() {
			e.mu.Lock()
			published := e.link != nil
			e.mu.Unlock()
			if published {
				t.Error("the link was published before its welcome")
			}
			close(held)
			<-release
		})
	}
	t.Cleanup(func() { beforeWelcome = nil })
	e := newExec(t, Config{Path: binA})
	registered := make(chan error, 1)
	go func() {
		_, err := e.Register(context.Background())
		registered <- err
	}()
	select {
	case <-held:
	case <-time.After(15 * time.Second):
		t.Fatal("the child never connected")
	}
	select {
	case err := <-registered:
		t.Fatalf("Register returned before the welcome was written: %v", err)
	default:
	}
	close(release)
	if err := <-registered; err != nil {
		t.Fatal(err)
	}
}

// logTo is a logger into a buffer two goroutines may share.
type logTo struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logTo) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logTo) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logTo) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

func childPid(e *Executor) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.proc == nil {
		return 0
	}
	return e.proc.Process.Pid
}

// TestABuildHasItsOwnProcessGroup: the terminal's Ctrl-C goes to the
// node's group, and the node alone stops its builds.
func TestABuildHasItsOwnProcessGroup(t *testing.T) {
	e := newExec(t, Config{Path: binA})
	if _, err := e.Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	pid := childPid(e)
	if g, err := syscall.Getpgid(pid); err != nil || g != pid {
		t.Errorf("the build %d is in group %d (%v), the node in %d", pid, g, err, syscall.Getpgrp())
	}
}

// TestABuildSignalledWithTheNode: what stops the node may signal its
// builds too (systemd signals every process of a service), and an idle
// one is gone before the node asks. The node's stop then says nothing of
// a restart, and none happens. With no stop, it is started again.
func TestABuildSignalledWithTheNode(t *testing.T) {
	var log logTo
	e := newExec(t, Config{Path: binA, Logger: log.logger()})
	if _, err := e.Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := childPid(e)
	_ = syscall.Kill(first, syscall.SIGTERM)
	waitUntil(t, func() bool { p := childPid(e); return p != 0 && p != first })
	if !strings.Contains(log.String(), "starting it again") {
		t.Errorf("a build that stopped by itself was started again unsaid: %q", log.String())
	}
	if _, err := e.Register(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	up := e.linkUp
	linked := e.link != nil
	e.mu.Unlock()
	if !linked {
		<-up
	}

	said := log.String()
	_ = syscall.Kill(childPid(e), syscall.SIGTERM)
	waitUntil(t, func() bool { return !e.Running() })
	if err := e.Drain(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // past the second restart's backoff
	if now := strings.TrimPrefix(log.String(), said); now != "" || e.Running() {
		t.Errorf("a stop said %q; running %v", now, e.Running())
	}
}

// TestABuildThatDoesNotEndIsKilled: bounded by the drain's context, with
// what it started, and said, in the log and to the hub.
func TestABuildThatDoesNotEndIsKilled(t *testing.T) {
	var log logTo
	e, reg := fakeExec(t, "deaf", Config{Logger: log.logger()})
	pid := childPid(e)
	cmd := command(reg, "hello")
	if ack, err := e.Dispatch(context.Background(), cmd); err != nil || ack.State != wire.AckAccepted {
		t.Fatalf("dispatch = %+v, %v", ack, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := e.Drain(ctx, time.Now().Add(100*time.Millisecond)); err == nil {
		t.Error("a drain that had to kill returned no error")
	}
	if e.Running() {
		t.Error("the build outlived its drain")
	}
	waitUntil(t, func() bool { return syscall.Kill(-pid, 0) != nil }) // the whole group
	if !strings.Contains(log.String(), "did not end in time") {
		t.Errorf("the kill was not said: %q", log.String())
	}
	var d wire.Disconnected
	if f := next(t, e, func(f wire.Frame) bool { return f.Event == wire.EventDisconnected }); f.Decode(&d) != nil || !d.Lost || !strings.Contains(d.Reason, "killed") {
		t.Errorf("disconnected = %+v", d)
	}
}

// TestABuildThatNeverRegisteredTakesNoRun: a child that ends before it
// registers was sent nothing: the command is handed back, and the link's
// end does not say that runs were lost with it (the hub would lose the
// run that is on its way back to the queue).
func TestABuildThatNeverRegisteredTakesNoRun(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reg := wire.Registration{Build: wire.Build{Digest: "sha256:0"},
		Agents: []wire.AgentRegistration{{Name: "fake", Manifest: json.RawMessage(`{"name":"fake"}`), ManifestHash: "h1"}}}
	e := newExec(t, Config{Path: exe, Digest: "sha256:0", Env: []string{fakeChildEnv + "=stillborn"}, Known: &reg})
	if ack, err := e.Dispatch(context.Background(), command(reg, "x")); err != nil || ack.State != wire.AckBusy {
		t.Fatalf("Dispatch = %+v, %v, want busy", ack, err)
	}
	var d wire.Disconnected
	if f := next(t, e, func(f wire.Frame) bool { return f.Event == wire.EventDisconnected }); f.Decode(&d) != nil || d.Lost {
		t.Errorf("disconnected = %+v, want no run lost", d)
	}
	_ = e.Close()
	if ack, err := e.Dispatch(context.Background(), command(reg, "x")); err != nil || ack.State != wire.AckBusy {
		t.Errorf("Dispatch after Close = %+v, %v, want busy: nothing was sent", ack, err)
	}
}

// A run cancelled while its build starts is not sent: the caller was
// told that it is cancelled, and its tools must not run.
func TestARunCancelledWhileItsBuildStartsIsNotSent(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	late := filepath.Join(t.TempDir(), "late")
	reg := wire.Registration{Build: wire.Build{Digest: "sha256:0"},
		Agents: []wire.AgentRegistration{{Name: "fake", Manifest: json.RawMessage(`{"name":"fake"}`), ManifestHash: "h1"}}}
	e := newExec(t, Config{Path: exe, Digest: "sha256:0", Env: []string{fakeChildEnv + "=late", "LATE=" + late}, Known: &reg})
	cmd := command(reg, "x")
	type answer struct {
		ack wire.Ack
		err error
	}
	got := make(chan answer, 1)
	go func() {
		ack, err := e.Dispatch(context.Background(), cmd)
		got <- answer{ack, err}
	}()
	waitUntil(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.proc != nil })
	if err := e.Cancel(context.Background(), wire.Cancel{CommandID: wire.NewCommandID(), RunID: cmd.RunID, Cause: wire.CauseUser}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(late, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if a := <-got; a.err != nil || a.ack.State != wire.AckRejected {
		t.Fatalf("the cancelled run: %+v, %v; want it refused, not sent", a.ack, a.err)
	}
	if ack, err := e.Dispatch(context.Background(), command(reg, "y")); err != nil || ack.State != wire.AckAccepted {
		t.Errorf("the next run: %+v, %v", ack, err)
	}
}
