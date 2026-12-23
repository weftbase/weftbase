// Package hub is the server side of the worker link: it attaches
// executors (registering their builds and agents, which creates the
// AgentVersions), claims queue items for the versions they serve,
// routes each to a worker by (AgentVersion, lease holder), dispatches
// it at most once, and turns the workers' acks into run ledger changes
// through a worker.RunSink.
//
// The queue is the durable state: an item stays leased while its run
// is in a worker's hands, the lease is extended while the worker beats,
// and the run's end completes the item in the same transaction as the
// ledger change. What the hub keeps in memory (the runs in flight on
// this node) is rebuilt by expiry: after a restart an in-flight item's
// lease runs out, and its run is marked lost, whether or not a worker
// serves it now — never sent twice.
//
// The claim loop waits for no worker: a command is sent, and its answer
// awaited, beside it. A worker is handed one run at a time.
//
// A run is also lost, at once, when its worker's link ends with the
// worker (an executor's disconnected frame with lost set: a local child
// exited), and when its worker stops acking it for longer than
// max(Silence, three of the worker's heartbeats). Every link that ends
// writes worker.disconnected to the outbox.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/weftbase/weftbase/client/ulid"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/queue"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/worker"
)

// Config is what a hub runs over.
type Config struct {
	DB       store.Runner
	Events   *events.Log
	Queue    *queue.Queue
	Registry *registry.Registry
	Sink     worker.RunSink
	// Owner names this node's claims (default: a fresh id).
	Owner string
	// LeaseTTL is a claimed item's lease (default queue.DefaultTTL).
	LeaseTTL time.Duration
	// Poll is how often the claim loop looks without a wake (default
	// 250 ms).
	Poll time.Duration
	// Silence is how long a run in a worker's hands may go without an
	// ack (run_started, heartbeat) before it is lost: the longer of it
	// and three of the worker's heartbeats (default 10 min, P§6.3).
	Silence time.Duration
	Logger  *slog.Logger
}

// DefaultSilence is Config.Silence's default.
const DefaultSilence = 10 * time.Minute

// ErrNotHeld is SteerRun's error for a run no worker attached to this
// node holds, or whose worker refused the steer.
var ErrNotHeld = errors.New("hub: the run is not in a worker's hands")

// Hub dispatches queued runs to attached executors.
type Hub struct {
	c      Config
	log    *slog.Logger
	router worker.Router

	base context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
	// sends are the commands on their way to a worker; Run waits for them.
	sends sync.WaitGroup

	mu     sync.Mutex
	flight map[string]*flight // by command id
	byRun  map[string]string  // run id → command id
}

type flight struct {
	lease queue.Lease // guarded by Hub.mu (extend moves it)
	// scope and route are the lease's, fixed: read without the lock.
	scope  tenant.Scope
	route  string
	runID  string
	worker *worker.Worker
	// heard is when the worker last acked the run.
	heard time.Time
}

// New returns a hub. Close stops it.
func New(c Config) *Hub {
	if c.Owner == "" {
		c.Owner = "node_" + ulid.New()
	}
	if c.LeaseTTL <= 0 {
		c.LeaseTTL = queue.DefaultTTL
	}
	if c.Poll <= 0 {
		c.Poll = 250 * time.Millisecond
	}
	if c.Silence <= 0 {
		c.Silence = DefaultSilence
	}
	h := &Hub{c: c, log: c.Logger, flight: map[string]*flight{}, byRun: map[string]string{}}
	if h.log == nil {
		h.log = slog.Default()
	}
	h.base, h.stop = context.WithCancel(context.Background())
	return h
}

// Router is the hub's router (its attached workers).
func (h *Hub) Router() *worker.Router { return &h.router }

// Attach registers ex in scope s — its build and agents, creating the
// AgentVersions it serves — and starts consuming its acks. It returns
// the worker with its versions. A build on a weft this server no longer
// reads is refused (worker.CheckWeft).
func (h *Hub) Attach(ctx context.Context, s tenant.Scope, ex worker.Executor) (*worker.Worker, []registry.Version, error) {
	reg, err := ex.Register(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: register: %w", err)
	}
	if err := reg.Validate(); err != nil {
		return nil, nil, err
	}
	if _, err := worker.CheckWeft(reg.Build.WeftVersion); err != nil {
		return nil, nil, fmt.Errorf("hub: register: %w", err)
	}
	specs := make([]registry.AgentSpec, len(reg.Agents))
	for i, a := range reg.Agents {
		specs[i] = registry.AgentSpec{Name: a.Name, Manifest: a.Manifest, ManifestHash: a.ManifestHash}
	}
	w := &worker.Worker{ID: reg.WorkerID, Exec: ex, Registration: reg, Scope: s}
	if w.ID == "" {
		w.ID = "wk_" + ulid.New()
	}
	var versions []registry.Version
	err = h.c.DB.InTx(ctx, func(tx store.Tx) error {
		kind := reg.Build.Kind
		if kind == "" {
			kind = wire.BuildExternal
		}
		var err error
		if versions, err = h.c.Registry.Register(tx, s, reg.Build.Digest, kind, specs); err != nil {
			return err
		}
		if err := h.c.Registry.SetPlacement(tx, s, reg.Build.Digest, reg.Placement); err != nil {
			return err
		}
		ids := make([]string, len(versions))
		for i, v := range versions {
			ids[i] = v.ID
		}
		_, err = h.c.Events.Emit(tx, s, events.Event{Type: events.WorkerRegistered, ResourceKind: "worker", ResourceID: w.ID},
			map[string]any{"worker": w.ID, "placement": reg.Placement, "build_digest": reg.Build.Digest, "versions": ids})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	conc := map[string]int{}
	for _, a := range reg.Agents {
		conc[a.Name] = a.Concurrency
	}
	w.Capacity = map[string]int{}
	for _, v := range versions {
		w.Versions = append(w.Versions, v.ID)
		if c := conc[v.Agent]; c > 0 {
			w.Capacity[v.ID] = c
		}
	}
	h.router.Add(w)
	h.wg.Add(1)
	go h.consume(w)
	h.c.Queue.Poke()
	return w, versions, nil
}

// Detach gives ex's workers no more runs. The runs they hold report as
// before; a worker is gone from the router once its event stream ends.
func (h *Hub) Detach(ex worker.Executor) {
	for _, w := range h.router.Workers() {
		if w.Exec == ex {
			h.router.Leave(w)
		}
	}
}

// Run claims and dispatches until ctx ends, and looks after the leases
// (leaseLoop). It returns once no command is on its way any more.
func (h *Hub) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-h.base.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		h.leaseLoop(ctx)
	}()
	defer wg.Wait()
	defer h.sends.Wait()
	poll := time.NewTicker(h.c.Poll)
	defer poll.Stop()
	for {
		for h.claimOne(ctx) {
		}
		select {
		case <-ctx.Done():
			return nil
		case <-h.c.Queue.Wake():
		case <-poll.C:
		}
	}
}

// claimOne claims and dispatches one item; false when there was none
// (or the hub is stopping).
func (h *Hub) claimOne(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	l, err := h.c.Queue.Claim(ctx, queue.ClaimFilter{Owner: h.c.Owner, Kinds: []string{queue.KindRun, queue.KindResume},
		Routes: h.router.Ready(time.Now()), TTL: h.c.LeaseTTL})
	if errors.Is(err, queue.ErrEmpty) {
		return false
	}
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("hub: claim failed", "err", err)
		}
		return false
	}
	h.dispatch(ctx, l)
	return true
}

// dispatch records that l's run goes to a worker and starts sending it.
func (h *Hub) dispatch(ctx context.Context, l queue.Lease) {
	w, ok := h.router.Pick(l.Route, "")
	if !ok { // the worker left (or filled) between the claim and now
		h.handBack(l, nil)
		return
	}
	cmdID := wire.NewCommandID()
	var cmd wire.Command
	err := h.c.DB.InTx(ctx, func(tx store.Tx) error {
		var ok bool
		var err error
		cmd, ok, err = h.c.Sink.Prepare(tx, l.Scope, l.Payload, cmdID, w.ID)
		if err != nil || ok {
			return err
		}
		return h.c.Queue.Done(tx, l)
	})
	if err != nil {
		if ctx.Err() != nil { // the hub is stopping: nothing is wrong with the run
			h.handBack(l, nil)
			return
		}
		h.log.Warn("hub: prepare failed", "item", l.ID, "err", err)
		h.fail(ctx, l, err.Error())
		return
	}
	if cmd.CommandID == "" {
		return // nothing to send: done above
	}
	f := &flight{lease: l, scope: l.Scope, route: l.Route, runID: cmd.RunID, worker: w, heard: time.Now()}
	h.mu.Lock()
	h.flight[cmdID], h.byRun[cmd.RunID] = f, cmdID
	h.mu.Unlock()
	h.router.Hold(w, l.Route, 1)
	h.router.Handing(w, true)
	h.sends.Add(1)
	go func() {
		defer h.sends.Done()
		h.send(ctx, f, cmd)
		h.router.Handing(w, false)
		h.c.Queue.Poke() // it can be handed the next one
	}()
}

// send hands cmd to f's worker and records its answer.
func (h *Hub) send(ctx context.Context, f *flight, cmd wire.Command) {
	ack, err := f.worker.Exec.Dispatch(ctx, cmd)
	switch {
	case err != nil:
		// The worker may or may not have it: at most once, so lost.
		h.end(f, func(tx store.Tx) error { return h.c.Sink.Lost(tx, f.scope, f.runID, "dispatch failed: "+err.Error()) })
	case ack.State == wire.AckAccepted:
		// Running: its acks arrive through Events.
	case ack.State == wire.AckBusy:
		// Unrun: back in its place, the route paused on this worker
		// until one of its runs ends (or busyPause), so the claim loop
		// neither spins on it nor lets later items overtake it.
		if !h.forget(f) {
			return // its end was recorded meanwhile
		}
		h.router.Pause(f.worker, f.route, time.Now().Add(busyPause))
		h.mu.Lock()
		l := f.lease
		h.mu.Unlock()
		h.handBack(l, func(tx store.Tx) error { return h.c.Sink.Undispatched(tx, f.scope, f.runID) })
	default: // rejected, or an answer that is not one
		why := ack.Error
		if ack.State != wire.AckRejected {
			why = "unexpected ack state " + string(ack.State)
		}
		h.end(f, func(tx store.Tx) error { return h.c.Sink.Rejected(tx, f.scope, f.runID, why) })
	}
}

// busyPause is how long a route stays off a worker that answered busy
// when none of its runs of that version ends sooner.
const busyPause = time.Second

// handBack returns l's item unworked, keeping its place in the queue,
// and then runs undo (the ledger forgetting the dispatch) in the same
// transaction. It does not take the claim loop's context and retries:
// an item left leased with its run still marked dispatched would be
// reclaimed after its lease and lost ("outcome unknown") although it
// never ran.
func (h *Hub) handBack(l queue.Lease, undo func(tx store.Tx) error) {
	var err error
	for attempt := range 5 {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 50 * time.Millisecond):
			case <-h.base.Done():
			}
		}
		err = h.c.DB.InTx(context.Background(), func(tx store.Tx) error {
			if err := h.c.Queue.Return(tx, l); err != nil || undo == nil {
				return err
			}
			return undo(tx)
		})
		if err == nil || errors.Is(err, queue.ErrLeaseLost) {
			return
		}
	}
	h.log.Error("hub: handing an unrun item back failed", "item", l.ID, "err", err)
}

// fail puts back an item whose run could not be prepared, to be tried
// again in a second; at its last attempt it fails the item and, in the
// same transaction, its run.
func (h *Hub) fail(ctx context.Context, l queue.Lease, why string) {
	err := h.c.DB.InTx(ctx, func(tx store.Tx) error {
		final, err := h.c.Queue.Fail(tx, l, why, time.Second)
		if err != nil || !final {
			return err
		}
		return h.c.Sink.Unstartable(tx, l.Scope, l.Payload, why)
	})
	if err != nil { // the item is taken up again when its lease expires
		h.log.Warn("hub: recording a failed prepare failed", "item", l.ID, "err", err)
	}
}

// forget drops f from the flights; false when it was gone already (an
// end raced another: the first one wins).
func (h *Hub) forget(f *flight) bool {
	h.mu.Lock()
	found := false
	for id, x := range h.flight {
		if x == f {
			delete(h.flight, id)
			found = true
		}
	}
	if h.byRun[f.runID] != "" && h.flight[h.byRun[f.runID]] == nil {
		delete(h.byRun, f.runID)
	}
	h.mu.Unlock()
	if found {
		h.router.Hold(f.worker, f.route, -1)
		h.c.Queue.Poke() // a slot is free: claim now
	}
	return found
}

// end records a run's end (change) and completes its item, in one
// transaction, and forgets the flight. When the lease was lost (the
// item was claimed again elsewhere) the end is still recorded.
func (h *Hub) end(f *flight, change func(tx store.Tx) error) {
	if !h.forget(f) {
		return
	}
	// Forgotten, f is extended no more; an extension already under way
	// may still move the fence, which the retry below absorbs.
	h.mu.Lock()
	lease := f.lease
	h.mu.Unlock()
	ctx := context.Background()
	err := h.c.DB.InTx(ctx, func(tx store.Tx) error {
		if err := change(tx); err != nil {
			return err
		}
		return h.c.Queue.Done(tx, lease)
	})
	if errors.Is(err, queue.ErrLeaseLost) {
		err = h.c.DB.InTx(ctx, change)
	}
	if err != nil {
		h.log.Warn("hub: recording a run's end failed", "run", f.runID, "err", err)
	}
}

// consume reads a worker's acks until the hub closes. A disconnected
// frame records worker.disconnected (and, when the runs went with the
// worker, loses them); an event stream that ends before the hub stops
// is a worker gone for good: it is detached and its runs are lost.
func (h *Hub) consume(w *worker.Worker) {
	defer h.wg.Done()
	for fr, err := range w.Exec.Events(h.base) {
		if err != nil {
			h.log.Warn("hub: worker stream", "worker", w.ID, "err", err)
			continue
		}
		switch fr.Event {
		case wire.EventAck:
			var ack wire.Ack
			if err := fr.Decode(&ack); err != nil {
				h.unreadable(w, ack, err)
				continue
			}
			h.onAck(w, ack)
		case wire.EventDisconnected:
			var d wire.Disconnected
			_ = fr.Decode(&d)
			h.disconnected(w, d)
		}
	}
	if h.base.Err() == nil {
		h.router.Remove(w.ID)
		h.disconnected(w, wire.Disconnected{Reason: "the worker's event stream ended", Lost: true})
	}
}

// unreadable handles an ack that did not decode; ack holds the fields
// that did. A finished one still says the holder is done with its run,
// so the run is lost now, not after the silence bound; an ack that names
// no run can only be logged.
func (h *Hub) unreadable(w *worker.Worker, ack wire.Ack, err error) {
	h.log.Warn("hub: malformed ack", "worker", w.ID, "run", ack.RunID, "err", err)
	f := h.heldBy(w, ack)
	if f == nil || ack.State != wire.AckFinished {
		return
	}
	h.end(f, func(tx store.Tx) error {
		return h.c.Sink.Lost(tx, f.scope, f.runID, "the worker's finished ack could not be read: "+err.Error())
	})
}

// disconnected records that w's link ended (worker.disconnected) and,
// when its runs ended with it, loses them.
func (h *Hub) disconnected(w *worker.Worker, d wire.Disconnected) {
	var lost []string
	if d.Lost {
		h.mu.Lock()
		var fs []*flight
		for _, f := range h.flight {
			if f.worker == w {
				fs = append(fs, f)
				lost = append(lost, f.runID)
			}
		}
		h.mu.Unlock()
		for _, f := range fs {
			s := f.scope
			h.end(f, func(tx store.Tx) error { return h.c.Sink.Lost(tx, s, f.runID, "the worker disconnected: "+d.Reason) })
		}
	}
	err := h.c.DB.InTx(context.Background(), func(tx store.Tx) error {
		_, err := h.c.Events.Emit(tx, w.Scope, events.Event{Type: events.WorkerDisconnected, ResourceKind: "worker", ResourceID: w.ID},
			map[string]any{"worker": w.ID, "build_digest": w.Registration.Build.Digest, "reason": d.Reason, "lost_runs": lost})
		return err
	})
	if err != nil {
		h.log.Warn("hub: recording a disconnect failed", "worker", w.ID, "err", err)
	}
}

// heldBy is the run in flight that w's ack is about; nil when there is
// none (any more: a late ack after an end or a restart), or when another
// worker holds it: only the holder reports a run.
func (h *Hub) heldBy(w *worker.Worker, ack wire.Ack) *flight {
	h.mu.Lock()
	f := h.flight[ack.CommandID]
	h.mu.Unlock()
	if f != nil && f.worker.ID != w.ID {
		h.log.Warn("hub: an ack for a run another worker holds was ignored", "worker", w.ID, "holder", f.worker.ID, "run", f.runID, "state", ack.State)
		return nil
	}
	return f
}

func (h *Hub) onAck(w *worker.Worker, ack wire.Ack) {
	f := h.heldBy(w, ack)
	if f == nil {
		return
	}
	s := f.scope
	if ack.State == wire.AckRunStarted || ack.State == wire.AckHeartbeat || ack.State == wire.AckAccepted {
		h.mu.Lock()
		f.heard = time.Now()
		h.mu.Unlock()
	}
	switch ack.State {
	case wire.AckRunStarted:
		if err := h.c.DB.InTx(context.Background(), func(tx store.Tx) error { return h.c.Sink.Started(tx, s, f.runID) }); err != nil {
			h.log.Warn("hub: run started", "run", f.runID, "err", err)
		}
	case wire.AckHeartbeat:
		h.extend(f)
	case wire.AckFinished:
		h.end(f, func(tx store.Tx) error { return h.c.Sink.Finished(tx, s, f.runID, ack) })
	case wire.AckRejected:
		h.end(f, func(tx store.Tx) error { return h.c.Sink.Rejected(tx, s, f.runID, ack.Error) })
	}
}

func (h *Hub) extend(f *flight) {
	h.mu.Lock()
	l := f.lease
	h.mu.Unlock()
	err := h.c.Queue.Extend(context.Background(), &l, h.c.LeaseTTL)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err == nil {
		f.lease = l
		return
	}
	if errors.Is(err, queue.ErrLeaseLost) {
		h.log.Warn("hub: lease lost while the run was in flight", "run", f.runID)
	}
}

// silence is how long f may go unheard before its run is lost.
func (h *Hub) silence(f *flight) time.Duration {
	return max(h.c.Silence, 3*time.Duration(f.worker.Registration.HeartbeatMS)*time.Millisecond)
}

// leaseLoop keeps the leases of in-flight runs alive between
// heartbeats (a lease outlives this node by at most one TTL), loses a
// run whose worker went silent on it, and settles the items whose lease
// expired.
func (h *Hub) leaseLoop(ctx context.Context) {
	t := time.NewTicker(max(h.c.LeaseTTL/3, 10*time.Millisecond))
	defer t.Stop()
	for {
		h.mu.Lock()
		fs := make([]*flight, 0, len(h.flight))
		var silent []*flight
		for _, f := range h.flight {
			if time.Since(f.heard) > h.silence(f) {
				silent = append(silent, f)
				continue
			}
			fs = append(fs, f)
		}
		h.mu.Unlock()
		for _, f := range fs {
			h.extend(f)
		}
		for _, f := range silent {
			s, why := f.scope, fmt.Sprintf("no ack from the worker in %s", h.silence(f))
			h.end(f, func(tx store.Tx) error { return h.c.Sink.Lost(tx, s, f.runID, why) })
		}
		for h.settleExpired(ctx) { // after this node's own were extended
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// settleExpired takes one item whose holder let its lease expire,
// whatever its route: no worker need serve it for its run to end. A run
// that was in a worker's hands is lost; one that never was goes back to
// its place in the queue. False when there was none, or it failed.
func (h *Hub) settleExpired(ctx context.Context) bool {
	l, err := h.c.Queue.Claim(ctx, queue.ClaimFilter{Owner: h.c.Owner, Kinds: []string{queue.KindRun, queue.KindResume},
		Expired: true, TTL: h.c.LeaseTTL})
	if errors.Is(err, queue.ErrEmpty) {
		return false
	}
	if err == nil {
		err = h.c.DB.InTx(ctx, func(tx store.Tx) error {
			done, err := h.c.Sink.Expired(tx, l.Scope, l.Payload)
			if err != nil {
				return err
			}
			if done {
				return h.c.Queue.Done(tx, l)
			}
			return h.c.Queue.Return(tx, l)
		})
	}
	if err != nil && ctx.Err() == nil {
		h.log.Warn("hub: settling an expired lease failed", "item", l.ID, "err", err)
	}
	return err == nil
}

// CancelRun sends a cancel to the worker holding runID (sessions'
// Canceler). A run not in flight on this node is ignored.
func (h *Hub) CancelRun(ctx context.Context, _ tenant.Scope, runID, cause string) error {
	h.mu.Lock()
	f := h.flight[h.byRun[runID]]
	h.mu.Unlock()
	if f == nil {
		return nil
	}
	return f.worker.Exec.Cancel(ctx, wire.Cancel{CommandID: wire.NewCommandID(), RunID: runID, Cause: cause})
}

// SteerRun delivers user messages to the worker holding runID
// (sessions' Steerer). A run not in a worker's hands on this node, or
// whose worker refused the steer, is ErrNotHeld.
func (h *Hub) SteerRun(ctx context.Context, _ tenant.Scope, runID string, messages []json.RawMessage) error {
	h.mu.Lock()
	f := h.flight[h.byRun[runID]]
	h.mu.Unlock()
	if f == nil {
		return fmt.Errorf("%w: %s", ErrNotHeld, runID)
	}
	ack, err := f.worker.Exec.Steer(ctx, wire.Steer{CommandID: wire.NewCommandID(), RunID: runID, Messages: messages})
	if err != nil {
		return err
	}
	if ack.State != wire.AckAccepted {
		return fmt.Errorf("%w: the worker refused the steer: %s", ErrNotHeld, ack.Error)
	}
	return nil
}

// InFlight is the number of runs in workers' hands on this node.
func (h *Hub) InFlight() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.flight)
}

// Close drains every attached worker by deadline, all at once (their
// last acks are recorded), then stops consuming. Call it after Run returned and
// before the stores close.
func (h *Hub) Close(ctx context.Context, deadline time.Time) error {
	ws := h.router.Workers()
	errs := make([]error, len(ws))
	var wg sync.WaitGroup
	for i, w := range ws {
		wg.Go(func() { errs[i] = w.Exec.Drain(ctx, deadline) })
	}
	wg.Wait()
	// Let the consumers record what the drain produced, the end of a
	// worker that had to be killed included; a run no one reports within
	// a second is given up: its lease expires and the next claim marks it
	// lost.
	giveUp := time.Now().Add(time.Second)
	for h.InFlight() > 0 && time.Now().Before(giveUp) && ctx.Err() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	h.stop()
	h.wg.Wait()
	return errors.Join(errs...)
}
