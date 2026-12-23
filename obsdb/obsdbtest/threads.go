package obsdbtest

import (
	"context"
	"flag"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/thread"
	"github.com/weftbase/weft/thread/threadtest"
)

// Threads runs real weft/thread sessions for a test that reads their
// telemetry: a memory Storage and one Worker that stops with the test.
// The Storage's secret is fixed and every Send carries its own
// idempotency key (m1, m2, … in call order), so turn ids and their trace
// ids are the same on every run; weft draws the ids of steps, waits and
// records at random.
type Threads struct {
	*thread.Storage
	Worker *thread.Worker
	t      testing.TB
	sent   int
}

type fixedKey struct{}

func (fixedKey) Secret(context.Context, string) ([]byte, error) {
	return []byte("obsdbtest fixed session secret"), nil
}

// NewThreads serves defs on a new Storage built with opts.
func NewThreads(t testing.TB, defs []*thread.Definition, opts ...thread.StorageOption) *Threads {
	t.Helper()
	h := NewIdleThreads(t, defs, opts...)
	h.Run()
	return h
}

// NewIdleThreads is NewThreads with the Worker not started: the test
// wakes its sessions itself (Worker.Wake) until it calls Run.
func NewIdleThreads(t testing.TB, defs []*thread.Definition, opts ...thread.StorageOption) *Threads {
	t.Helper()
	st := thread.Memory(append([]thread.StorageOption{thread.Keys(fixedKey{})}, opts...)...)
	t.Cleanup(func() { _ = st.Close() })
	w, err := thread.NewWorker(st, defs...)
	if err != nil {
		t.Fatal(err)
	}
	return &Threads{Storage: st, Worker: w, t: t}
}

// Run runs the Worker until the test ends.
func (h *Threads) Run() {
	h.t.Helper()
	threadtest.RunWorker(h.t, h.Worker)
}

// Define is thread.Define under the agent's own name.
func Define(t testing.TB, name string, a *core.Agent, opts ...thread.DefineOption) *thread.Definition {
	t.Helper()
	def, err := thread.Define(name, a, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// Start creates the session ns/id of def.
func (h *Threads) Start(ns, id string, def *thread.Definition, opts ...thread.StartOption) *thread.Session {
	h.t.Helper()
	s := h.Session(thread.SessionKey{Namespace: ns, ID: id})
	if created, err := s.Start(context.Background(), def, opts...); err != nil || !created {
		h.t.Fatalf("start %s/%s: created %v, %v", ns, id, created, err)
	}
	return s
}

// Send sends text and returns its turn at once.
func (h *Threads) Send(s *thread.Session, text string, opts ...thread.SendOption) *thread.Turn {
	h.t.Helper()
	h.sent++
	opts = append(opts, thread.IdempotencyKey(fmt.Sprintf("m%d", h.sent)))
	turn, err := s.Send(context.Background(), core.User(text), opts...)
	if err != nil {
		h.t.Fatal(err)
	}
	return turn
}

// Ask sends text and waits until its turn answered or waits for a
// person, and the Worker is idle: what comes next runs in a wake of its
// own, on every run of the test.
func (h *Threads) Ask(s *thread.Session, text string, opts ...thread.SendOption) thread.Result {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := h.Send(s, text, opts...).Wait(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	h.Idle()
	return res
}

// Approval is the session's open approval of call id.
func (h *Threads) Approval(s *thread.Session, id string) thread.ToolApproval {
	h.t.Helper()
	open, err := s.ToolApprovals(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, a := range open {
		if a.Call.ID == id {
			return a
		}
	}
	h.t.Fatalf("no open approval for call %s in %+v", id, open)
	return thread.ToolApproval{}
}

// Decide is the handle that answers the session's open approval of call id.
func (h *Threads) Decide(s *thread.Session, id string) *thread.ToolApprovalHandle {
	h.t.Helper()
	return h.ToolApproval(h.Approval(s, id).ID)
}

// Child is the id of the one child session of s.
func (h *Threads) Child(s *thread.Session) string {
	h.t.Helper()
	var ids []string
	for c, err := range s.Children(context.Background()) {
		if err != nil {
			h.t.Fatal(err)
		}
		ids = append(ids, c.Key.ID)
	}
	if len(ids) != 1 {
		h.t.Fatalf("children %v, want one", ids)
	}
	return ids[0]
}

// Idle waits until the Worker has nothing left to do and every session
// record it decided is with the pipeline.
func (h *Threads) Idle() {
	h.t.Helper()
	threadtest.WaitIdle(h.t, h.Worker)
}

// Must fails the test on err: for a session verb that returns an error
// alone.
func (h *Threads) Must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// Pending runs an assertion this port has not reached yet: item names
// the plan item that makes it hold. fn reports through the TB it is
// given. The test fails when fn passes, so no marker outlives its item.
func Pending(t *testing.T, item string, fn func(t testing.TB)) {
	t.Helper()
	if f := flag.Lookup("update"); f != nil && f.Value.String() == "true" {
		return // -update writes what the code answers: never into a pending golden
	}
	p := &pendingTB{TB: t}
	done := make(chan struct{})
	go func() { // its own goroutine: a Fatal ends it alone
		defer close(done)
		fn(p)
	}()
	<-done
	if p.Failed() {
		t.Logf("pending %s: %s", item, p.first)
		return
	}
	t.Errorf("pending %s now passes: remove the marker", item)
}

// pendingTB records the failures of a Pending body in place of the test's.
type pendingTB struct {
	testing.TB
	mu    sync.Mutex
	bad   bool
	first string
}

func (p *pendingTB) note(msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.bad {
		p.bad, p.first = true, msg
	}
}

func (p *pendingTB) Failed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bad
}

func (p *pendingTB) Fail()                     { p.note("failed") }
func (p *pendingTB) FailNow()                  { p.note("failed"); runtime.Goexit() }
func (p *pendingTB) Error(a ...any)            { p.note(fmt.Sprintln(a...)) }
func (p *pendingTB) Errorf(f string, a ...any) { p.note(fmt.Sprintf(f, a...)) }
func (p *pendingTB) Fatal(a ...any)            { p.note(fmt.Sprintln(a...)); runtime.Goexit() }
func (p *pendingTB) Fatalf(f string, a ...any) { p.note(fmt.Sprintf(f, a...)); runtime.Goexit() }
