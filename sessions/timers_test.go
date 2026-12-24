package sessions_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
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
	"github.com/weftbase/weftbase/tenant"
)

// clock is a test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fire fires every due timer, as the scheduler's timer loop does.
func (f *fixture) fire(t *testing.T) int {
	t.Helper()
	due, err := f.q.Due(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, tm := range due {
		f.tx(t, func(tx store.Tx) error {
			ok, err := f.q.Fire(tx, tm.ID)
			if err != nil || !ok {
				return err
			}
			return f.l.OnTimer(tx, tm)
		})
	}
	return len(due)
}

func (f *fixture) park(t *testing.T, ctx context.Context) sessions.Run {
	t.Helper()
	run, err := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "refund 42"}})
	if err != nil {
		t.Fatal(err)
	}
	lease, _, ok := f.claim(t)
	if !ok {
		t.Fatal("nothing to dispatch")
	}
	f.tx(t, func(tx store.Tx) error { // the end and the item's completion, as the hub records them
		if err := f.l.Finished(tx, f.s, run.ID, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{"messages":[]}`),
			Pending: []wire.PendingCall{{CallID: "call_1", Tool: "refund"}}}); err != nil {
			return err
		}
		return f.q.Done(tx, lease)
	})
	got, _ := f.l.Get(ctx, f.s, run.ID)
	if got.Status != sessions.StatusParked || got.ParkedAt == nil {
		t.Fatalf("parked = %+v", got)
	}
	return got
}

func TestQueueTTLFailsAnUnservedRun(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{QueueTTL: time.Hour, MaxPinAge: -1}))
	unserved, err := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "a"}})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.fire(t); n != 0 {
		t.Fatalf("%d timers fired before their time", n)
	}
	c.add(2 * time.Hour)
	f.fire(t)
	got, _ := f.l.Get(ctx, f.s, unserved.ID)
	if got.Status != sessions.StatusFailed || !strings.HasPrefix(got.Error, sessions.ErrWorkerLost) || !strings.Contains(got.Error, "time-to-live") {
		t.Fatalf("after the queue TTL = %+v", got)
	}
	if _, err := f.q.Claim(ctx, queue.ClaimFilter{Owner: "x"}); !errors.Is(err, queue.ErrEmpty) {
		t.Errorf("its queue item is still claimable: %v", err)
	}
	if ts := strings.Join(f.types(t, unserved.ID), ","); ts != "run.queued,run.failed" {
		t.Errorf("events = %s", ts)
	}

	// A run dispatched before its time-to-live is left to its worker.
	held, _ := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "b"}})
	f.claim(t)
	c.add(2 * time.Hour)
	f.fire(t)
	if got, _ := f.l.Get(ctx, f.s, held.ID); got.Status != sessions.StatusQueued {
		t.Errorf("a dispatched run after the TTL = %+v", got)
	}
}

func TestApprovalExpiryDenies(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{ApprovalExpiry: time.Hour, MaxPinAge: -1, QueueTTL: -1}))
	parked := f.park(t, ctx)
	c.add(30 * time.Minute)
	f.fire(t)
	if got, _ := f.l.Get(ctx, f.s, parked.ID); got.ResumedBy != "" {
		t.Fatal("resumed before the expiry")
	}
	c.add(time.Hour)
	f.fire(t)
	got, _ := f.l.Get(ctx, f.s, parked.ID)
	if got.ResumedBy == "" {
		t.Fatalf("not resumed after the expiry: %+v", got)
	}
	_, cmd, ok := f.claim(t)
	if !ok || cmd.Kind != wire.KindResume || len(cmd.Resume.Decisions) != 1 || cmd.Resume.Decisions[0].Decision != "deny" ||
		cmd.Resume.Decisions[0].Reason != "approval expired" || cmd.AgentVersion != parked.AgentVersion {
		t.Fatalf("the expiry's resume = %+v", cmd)
	}
	if ts := strings.Join(f.types(t, parked.ID), ","); ts != "run.queued,run.started,run.parked" && ts != "run.queued,run.parked" {
		t.Errorf("run events = %s", ts)
	}
	// One approval.expired per approval the expiry denied.
	if ts := strings.Join(f.typesOf(t, "approval"), ","); ts != "approval.requested,approval.expired" {
		t.Errorf("approval events = %s", ts)
	}
	// A run decided before its expiry is left alone.
	decided := f.park(t, ctx)
	f.decide(t, events.System, decided.ID, "approve")
	c.add(2 * time.Hour)
	f.fire(t)
	if ts := f.typesOf(t, "approval"); ts[len(ts)-1] == events.ApprovalExpired {
		t.Errorf("a decided run expired: %v", ts)
	}
}

// A run parked before approvals were recorded has nothing to deny: its
// expiry ends it with the reason (weft refuses a resume that leaves a
// waiting call undecided).
func TestExpiryOfAParkWithoutApprovals(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{ApprovalExpiry: time.Hour, MaxPinAge: -1, QueueTTL: -1}))
	parked := f.park(t, ctx)
	f.tx(t, func(tx store.Tx) error {
		_, err := store.Exec(tx, `DELETE FROM approvals WHERE run_id = ?`, parked.ID)
		return err
	})
	c.add(2 * time.Hour)
	f.fire(t)
	got, err := f.l.Get(ctx, f.s, parked.ID)
	if err != nil || got.Status != sessions.StatusFailed || got.ResumedBy != "" || !strings.Contains(got.Error, "no approval was recorded") {
		t.Fatalf("after the expiry = %+v, %v", got, err)
	}
	if ts := f.types(t, parked.ID); ts[len(ts)-1] != events.RunFailed {
		t.Errorf("events = %v", ts)
	}
}

func TestMaxPinAgeMigrates(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{MaxPinAge: 24 * time.Hour, QueueTTL: -1}))
	stays := f.park(t, ctx)
	c.add(25 * time.Hour)
	f.fire(t)
	got, _ := f.l.Get(ctx, f.s, stays.ID)
	if got.PinExpiredAt == nil || got.MigratedTo != "" {
		t.Fatalf("a run on the current version = %+v", got)
	}

	parked := f.park(t, ctx)
	body := []byte(`{"weft":1,"agents":[{"name":"support","instructions":"v2"}]}`)
	vs, err := f.reg.RegisterIn(ctx, f.s, "sha256:bbb", "binary", []registry.AgentSpec{{Name: "support", Manifest: body, ManifestHash: registry.ManifestHash(body)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.PromoteIn(ctx, f.s, registry.PromoteRequest{Agent: "support", Label: "prod", Version: vs[0].ID, Actor: events.System}); err != nil {
		t.Fatal(err)
	}
	c.add(25 * time.Hour)
	f.fire(t)
	got, _ = f.l.Get(ctx, f.s, parked.ID)
	if got.MigratedTo != vs[0].ID || got.PinExpiredAt == nil || got.Status != sessions.StatusParked {
		t.Fatalf("after the maximum pin age = %+v", got)
	}
	res := f.decide(t, events.System, parked.ID, "approve")
	if res.AgentVersion != vs[0].ID || res.ResolvedVia != sessions.ViaMigrate {
		t.Fatalf("the migrated run's resume = %+v", res)
	}
	if ts := f.types(t, parked.ID); ts[len(ts)-1] != events.RunMigrated {
		t.Errorf("events = %v", ts)
	}
}

type fakeSteerer struct {
	err error
	got []string
}

func (s *fakeSteerer) SteerRun(_ context.Context, _ tenant.Scope, runID string, _ []json.RawMessage) error {
	s.got = append(s.got, runID)
	return s.err
}

func TestSteer(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	st := &fakeSteerer{}
	f.l.SetSteerer(st)
	user := []json.RawMessage{json.RawMessage(`{"role":"user","content":[{"type":"text","text":"only EU"}]}`)}
	run, _ := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "a"}})
	if err := f.l.Steer(ctx, f.s, events.System, run.ID, user); !errors.Is(err, sessions.ErrNotRunning) {
		t.Errorf("steer of a queued run = %v", err)
	}
	f.claim(t)
	f.tx(t, func(tx store.Tx) error { return f.l.Started(tx, f.s, run.ID) })
	if err := f.l.Steer(ctx, f.s, events.System, run.ID, []json.RawMessage{json.RawMessage(`{"role":"assistant"}`)}); !errors.Is(err, sessions.ErrInvalidSteer) {
		t.Errorf("an assistant steer = %v", err)
	}
	if err := f.l.Steer(ctx, f.s, events.Actor{Kind: "key", ID: "k1"}, run.ID, user); err != nil {
		t.Fatalf("steer = %v", err)
	}
	if len(st.got) != 1 || st.got[0] != run.ID {
		t.Errorf("delivered = %v", st.got)
	}
	if ts := f.types(t, run.ID); ts[len(ts)-1] != events.RunSteered {
		t.Errorf("events = %v", ts)
	}
	st.err = errors.New("not held")
	if err := f.l.Steer(ctx, f.s, events.System, run.ID, user); !errors.Is(err, sessions.ErrNotRunning) {
		t.Errorf("a steer its worker refused = %v", err)
	}
	if err := f.l.Steer(ctx, f.s, events.System, "run_nope", user); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("steer of an unknown run = %v", err)
	}
}

// TestQueueTTLOfARunThatComesBack: the time-to-live passes while a run
// is on its way to a worker, and the worker hands it back. The timer
// does not fire twice, so the run ends as it comes back.
func TestQueueTTLOfARunThatComesBack(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{QueueTTL: time.Hour, MaxPinAge: -1}))
	run, err := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "a"}})
	if err != nil {
		t.Fatal(err)
	}
	back := func(l queue.Lease) sessions.Run {
		t.Helper()
		f.tx(t, func(tx store.Tx) error { // as the hub hands an unrun item back
			if err := f.q.Return(tx, l); err != nil {
				return err
			}
			return f.l.Undispatched(tx, f.s, run.ID)
		})
		got, _ := f.l.Get(ctx, f.s, run.ID)
		return got
	}
	l, _, _ := f.claim(t)
	if got := back(l); got.Status != sessions.StatusQueued {
		t.Fatalf("back within its time = %+v", got)
	}
	l, _, _ = f.claim(t)
	c.add(2 * time.Hour)
	f.fire(t)
	got := back(l)
	if got.Status != sessions.StatusFailed || !strings.Contains(got.Error, "time-to-live") || !got.NeverRan() {
		t.Fatalf("back past its time = %+v", got)
	}
	if _, err := f.q.Claim(ctx, queue.ClaimFilter{Owner: "x"}); !errors.Is(err, queue.ErrEmpty) {
		t.Errorf("its queue item is still claimable: %v", err)
	}
}

// A decision at or after the expiry counts for nothing, whether or not the
// timer came first: the record is settled as the timer settles it.
func TestDecideAfterTheExpiry(t *testing.T) {
	ctx := context.Background()
	for name, late := range map[string]time.Duration{"at the expiry": time.Hour, "after it": 3 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			type outcome struct {
				approvals, runs string
				decisions       []wire.Decision
			}
			settled := func(byDecision bool) outcome {
				c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
				f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{ApprovalExpiry: time.Hour, MaxPinAge: -1, QueueTTL: -1}))
				run := f.parkOn(t, refund, email)
				as, _ := f.l.RunApprovals(ctx, f.s, run.ID)
				first, second := as[run.ID][0], as[run.ID][1]
				c.add(time.Hour - 1)
				if _, err := f.l.Decide(ctx, f.s, alice, first.ID, "approve", "", "", first.ArgsSHA256); err != nil {
					t.Fatalf("a decision before the expiry: %v", err)
				}
				c.add(late - time.Hour + 1)
				if byDecision {
					for range 2 { // the second finds it settled
						_, err := f.l.Decide(ctx, f.s, alice, second.ID, "approve", "", "", second.ArgsSHA256)
						if !errors.Is(err, sessions.ErrNotPending) || !strings.Contains(err.Error(), "expired") {
							t.Fatalf("a decision after the expiry: %v, want ErrNotPending that says expired", err)
						}
					}
					c.add(-2 * time.Hour) // a clock set back opens nothing again
					if _, err := f.l.Decide(ctx, f.s, alice, second.ID, "approve", "", "", second.ArgsSHA256); !errors.Is(err, sessions.ErrNotPending) {
						t.Fatalf("with the clock set back: %v", err)
					}
					c.add(2 * time.Hour)
				}
				f.fire(t)
				got, err := f.l.Approval(ctx, f.s, second.ID)
				if err != nil || got.Status != sessions.ApprovalExpired || got.Actor == nil || got.Actor.Kind != events.System.Kind || got.ResumedBy == "" {
					t.Fatalf("the approval = %+v, %v", got, err)
				}
				_, cmd, ok := f.claim(t)
				if !ok || cmd.Kind != wire.KindResume {
					t.Fatalf("resume = %+v, %v", cmd, ok)
				}
				if _, err := f.q.Claim(ctx, queue.ClaimFilter{Owner: "x"}); !errors.Is(err, queue.ErrEmpty) {
					t.Errorf("a second resume: %v", err)
				}
				return outcome{strings.Join(f.typesOf(t, "approval"), ","), strings.Join(f.typesOf(t, "run"), ","), cmd.Resume.Decisions}
			}
			timer, decision := settled(false), settled(true)
			if !reflect.DeepEqual(timer, decision) {
				t.Errorf("settled by a late decision: %+v\nby the timer: %+v", decision, timer)
			}
			if want := []wire.Decision{{CallID: "c1", Decision: "approve"}, {CallID: "c2", Decision: "deny", Reason: "approval expired"}}; !slices.Equal(decision.decisions, want) {
				t.Errorf("the resume's decisions = %+v, want %+v", decision.decisions, want)
			}
		})
	}
}

// A late decision and the timer at the same instant settle the approval once.
func TestLateDecisionRacingTheTimer(t *testing.T) {
	ctx := context.Background()
	for i := range 6 {
		c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
		f := setupAt(t, filepath.Join(t.TempDir(), "control.db"), c.now,
			sessions.WithPolicy(sessions.Policy{ApprovalExpiry: time.Hour, MaxPinAge: -1, QueueTTL: -1}))
		run := f.parkOn(t, refund)
		as, _ := f.l.RunApprovals(ctx, f.s, run.ID)
		a := as[run.ID][0]
		c.add(time.Hour)
		due, err := f.q.Due(ctx, 10)
		if err != nil || len(due) != 1 {
			t.Fatalf("due = %+v, %v", due, err)
		}
		var wg sync.WaitGroup
		var decideErr, fireErr error
		decide := func() { _, decideErr = f.l.Decide(ctx, f.s, alice, a.ID, "approve", "", "", a.ArgsSHA256) }
		timer := func() {
			fireErr = f.db.InTx(ctx, func(tx store.Tx) error {
				if ok, err := f.q.Fire(tx, due[0].ID); err != nil || !ok {
					return err
				}
				return f.l.OnTimer(tx, due[0])
			})
		}
		if i%2 == 0 { // either may come first
			decide, timer = timer, decide
		}
		wg.Go(decide)
		wg.Go(timer)
		wg.Wait()
		if !errors.Is(decideErr, sessions.ErrNotPending) || fireErr != nil {
			t.Fatalf("decide: %v, timer: %v", decideErr, fireErr)
		}
		if ts := strings.Join(f.typesOf(t, "approval"), ","); ts != "approval.requested,approval.expired" {
			t.Errorf("approval events = %s", ts)
		}
		if resumes, _, err := f.l.Admitted(ctx, f.s, sessions.AdmittedQuery{Unstarted: true, Resumes: true}); err != nil || len(resumes) != 1 {
			t.Errorf("resumes = %+v, %v, want one", resumes, err)
		}
	}
}
