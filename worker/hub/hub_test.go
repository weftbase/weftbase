package hub_test

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/store/sqlite"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/worker/hub"
)

// fake is a scripted executor: answers[i] answers the i-th dispatch
// (accepted when there are none left); acks go out through send.
type fake struct {
	reg     wire.Registration
	mu      sync.Mutex
	answers []func(wire.Command) (wire.Ack, error)
	got     []wire.Command
	cancels []wire.Cancel
	steers  []wire.Steer
	events  chan wire.Frame
}

func newFake(agent string) *fake {
	body := []byte(`{"weft":1,"agents":[{"name":"` + agent + `"}]}`)
	return &fake{events: make(chan wire.Frame, 64), reg: wire.Registration{Placement: wire.PlacementLocal,
		Build:  wire.Build{Digest: "sha256:f0", WeftVersion: "v0.29.0"},
		Agents: []wire.AgentRegistration{{Name: agent, Manifest: body, ManifestHash: registry.ManifestHash(body)}}}}
}

func (f *fake) Register(context.Context) (wire.Registration, error) { return f.reg, nil }
func (f *fake) Dispatch(_ context.Context, c wire.Command) (wire.Ack, error) {
	f.mu.Lock()
	f.got = append(f.got, c)
	var ans func(wire.Command) (wire.Ack, error)
	if len(f.answers) > 0 {
		ans, f.answers = f.answers[0], f.answers[1:]
	}
	f.mu.Unlock()
	if ans != nil {
		return ans(c)
	}
	return wire.Ack{CommandID: c.CommandID, State: wire.AckAccepted}, nil
}
func (f *fake) Cancel(_ context.Context, c wire.Cancel) error {
	f.mu.Lock()
	f.cancels = append(f.cancels, c)
	f.mu.Unlock()
	return nil
}
func (f *fake) Events(ctx context.Context) iter.Seq2[wire.Frame, error] {
	return func(yield func(wire.Frame, error) bool) {
		for {
			select {
			case <-ctx.Done():
				return
			case fr := <-f.events:
				if !yield(fr, nil) {
					return
				}
			}
		}
	}
}
func (f *fake) Steer(_ context.Context, s wire.Steer) (wire.Ack, error) {
	f.mu.Lock()
	f.steers = append(f.steers, s)
	f.mu.Unlock()
	return wire.Ack{CommandID: s.CommandID, State: wire.AckAccepted, RunID: s.RunID}, nil
}
func (f *fake) Drain(context.Context, time.Time) error { return nil }
func (f *fake) send(a wire.Ack) {
	fr, err := wire.AckFrame(a)
	if err != nil {
		panic(err)
	}
	f.events <- fr
}
func (f *fake) commands() []wire.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]wire.Command(nil), f.got...)
}

type env struct {
	h   *hub.Hub
	log *events.Log
	l   *sessions.Ledger
	f   *fake
	s   tenant.Scope
	db  *sqlite.DB

	stop func()
}

func setup(t *testing.T, ttl time.Duration, f *fake, cfg ...func(*hub.Config)) *env {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	log := events.New(db)
	reg := registry.New(db, log)
	q := queue.New(db)
	l := sessions.New(db, log, reg, q)
	c := hub.Config{DB: db, Events: log, Queue: q, Registry: reg, Sink: l, LeaseTTL: ttl, Poll: 10 * time.Millisecond}
	for _, fn := range cfg {
		fn(&c)
	}
	h := hub.New(c)
	l.SetCanceler(h)
	e := &env{h: h, log: log, l: l, f: f, s: tenant.Default(), db: db}
	e.start()
	t.Cleanup(func() {
		e.stop()
		_ = h.Close(ctx, time.Now())
		_ = db.Close()
	})
	if _, _, err := h.Attach(ctx, tenant.Default(), f); err != nil {
		t.Fatal(err)
	}
	return e
}

// start runs the hub's claim loop; stop ends it and waits for it.
func (e *env) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.h.Run(ctx); close(done) }()
	e.stop = func() { cancel(); <-done }
}

func (e *env) admit(t *testing.T) string {
	t.Helper()
	return e.admitTo(t, "a")
}

func (e *env) admitTo(t *testing.T, agent string) string {
	t.Helper()
	run, err := e.l.Admit(context.Background(), e.s, events.System, sessions.AdmitRequest{Agent: agent, Input: wire.Input{Prompt: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (e *env) wait(t *testing.T, id string, cond func(sessions.Run) bool) sessions.Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		run, err := e.l.Get(context.Background(), e.s, id)
		if err != nil {
			t.Fatal(err)
		}
		if cond(run) {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s stuck at %+v", id, run)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func status(s string) func(sessions.Run) bool {
	return func(r sessions.Run) bool { return r.Status == s }
}

func waitCommands(t *testing.T, f *fake, n int) []wire.Command {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.commands()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d commands, want %d", len(f.commands()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return f.commands()
}

func TestAcksDriveTheLedger(t *testing.T) {
	e := setup(t, time.Second, newFake("a"))
	id := e.admit(t)
	cmd := waitCommands(t, e.f, 1)[0]
	if cmd.RunID != id || !wire.ValidCommandID(cmd.CommandID) || cmd.Validate() != nil {
		t.Fatalf("command = %+v", cmd)
	}
	e.f.send(wire.Ack{CommandID: "cmd_unknown", State: wire.AckFinished, Status: wire.StatusFailed}) // not ours: ignored
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckRunStarted, RunID: id})
	e.wait(t, id, status(sessions.StatusRunning))
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: id, Status: wire.StatusSucceeded})
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: id, Status: wire.StatusFailed, Error: "dup"})
	run := e.wait(t, id, status(sessions.StatusSucceeded))
	time.Sleep(50 * time.Millisecond)
	if again, _ := e.l.Get(context.Background(), e.s, id); again.Status != sessions.StatusSucceeded || run.Error != "" {
		t.Errorf("a duplicate finished changed the run: %+v", again)
	}
	if e.h.InFlight() != 0 {
		t.Errorf("in flight = %d", e.h.InFlight())
	}
}

// TestBusyRequeuesRejectedAndErrorsEnd: a busy answer hands the run
// back in its place (dispatched again as a new command, before the runs
// admitted after it, never marked lost); a rejection fails the run; a
// dispatch error loses it (at most once).
func TestBusyRequeuesRejectedAndErrorsEnd(t *testing.T) {
	f := newFake("a")
	f.answers = []func(wire.Command) (wire.Ack, error){
		func(c wire.Command) (wire.Ack, error) {
			return wire.Ack{CommandID: c.CommandID, State: wire.AckBusy}, nil
		},
		nil, // the busy run, again: accepted
		func(c wire.Command) (wire.Ack, error) {
			return wire.Ack{CommandID: c.CommandID, State: wire.AckRejected, Error: "not today"}, nil
		},
		func(c wire.Command) (wire.Ack, error) { return wire.Ack{}, errors.New("socket closed") },
	}
	e := setup(t, time.Second, f)
	busy := e.admit(t)
	cmds := waitCommands(t, f, 1)
	if cmds[0].RunID != busy {
		t.Fatal(cmds)
	}
	rejected := e.admit(t)
	broken := e.admit(t)
	cmds = waitCommands(t, f, 2)
	if cmds[1].RunID != busy || cmds[1].CommandID == cmds[0].CommandID {
		t.Fatalf("the busy run's second dispatch = %+v (the runs admitted after it went first?)", cmds[1])
	}
	if r := e.wait(t, rejected, status(sessions.StatusFailed)); !strings.Contains(r.Error, "rejected: not today") {
		t.Errorf("rejected = %+v", r)
	}
	if r := e.wait(t, broken, status(sessions.StatusFailed)); !strings.HasPrefix(r.Error, sessions.ErrWorkerLost) {
		t.Errorf("dispatch error = %+v", r)
	}
	if r, _ := e.l.Get(context.Background(), e.s, busy); r.Status != sessions.StatusQueued || r.Error != "" {
		t.Errorf("busy run = %+v", r)
	}
}

// A run longer than the lease stays leased while the hub holds it: the
// item is never claimed twice.
func TestLeaseOutlivesItsTTLWhileHeld(t *testing.T) {
	e := setup(t, 60*time.Millisecond, newFake("a"))
	id := e.admit(t)
	cmd := waitCommands(t, e.f, 1)[0]
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckRunStarted, RunID: id})
	time.Sleep(300 * time.Millisecond) // five TTLs
	if n := len(e.f.commands()); n != 1 {
		t.Fatalf("dispatched %d times", n)
	}
	if r, _ := e.l.Get(context.Background(), e.s, id); r.Status != sessions.StatusRunning {
		t.Fatalf("run = %+v", r)
	}
	// Cancel goes to the holder; its end is the worker's report.
	if _, err := e.l.Cancel(context.Background(), e.s, events.System, id, ""); err != nil {
		t.Fatal(err)
	}
	e.f.mu.Lock()
	cancels := append([]wire.Cancel(nil), e.f.cancels...)
	e.f.mu.Unlock()
	if len(cancels) != 1 || cancels[0].RunID != id || cancels[0].Cause != wire.CauseUser || !wire.ValidCommandID(cancels[0].CommandID) {
		t.Fatalf("cancels = %+v", cancels)
	}
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: id, Status: wire.StatusCanceled, Cause: wire.CauseUser})
	e.wait(t, id, status(sessions.StatusCancelled))
}

// TestUnreadableFinishedAckEndsTheRun: a finished ack this server cannot
// read still says the worker is done with the run: it ends, its outcome
// said to be unknown, instead of waiting out the silence bound.
func TestUnreadableFinishedAckEndsTheRun(t *testing.T) {
	e := setup(t, time.Second, newFake("a"))
	id := e.admit(t)
	cmd := waitCommands(t, e.f, 1)[0]
	e.f.events <- wire.Frame{Event: wire.EventAck} // names no run: logged only
	e.f.events <- wire.Frame{Event: wire.EventAck,
		Data: []byte(`{"command_id":"` + cmd.CommandID + `","state":"finished","status":"succeeded","usage":"lots"}`)}
	run := e.wait(t, id, status(sessions.StatusFailed))
	if !strings.HasPrefix(run.Error, sessions.ErrWorkerLost) || !strings.Contains(run.Error, "could not be read") {
		t.Errorf("run = %+v", run)
	}
}

// TestABuildOnAnOldWeftIsRefused: what a build on weft before 0.29
// records, this server cannot read. It is refused before anything of it
// is registered, whatever its placement.
func TestABuildOnAnOldWeftIsRefused(t *testing.T) {
	e := setup(t, time.Second, newFake("a"))
	old := newFake("old")
	old.reg.Build = wire.Build{Digest: "sha256:01d", WeftVersion: "v0.28.1"}
	_, _, err := e.h.Attach(context.Background(), e.s, old)
	if err == nil || !strings.Contains(err.Error(), "v0.28.1") || !strings.Contains(err.Error(), "rebuild it") {
		t.Fatalf("Attach = %v, want a refusal that names the version and says to rebuild", err)
	}
	if _, err := e.l.Admit(context.Background(), e.s, events.System, sessions.AdmitRequest{Agent: "old", Input: wire.Input{Prompt: "x"}}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the refused build's agent: %v, want it unknown", err)
	}
}

// hangingFake is a build that does not come up: a command waits for up,
// or for the hub to stop, and is then answered as worker/local does.
type hangingFake struct {
	*fake
	up chan struct{}
}

func newHanging(agent, digest string) *hangingFake {
	f := newFake(agent)
	f.reg.Build.Digest = digest
	return &hangingFake{fake: f, up: make(chan struct{})}
}

func (h *hangingFake) Dispatch(ctx context.Context, c wire.Command) (wire.Ack, error) {
	ack, err := h.fake.Dispatch(ctx, c)
	select {
	case <-h.up:
		return ack, err
	case <-ctx.Done():
		return wire.Ack{CommandID: c.CommandID, State: wire.AckBusy}, nil
	}
}

// TestAHangingBuildHoldsUpNoOtherAgent: while one build does not answer,
// the runs of another start. The hanging one is handed a single run; the
// rest stay in the queue and reach it in their order once it answers.
func TestAHangingBuildHoldsUpNoOtherAgent(t *testing.T) {
	e := setup(t, time.Second, newFake("a"))
	slow := newHanging("slow", "sha256:5108")
	if _, _, err := e.h.Attach(context.Background(), e.s, slow); err != nil {
		t.Fatal(err)
	}
	var want []string
	for range 3 {
		want = append(want, e.admitTo(t, "slow"))
	}
	waitCommands(t, slow.fake, 1)
	for n := range 3 {
		id := e.admit(t)
		if got := waitCommands(t, e.f, n+1)[n].RunID; got != id {
			t.Fatalf("command %d is for %s, want %s", n, got, id)
		}
	}
	if n := len(slow.commands()); n != 1 {
		t.Errorf("the hanging build was handed %d runs, want 1", n)
	}
	close(slow.up)
	for i, c := range waitCommands(t, slow.fake, 3) {
		if c.RunID != want[i] {
			t.Errorf("command %d is for %s, want %s (admit order)", i, c.RunID, want[i])
		}
	}
}

// TestStoppingReturnsARunOnItsWay: the hub stops while a build hangs.
// Run returns only once the run is back in the queue, never sent.
func TestStoppingReturnsARunOnItsWay(t *testing.T) {
	e := setup(t, time.Second, newFake("a"))
	slow := newHanging("slow", "sha256:5108")
	if _, _, err := e.h.Attach(context.Background(), e.s, slow); err != nil {
		t.Fatal(err)
	}
	e.admitTo(t, "slow")
	waitCommands(t, slow.fake, 1)
	e.stop()
	var item, command string
	if err := e.db.Read(context.Background(), func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT q.status, r.command_id FROM queue_items q JOIN runs r ON r.queue_item = q.id`).Scan(&item, &command)
	}); err != nil || item != queue.StatusReady || command != "" {
		t.Errorf("item %s, command %q (%v), want it ready and never dispatched", item, command, err)
	}
}

// TestAResumeThatCannotStartFails: the run a resume continues is gone.
// The resume ends failed, with the reason, as its queue item does.
func TestAResumeThatCannotStartFails(t *testing.T) {
	ctx := context.Background()
	e := setup(t, time.Second, newFake("a"))
	id, cmd := running(t, e)
	e.f.send(wire.Ack{CommandID: cmd.CommandID, State: wire.AckFinished, RunID: id, Status: wire.StatusParked,
		Checkpoint: []byte(`{}`), Pending: []wire.PendingCall{{CallID: "call_1", Tool: "refund"}}})
	e.wait(t, id, status(sessions.StatusParked))
	page, err := e.l.Approvals(ctx, e.s, sessions.ApprovalQuery{RunID: id})
	if err != nil || len(page.Approvals) != 1 {
		t.Fatalf("approvals = %+v, %v", page, err)
	}
	e.stop() // the hub must not take the resume before the run is gone
	a := page.Approvals[0]
	d, err := e.l.Decide(ctx, e.s, events.System, a.ID, "approve", "", "", a.ArgsSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.InTx(ctx, func(tx store.Tx) error {
		if _, err := store.Exec(tx, `DELETE FROM approvals WHERE run_id = ?`, id); err != nil {
			return err
		}
		_, err := store.Exec(tx, `DELETE FROM runs WHERE id = ?`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.start()
	r := e.wait(t, d.ResumedBy, status(sessions.StatusFailed))
	if !strings.Contains(r.Error, id) || !strings.Contains(r.Error, "none of the decided calls ran") || !r.NeverRan() {
		t.Errorf("resume = %+v, want the reason and that no decided call ran", r)
	}
	if n := len(e.f.commands()); n != 1 {
		t.Errorf("%d commands, want the first run's only", n)
	}
	var item string
	if err := e.db.Read(ctx, func(tx store.Tx) error {
		return store.QueryRow(tx, `SELECT q.status FROM queue_items q JOIN runs r ON r.queue_item = q.id WHERE r.id = ?`, r.ID).Scan(&item)
	}); err != nil || item != queue.StatusFailed {
		t.Errorf("its item is %s (%v)", item, err)
	}
}
