// Package local runs agent builds on the node's own machine (P§5.7,
// M§4.3): a supervised child process per build, talking the worker
// protocol over a Unix socket. The supervisor starts the build with
// WEFTBASE_SOCKET, WEFTBASE_WORKER_TOKEN (a per-child secret for the
// link), WEFTBASE_BUILD_DIGEST and WEFTBASE_PLACEMENT=local; the build
// (client/worker.Serve) dials back and registers. Telemetry is the
// node's to supply (Config.Telemetry): WEFTBASE_URL and WEFTBASE_TOKEN,
// an ingest key, so the build's exporter.Install() reports to the node
// that supervises it.
//
// One Executor is one build. It implements worker.Executor: the hub
// dispatches through it. The child is started on
// demand (lazily: an executor made from a known registration starts
// nothing until a command arrives), restarted with backoff when it
// crashes, and drained on Retire — a newer build of the same agents
// took over — after which it starts again only when a run pinned to
// this build needs it. A build made with a weft this server no longer
// reads (worker.CheckWeft) is refused when it registers, and never
// started again. A crash ends the runs the child held: Events
// yields a disconnected frame with lost set, and the hub marks them
// worker_lost.
//
// The child leads a process group of its own: a signal to the node's
// group (the terminal's Ctrl-C) does not reach it, so the node alone
// decides when it stops, and what is left of the group when the child
// ends is killed with it. When the node itself is killed, the kernel
// tells the child to stop (Linux), or it gives up redialling.
//
// A child is not a security boundary: it runs as the node's user,
// with its filesystem and network.
package local

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	buildworker "github.com/weftbase/weftbase/client/worker"
	"github.com/weftbase/weftbase/worker"
)

// Defaults (P§6.1).
const (
	DefaultPing            = 15 * time.Second
	DefaultAckTimeout      = 30 * time.Second
	DefaultRegisterTimeout = 15 * time.Second
	// healthy: a child that stayed up this long resets the restart
	// backoff.
	healthy = 10 * time.Second
	// killGrace: past a drain's deadline, how long the child gets to
	// send its last traces (weft's otel bounds that to 5 s) and exit
	// before it is killed.
	killGrace = 5 * time.Second
	// dropGrace: a link that drops while the process lives is reported
	// (lost false) only if the process is still up after this.
	dropGrace = 300 * time.Millisecond
)

// ErrClosed is the error of an executor after Close.
var ErrClosed = errors.New("local: executor closed")

// Config is one build to supervise.
type Config struct {
	// Path is the build's executable. The kernel passes the copy in its
	// build store, so the bytes cannot change under a digest.
	Path string
	// Args are extra arguments.
	Args []string
	// Env are extra environment variables (KEY=VALUE) for the child,
	// after the node's own and before the WEFTBASE_* ones.
	Env []string
	// Telemetry, when set, is asked at every start of the child for
	// where its traces and logs go: the node's base URL and an API key
	// that may ingest. Both non-empty: the child gets WEFTBASE_URL and
	// WEFTBASE_TOKEN. The node's own values of these (and of every
	// WEFTBASE_* the supervisor sets) are never inherited.
	Telemetry func() (url, key string)
	// Digest is the build's digest; default sha256 of Path.
	Digest string
	// SocketDir is where the socket is made (default os.TempDir()). A
	// Unix socket path is limited to about 100 bytes: a longer one
	// falls back to the default.
	SocketDir string
	// Known is the build's registration as the registry has it. With
	// it the executor registers without starting the child; the child
	// starts on the first command and must register the same agents.
	Known *wire.Registration
	// Ping, AckTimeout and RegisterTimeout are the link's bounds
	// (default 15 s, 30 s, 15 s).
	Ping, AckTimeout, RegisterTimeout time.Duration
	// Output takes the child's stdout and stderr (default os.Stderr).
	Output io.Writer
	Logger *slog.Logger
}

// Executor supervises one build's child.
type Executor struct {
	c        Config
	token    string
	sock     string
	ln       net.Listener
	workerID string

	events chan wire.Frame
	base   context.Context
	stop   context.CancelFunc

	mu         sync.Mutex
	reg        *wire.Registration
	link       *link
	linkUp     chan struct{} // closed when a link registers; replaced after
	proc       *exec.Cmd
	procDone   chan struct{}
	exitErr    error
	restarts   int
	restartAt  time.Time
	draining   bool  // shutting down: never restart
	retired    bool  // drained for a newer build: restart on demand only
	refused    error // the build can never serve here: never start it again
	waiters    map[string]chan wire.Ack
	cancels    map[string]*wire.Cancel // by run id, of the runs being dispatched: a cancel that came meanwhile
	expectExit bool
	registered bool // proc registered: it may have been sent runs
	killed     bool // the node killed proc: it did not end in time
	wg         sync.WaitGroup
}

// link is one registered connection from the child.
type link struct {
	conn net.Conn
	wmu  sync.Mutex
	done chan struct{}
	// reads counts the frames read; handing is set while the reader
	// waits for the hub to take one (awaitReader).
	reads   atomic.Int64
	handing atomic.Bool
}

func (l *link) write(f wire.Frame) error {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	_ = l.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return wire.WriteFrame(l.conn, f)
}

var _ worker.Executor = (*Executor)(nil)

// New makes the executor and its socket. Nothing is started until
// Register (no Known registration) or the first command.
func New(c Config) (*Executor, error) {
	if c.Path == "" {
		return nil, errors.New("local: a build needs its executable's path")
	}
	if c.Digest == "" {
		d, err := buildworker.FileDigest(c.Path)
		if err != nil {
			return nil, fmt.Errorf("local: digest of %s: %w", c.Path, err)
		}
		c.Digest = d
	}
	if c.Ping <= 0 {
		c.Ping = DefaultPing
	}
	if c.AckTimeout <= 0 {
		c.AckTimeout = DefaultAckTimeout
	}
	if c.RegisterTimeout <= 0 {
		c.RegisterTimeout = DefaultRegisterTimeout
	}
	if c.Output == nil {
		c.Output = os.Stderr
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	e := &Executor{c: c, events: make(chan wire.Frame, 1024), waiters: map[string]chan wire.Ack{}, cancels: map[string]*wire.Cancel{}, linkUp: make(chan struct{})}
	if c.Known != nil {
		k := *c.Known
		if k.Build.Digest != c.Digest {
			return nil, fmt.Errorf("local: the known registration is build %s, the executable %s", k.Build.Digest, c.Digest)
		}
		k.Placement = wire.PlacementLocal
		e.reg = &k
	}
	e.token = "wbt_" + randHex(24)
	e.workerID = "wk_" + randHex(13)
	sock, err := socketPath(c.SocketDir, c.Digest)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, fmt.Errorf("local: socket: %w", err)
	}
	_ = os.Chmod(sock, 0o600)
	e.sock, e.ln = sock, ln
	e.base, e.stop = context.WithCancel(context.Background())
	e.wg.Add(1)
	go e.accept()
	return e, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// socketPath is a fresh, short socket path for the build.
func socketPath(dir, digest string) (string, error) {
	hexd := strings.TrimPrefix(digest, "sha256:")
	if len(hexd) > 12 {
		hexd = hexd[:12]
	}
	name := fmt.Sprintf("wb-%s-%s.sock", hexd, randHex(3))
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("local: socket dir: %w", err)
		}
		if p := filepath.Join(dir, name); len(p) < 100 {
			return p, nil
		}
	}
	return filepath.Join(os.TempDir(), name), nil
}

// Digest is the build's digest.
func (e *Executor) Digest() string { return e.c.Digest }

// Running reports whether the child process is up.
func (e *Executor) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.proc != nil
}

// Register returns the build's registration: the known one, or the one
// the child registers (starting it).
func (e *Executor) Register(ctx context.Context) (wire.Registration, error) {
	e.mu.Lock()
	reg := e.reg
	e.mu.Unlock()
	if reg != nil {
		r := *reg
		r.WorkerID = ""
		return r, nil
	}
	if _, err := e.ensure(ctx); err != nil {
		return wire.Registration{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reg == nil {
		return wire.Registration{}, errors.New("local: the child registered nothing")
	}
	r := *e.reg
	r.WorkerID = ""
	return r, nil
}

// ensure returns the live link, starting the child when none is up,
// and waits up to RegisterTimeout for it to register.
func (e *Executor) ensure(ctx context.Context) (*link, error) {
	e.mu.Lock()
	if e.base.Err() != nil {
		e.mu.Unlock()
		return nil, ErrClosed
	}
	if e.refused != nil {
		e.mu.Unlock()
		return nil, e.refused
	}
	if e.proc != nil && e.expectExit {
		e.mu.Unlock()
		return nil, errors.New("local: the build is ending")
	}
	if e.link != nil {
		l := e.link
		e.mu.Unlock()
		return l, nil
	}
	if e.draining {
		e.mu.Unlock()
		return nil, errors.New("local: the build is shutting down")
	}
	if e.proc == nil {
		if wait := time.Until(e.restartAt); wait > 0 {
			e.mu.Unlock()
			return nil, fmt.Errorf("local: the build is restarting (backoff %s)", wait.Round(time.Millisecond))
		}
		if err := e.startLocked(); err != nil {
			e.mu.Unlock()
			return nil, err
		}
	}
	up, done := e.linkUp, e.procDone
	e.mu.Unlock()
	t := time.NewTimer(e.c.RegisterTimeout)
	defer t.Stop()
	select {
	case <-up:
	case <-done:
		e.mu.Lock()
		err, refused := e.exitErr, e.refused
		e.mu.Unlock()
		if refused != nil {
			return nil, refused
		}
		how := "with status 0"
		if err != nil {
			how = err.Error()
		}
		return nil, fmt.Errorf("local: the program ended (%s) before it registered: a build calls worker.Serve", how)
	case <-t.C:
		return nil, fmt.Errorf("local: the build did not register within %s", e.c.RegisterTimeout)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.base.Done():
		return nil, ErrClosed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.link == nil || e.expectExit {
		return nil, errors.New("local: the build's link dropped, or the build is ending")
	}
	return e.link, nil
}

// supervisorEnv are the variables the supervisor sets for a child. The
// node's own values of them are never inherited: a node that itself
// runs with WEFTBASE_TOKEN (a key of another node, or an operator's)
// must not hand that credential to its builds; with no Telemetry the
// child gets no WEFTBASE_URL/WEFTBASE_TOKEN at all. The secret key a node
// imports (WEFTBASE_BOOTSTRAP_KEY) is among them, though no child gets
// one: with it an agent could approve its own calls.
var supervisorEnv = []string{
	buildworker.EnvURL, buildworker.EnvToken, buildworker.EnvSocket,
	buildworker.EnvWorkerToken, buildworker.EnvBuildDigest, buildworker.EnvPlacement,
	"WEFTBASE_BOOTSTRAP_KEY",
}

// nodeEnv is the node's environment without supervisorEnv.
func nodeEnv() []string {
	env := os.Environ()
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(supervisorEnv, k) {
			out = append(out, kv)
		}
	}
	return out
}

// startLocked starts the child. e.mu is held.
func (e *Executor) startLocked() error {
	cmd := exec.Command(e.c.Path, e.c.Args...)
	cmd.Env = append(nodeEnv(), e.c.Env...)
	if e.c.Telemetry != nil {
		if url, key := e.c.Telemetry(); url != "" && key != "" {
			cmd.Env = append(cmd.Env, buildworker.EnvURL+"="+url, buildworker.EnvToken+"="+key)
		}
	}
	cmd.Env = append(cmd.Env,
		buildworker.EnvSocket+"="+e.sock,
		buildworker.EnvWorkerToken+"="+e.token,
		buildworker.EnvBuildDigest+"="+e.c.Digest,
		buildworker.EnvPlacement+"="+wire.PlacementLocal,
	)
	cmd.Stdout, cmd.Stderr = e.c.Output, e.c.Output
	ownGroup(cmd)
	started, done := make(chan error), make(chan struct{})
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		// Linux ties the death signal (groupAttr) to the thread that
		// started the child: keep the thread for as long as the child.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		err := cmd.Start()
		at := time.Now()
		started <- err
		if err != nil {
			return
		}
		err = cmd.Wait()
		killGroup(cmd) // what the build left running
		e.exited(cmd, done, err, time.Since(at))
	}()
	if err := <-started; err != nil {
		return fmt.Errorf("local: start %s: %w", e.c.Path, err)
	}
	e.proc, e.procDone, e.exitErr, e.expectExit, e.registered, e.killed = cmd, done, nil, false, false, false
	e.c.Logger.Debug("local: build started", "digest", e.c.Digest, "pid", cmd.Process.Pid)
	return nil
}

// exited records the child's end: the runs it held are lost; a current
// build that ended on its own starts again after a backoff. The link's
// reader is drained to EOF first: frames the child wrote just before it
// exited (a finished ack) are still in the socket, and they must reach
// the hub before the disconnected frame that loses the runs still held.
func (e *Executor) exited(cmd *exec.Cmd, done chan struct{}, err error, upFor time.Duration) {
	e.mu.Lock()
	if e.proc != cmd {
		e.mu.Unlock()
		return
	}
	l := e.link
	e.mu.Unlock()
	if l != nil {
		e.awaitReader(l)
	}
	e.mu.Lock()
	e.proc, e.exitErr = nil, err
	close(done)
	killed := e.killed
	expected := e.expectExit || e.draining || e.base.Err() != nil
	if upFor >= healthy {
		e.restarts = 0
	}
	restart := !expected && !e.retired && e.refused == nil
	if !expected {
		d := backoff(e.restarts)
		e.restarts++
		e.restartAt = time.Now().Add(d)
	}
	l = e.link
	e.link = nil
	refused, registered := e.refused, e.registered
	e.failWaitersLocked()
	e.mu.Unlock()
	if l != nil {
		_ = l.conn.Close()
	}
	reason := "the build exited"
	if err != nil {
		reason += ": " + err.Error()
	}
	switch {
	case killed:
		reason = "the build did not end in time and was killed"
	case expected:
		reason = "the build drained and exited"
	}
	if refused != nil {
		reason = "the build was refused: " + refused.Error()
	}
	// A child that never registered was sent no run, so it takes none
	// with it.
	e.emit(wire.EventDisconnected, wire.Disconnected{Reason: reason, Lost: registered})
	if restart {
		if err != nil {
			e.c.Logger.Warn("local: the build exited; restarting", "digest", e.c.Digest, "err", err, "after", time.Until(e.restartAt).Round(time.Millisecond))
		}
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			select {
			case <-time.After(time.Until(e.restartAt)):
			case <-e.base.Done():
				return
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.proc != nil || e.draining || e.retired || e.base.Err() != nil {
				return
			}
			if err == nil {
				// Told to stop by someone else. That may be the node's
				// own stop on its way (systemd signals every process of
				// a service), so it is said only once it was not.
				e.c.Logger.Warn("local: the build stopped, not told to by this node; starting it again", "digest", e.c.Digest)
			}
			if err := e.startLocked(); err != nil {
				e.c.Logger.Warn("local: restart failed", "digest", e.c.Digest, "err", err)
			}
		}()
	}
}

// backoff is 0.5 s doubling to 30 s, jittered over its upper half.
func backoff(n int) time.Duration {
	d := 30 * time.Second
	if n < 6 {
		d = 500 * time.Millisecond * (1 << n)
	}
	return d/2 + mrand.N(d/2+1)
}

// exitDrain is how long an exited child's link may go without the
// reader making progress before it is closed (a descendant that
// inherited the socket could hold it open past the exit).
const exitDrain = 2 * time.Second

// awaitReader waits for l's reader to read what the exited child left
// in the socket and end (dropped closes l.done). A reader waiting on
// the hub to take a frame is progress, however long; a reader that read
// nothing for exitDrain while not handing a frame over is waiting on a
// socket no exited process will write, and the connection is closed.
func (e *Executor) awaitReader(l *link) {
	t := time.NewTicker(exitDrain)
	defer t.Stop()
	last := l.reads.Load()
	for {
		select {
		case <-l.done:
			return
		case <-e.base.Done():
			_ = l.conn.Close()
			return
		case <-t.C:
			if n := l.reads.Load(); n != last || l.handing.Load() {
				last = n
				continue
			}
			e.c.Logger.Warn("local: an exited build's link stayed open; closing it", "digest", e.c.Digest)
			_ = l.conn.Close()
			return
		}
	}
}

func (e *Executor) failWaitersLocked() {
	for id, ch := range e.waiters {
		close(ch)
		delete(e.waiters, id)
	}
}

func (e *Executor) emit(event string, v any) {
	f, err := wire.NewFrame(event, "", v)
	if err != nil {
		return
	}
	select {
	case e.events <- f:
	case <-e.base.Done():
	}
}

// accept takes the child's connections: a register frame with the
// child's token and this build's digest (and, when the registration
// was known, the same agents) is welcomed; anything else is refused.
func (e *Executor) accept() {
	defer e.wg.Done()
	for {
		conn, err := e.ln.Accept()
		if err != nil {
			return
		}
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			e.serve(conn)
		}()
	}
}

func (e *Executor) refuse(conn net.Conn, why string) {
	f, _ := wire.NewFrame(wire.EventWelcome, "", wire.Welcome{Error: why})
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = wire.WriteFrame(conn, f)
	_ = conn.Close()
	e.c.Logger.Warn("local: a registration was refused", "digest", e.c.Digest, "why", why)
}

// refuseBuild refuses the build for good: the bytes behind a digest never
// change, so starting it again would end the same way. Its child is told
// why, logs it and stops (one that does not is killed); then whoever
// waits for its link gets why (ensure), and so does every run dispatched
// to it from now on.
func (e *Executor) refuseBuild(conn net.Conn, why error) {
	e.mu.Lock()
	e.refused = why
	proc, done := e.proc, e.procDone
	e.mu.Unlock()
	e.refuse(conn, why.Error())
	if proc == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(killGrace):
		_ = proc.Process.Kill()
	case <-e.base.Done():
	}
}

func (e *Executor) serve(conn net.Conn) {
	fr := wire.NewFrameReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(e.c.RegisterTimeout))
	f, err := fr.Read()
	var hello wire.Hello
	if err != nil || f.Event != wire.EventRegister || f.Decode(&hello) != nil {
		_ = conn.Close()
		return
	}
	if subtle.ConstantTimeCompare([]byte(hello.Token), []byte(e.token)) != 1 {
		e.refuse(conn, "token refused")
		return
	}
	reg := hello.Registration
	reg.Placement = wire.PlacementLocal
	for i, a := range reg.Agents {
		reg.Agents[i].Manifest = wire.RestoreManifest(a.Manifest, a.ManifestHash)
	}
	if err := reg.Validate(); err != nil {
		e.refuse(conn, err.Error())
		return
	}
	if reg.Build.Digest != e.c.Digest {
		e.refuse(conn, fmt.Sprintf("this socket serves build %s, not %s", e.c.Digest, reg.Build.Digest))
		return
	}
	known, err := worker.CheckWeft(reg.Build.WeftVersion)
	if err != nil {
		e.refuseBuild(conn, err)
		return
	}
	if !known {
		e.c.Logger.Warn("local: the build does not name the weft release it was made with, so it was not checked: a weft before "+
			worker.OldestWeft+" records what this server does not read", "digest", e.c.Digest, "weft_version", reg.Build.WeftVersion)
	}
	e.mu.Lock()
	if e.reg != nil && !sameAgents(*e.reg, reg) {
		e.mu.Unlock()
		e.refuse(conn, "the build registered other agents than its recorded ones")
		return
	}
	if e.reg == nil {
		r := reg
		e.reg = &r
	}
	e.mu.Unlock()
	// The welcome is the link's first frame: it is written before the
	// link is published, so no dispatch can put a run frame ahead of it
	// (the child drops a link whose first frame is not the welcome).
	l := &link{conn: conn, done: make(chan struct{})}
	if beforeWelcome != nil {
		beforeWelcome(e)
	}
	w, _ := wire.NewFrame(wire.EventWelcome, "", wire.Welcome{WorkerID: e.workerID, PingMS: e.c.Ping.Milliseconds()})
	if err := l.write(w); err != nil {
		close(l.done)
		_ = conn.Close()
		return
	}
	e.mu.Lock()
	old := e.link
	e.link, e.registered = l, true
	close(e.linkUp)
	e.linkUp = make(chan struct{})
	e.mu.Unlock()
	if old != nil {
		_ = old.conn.Close()
	}
	go e.ping(l)
	_ = conn.SetReadDeadline(time.Time{})
	for {
		f, err := fr.Read()
		if err != nil {
			e.dropped(l, err)
			return
		}
		l.reads.Add(1)
		if f.Event != wire.EventAck {
			continue
		}
		var a wire.Ack
		if f.Decode(&a) == nil { // the hub reports one it cannot read
			e.mu.Lock()
			ch := e.waiters[a.CommandID]
			if ch != nil {
				delete(e.waiters, a.CommandID)
			}
			e.mu.Unlock()
			if ch != nil {
				ch <- a
				continue
			}
		}
		l.handing.Store(true)
		select {
		case e.events <- f:
			l.handing.Store(false)
		case <-e.base.Done():
			return
		}
	}
}

// beforeWelcome, when set (tests only), runs just before a link's
// welcome is written.
var beforeWelcome func(*Executor)

func sameAgents(a, b wire.Registration) bool {
	if len(a.Agents) != len(b.Agents) {
		return false
	}
	want := map[string]string{}
	for _, x := range a.Agents {
		want[x.Name] = x.ManifestHash
	}
	for _, x := range b.Agents {
		if want[x.Name] != x.ManifestHash {
			return false
		}
	}
	return true
}

func (e *Executor) ping(l *link) {
	t := time.NewTicker(e.c.Ping)
	defer t.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-e.base.Done():
			return
		case <-t.C:
			if l.write(wire.Frame{Event: wire.EventPing}) != nil {
				return
			}
		}
	}
}

// dropped ends a link. When the process lives on (it will redial),
// worker.disconnected is reported without losing its runs; when it
// exited, exited reports.
func (e *Executor) dropped(l *link, err error) {
	close(l.done)
	_ = l.conn.Close()
	e.mu.Lock()
	if e.link != l {
		e.mu.Unlock()
		return
	}
	e.link = nil
	e.failWaitersLocked()
	done := e.procDone
	e.mu.Unlock()
	go func() {
		select {
		case <-done:
			return // the exit reports, lost
		case <-time.After(dropGrace):
		case <-e.base.Done():
			return
		}
		e.emit(wire.EventDisconnected, wire.Disconnected{Reason: "the build's link dropped: " + err.Error()})
	}()
}

// roundTrip writes a frame that is answered by an ack with its command
// id, and waits for that answer. sent reports whether the frame left.
func (e *Executor) roundTrip(ctx context.Context, l *link, f wire.Frame, id string) (a wire.Ack, sent bool, err error) {
	ch := make(chan wire.Ack, 1)
	e.mu.Lock()
	e.waiters[id] = ch
	e.mu.Unlock()
	if err := l.write(f); err != nil {
		e.mu.Lock()
		delete(e.waiters, id)
		e.mu.Unlock()
		return wire.Ack{}, false, err
	}
	t := time.NewTimer(e.c.AckTimeout)
	defer t.Stop()
	select {
	case a, ok := <-ch:
		if !ok {
			return wire.Ack{}, true, errors.New("local: the build's link dropped before it answered")
		}
		return a, true, nil
	case <-t.C:
		err = fmt.Errorf("local: no answer within %s", e.c.AckTimeout)
	case <-ctx.Done():
		err = ctx.Err()
	case <-e.base.Done():
		err = ErrClosed
	}
	e.mu.Lock()
	delete(e.waiters, id)
	e.mu.Unlock()
	return wire.Ack{}, true, err
}

// Dispatch sends cmd to the child, starting it when it is not up, and
// returns its answer. A command that could not be sent (the child is
// not up and will not start now) is answered busy: it is requeued, not
// lost. A command for a build that was refused is rejected: it would
// wait for ever. A command sent and not answered is an error: the hub
// marks it lost (at most once).
func (e *Executor) Dispatch(ctx context.Context, cmd wire.Command) (wire.Ack, error) {
	busy := wire.Ack{CommandID: cmd.CommandID, State: wire.AckBusy}
	e.mu.Lock()
	e.cancels[cmd.RunID] = nil
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, cmd.RunID)
		e.mu.Unlock()
	}()
	l, err := e.ensure(ctx)
	e.mu.Lock()
	refused, cancelled := e.refused, e.cancels[cmd.RunID]
	e.mu.Unlock()
	if cancelled != nil {
		return wire.Ack{CommandID: cmd.CommandID, State: wire.AckRejected, Error: "cancelled before it was sent"}, nil
	}
	if refused != nil {
		return wire.Ack{CommandID: cmd.CommandID, State: wire.AckRejected, Error: refused.Error()}, nil
	}
	if err != nil {
		e.c.Logger.Debug("local: dispatch deferred", "digest", e.c.Digest, "err", err)
		return busy, nil
	}
	f, err := wire.NewFrame(wire.EventRun, cmd.CommandID, cmd)
	if err != nil {
		return wire.Ack{CommandID: cmd.CommandID, State: wire.AckRejected, Error: err.Error()}, nil
	}
	a, sent, err := e.roundTrip(ctx, l, f, cmd.CommandID)
	if !sent {
		return busy, nil
	}
	e.mu.Lock()
	cancelled = e.cancels[cmd.RunID]
	e.mu.Unlock()
	if cancelled != nil { // it may have reached the child before the run did
		if cerr := e.sendCancel(l, *cancelled); cerr != nil {
			e.c.Logger.Warn("local: cancelling a run just sent", "run", cmd.RunID, "err", cerr)
		}
	}
	return a, err
}

// Cancel sends a cancel to the child; with no child up there is
// nothing to cancel. Of a run that Dispatch is still sending (its child
// is starting), it ends that: the run is not sent.
func (e *Executor) Cancel(_ context.Context, c wire.Cancel) error {
	e.mu.Lock()
	l := e.link
	if _, ok := e.cancels[c.RunID]; ok {
		e.cancels[c.RunID] = &c
	}
	e.mu.Unlock()
	if l == nil {
		return nil
	}
	return e.sendCancel(l, c)
}

func (e *Executor) sendCancel(l *link, c wire.Cancel) error {
	f, err := wire.NewFrame(wire.EventCancel, "", c)
	if err != nil {
		return err
	}
	return l.write(f)
}

// Steer sends a steer to the child and returns its answer.
func (e *Executor) Steer(ctx context.Context, s wire.Steer) (wire.Ack, error) {
	e.mu.Lock()
	l := e.link
	e.mu.Unlock()
	if l == nil {
		return wire.Ack{CommandID: s.CommandID, State: wire.AckRejected, RunID: s.RunID, Error: "the build is not running"}, nil
	}
	f, err := wire.NewFrame(wire.EventSteer, s.CommandID, s)
	if err != nil {
		return wire.Ack{}, err
	}
	a, _, err := e.roundTrip(ctx, l, f, s.CommandID)
	return a, err
}

// Events yields the child's acks and the executor's disconnected
// frames until ctx ends or the executor is closed, and then those that
// had come before it was.
func (e *Executor) Events(ctx context.Context) iter.Seq2[wire.Frame, error] {
	return func(yield func(wire.Frame, error) bool) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-e.base.Done():
				for {
					select {
					case f := <-e.events:
						if !yield(f, nil) {
							return
						}
					default:
						return
					}
				}
			case f := <-e.events:
				if !yield(f, nil) {
					return
				}
			}
		}
	}
}

// Drain asks the child to finish what it holds by deadline, send its
// last traces and exit, and waits for it. A child still up a grace past
// the deadline, or when ctx ends, is killed, and that is logged. The
// executor starts nothing more: the node is shutting down.
func (e *Executor) Drain(ctx context.Context, deadline time.Time) error {
	e.mu.Lock()
	e.draining = true
	e.mu.Unlock()
	return e.drainChild(ctx, deadline)
}

// Retire drains the child as Drain does, for a newer build of the
// same agents; the executor stays attached and starts the child again
// when a run pinned to this build arrives.
func (e *Executor) Retire(ctx context.Context, deadline time.Time) error {
	e.mu.Lock()
	e.retired = true
	e.mu.Unlock()
	return e.drainChild(ctx, deadline)
}

// Adopt makes a retired executor its agents' current one again, with
// the child it has and the runs that child holds; output (nil: no
// change) takes the output of the children started from now on. False,
// and nothing changed, when no child is up and registered.
func (e *Executor) Adopt(output io.Writer) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.link == nil || e.expectExit || e.draining {
		return false
	}
	e.retired = false
	if output != nil {
		e.c.Output = output
	}
	return true
}

// Retired reports whether a newer build took over.
func (e *Executor) Retired() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.retired
}

func (e *Executor) drainChild(ctx context.Context, deadline time.Time) error {
	e.mu.Lock()
	l, proc, done := e.link, e.proc, e.procDone
	if proc != nil {
		e.expectExit = true
	}
	e.mu.Unlock()
	if proc == nil {
		return nil
	}
	f, _ := wire.NewFrame(wire.EventDrain, "", wire.Drain{DeadlineMS: max(time.Until(deadline).Milliseconds(), 1)})
	if l == nil || l.write(f) != nil {
		_ = proc.Process.Signal(os.Interrupt) // no link to ask over: the build drains on it too
	}
	t := time.NewTimer(time.Until(deadline) + killGrace)
	defer t.Stop()
	select {
	case <-done:
		return nil
	case <-t.C:
	case <-ctx.Done():
	}
	e.kill(proc)
	select {
	case <-done:
	case <-time.After(killGrace):
	}
	return ctx.Err()
}

// kill ends a child that did not end by itself, and says so.
func (e *Executor) kill(proc *exec.Cmd) {
	e.mu.Lock()
	up := e.proc == proc
	e.killed = e.killed || up
	e.mu.Unlock()
	if !up {
		return // it ended just now
	}
	e.c.Logger.Warn("local: the build did not end in time; killing it: the outcome of the runs it still held is unknown, and traces it had not sent are lost",
		"digest", e.c.Digest, "pid", proc.Process.Pid)
	killGroup(proc)
}

// Close kills the child, removes the socket and ends Events. Call it
// after Drain.
func (e *Executor) Close() error {
	e.mu.Lock()
	e.draining = true
	proc := e.proc
	e.mu.Unlock()
	if proc != nil {
		e.kill(proc)
	}
	e.stop()
	_ = e.ln.Close()
	_ = os.Remove(e.sock)
	e.mu.Lock()
	if e.link != nil {
		_ = e.link.conn.Close()
	}
	e.mu.Unlock()
	e.wg.Wait()
	return nil
}
