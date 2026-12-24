package sessions_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
)

// park admits a run and parks it on the given calls.
func (f *fixture) parkOn(t *testing.T, calls ...wire.PendingCall) sessions.Run {
	t.Helper()
	ctx := context.Background()
	run, err := f.l.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	lease, _, ok := f.claim(t)
	if !ok {
		t.Fatal("nothing to dispatch")
	}
	f.tx(t, func(tx store.Tx) error {
		if err := f.l.Started(tx, f.s, run.ID); err != nil {
			return err
		}
		if err := f.l.Finished(tx, f.s, run.ID, wire.Ack{Status: wire.StatusParked, Pending: calls, Checkpoint: json.RawMessage(`{}`)}); err != nil {
			return err
		}
		return f.q.Done(tx, lease)
	})
	return run
}

var (
	alice  = events.Actor{Kind: "operator", ID: "alice"}
	refund = wire.PendingCall{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{"order":42}`)}
	email  = wire.PendingCall{CallID: "c2", Tool: "email", Args: json.RawMessage(`{"to":"a@b.c"}`)}
)

// One pending call is one approval; the run resumes when the last one
// is decided, with every decision and its decider recorded.
func TestApprovalsDecide(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	run := f.parkOn(t, refund, email)
	page, err := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{Status: "pending"})
	if err != nil || len(page.Approvals) != 2 || page.Pending != 2 || page.Total != 2 {
		t.Fatalf("pending = %+v, %v", page, err)
	}
	a1, a2 := page.Approvals[0], page.Approvals[1]
	if a1.RunID != run.ID || a1.Tool != "refund" || a1.ArgsSHA256 != sessions.ArgsSHA256(refund.Args) || a1.AgentVersion != f.v.ID || a1.Status != "pending" {
		t.Errorf("approval = %+v", a1)
	}

	// A decision names the arguments it was shown.
	if _, err := f.l.Decide(ctx, f.s, alice, a1.ID, "approve", "", "", "deadbeef"); !errors.Is(err, sessions.ErrArgsChanged) {
		t.Errorf("another hash: %v, want ErrArgsChanged", err)
	}
	if _, err := f.l.Decide(ctx, f.s, alice, a1.ID, "approve", "", "", ""); !errors.Is(err, sessions.ErrInvalid) {
		t.Errorf("no hash: %v, want ErrInvalid", err)
	}

	// The first of two decisions leaves the run parked.
	got, err := f.l.Decide(ctx, f.s, alice, a1.ID, "approve", "", "", a1.ArgsSHA256)
	if err != nil || got.Status != "approved" || got.Outcome != "approve" || got.ResumedBy != "" || got.Actor == nil || got.Actor.ID != "alice" {
		t.Fatalf("first decision = %+v, %v", got, err)
	}
	if r, _ := f.l.Get(ctx, f.s, run.ID); r.Status != sessions.StatusParked || r.ResumedBy != "" {
		t.Fatalf("after one of two decisions the run = %+v", r)
	}
	// The same decision again changes nothing; another one is refused.
	if again, err := f.l.Decide(ctx, f.s, alice, a1.ID, "approve", "", "", a1.ArgsSHA256); err != nil || again.DecidedAt == nil || !again.DecidedAt.Equal(*got.DecidedAt) {
		t.Errorf("the same decision again = %+v, %v", again, err)
	}
	if _, err := f.l.Decide(ctx, f.s, alice, a1.ID, "deny", "", "", a1.ArgsSHA256); !errors.Is(err, sessions.ErrNotPending) {
		t.Errorf("another decision on a decided approval: %v, want ErrNotPending", err)
	}

	// The last decision resumes the run with both.
	bob := events.Actor{Kind: "key", ID: "key_bob"}
	last, err := f.l.Decide(ctx, f.s, bob, a2.ID, "deny", "not this address", "", a2.ArgsSHA256)
	if err != nil || last.Status != "denied" || last.ResumedBy == "" {
		t.Fatalf("last decision = %+v, %v", last, err)
	}
	// Only the exact answer of the same caller is the same decision: any
	// other is told what counted, and changes nothing.
	for name, d := range map[string]struct {
		who              events.Actor
		decision, reason string
	}{"another reason": {bob, "deny", "wrong address"}, "no reason": {bob, "deny", ""}, "another caller": {alice, "deny", "not this address"},
		"another decision": {bob, "approve", "not this address"}} {
		_, err := f.l.Decide(ctx, f.s, d.who, a2.ID, d.decision, d.reason, "", a2.ArgsSHA256)
		if !errors.Is(err, sessions.ErrNotPending) || !strings.Contains(err.Error(), `denied, with the reason "not this address"`) {
			t.Errorf("%s: %v, want ErrNotPending and what counted", name, err)
		}
	}
	if again, err := f.l.Decide(ctx, f.s, bob, a2.ID, "deny", "not this address", "", a2.ArgsSHA256); err != nil || again.Reason != "not this address" || again.ResumedBy != last.ResumedBy {
		t.Errorf("the same answer again = %+v, %v", again, err)
	}
	_, cmd, ok := f.claim(t)
	if !ok || cmd.Kind != wire.KindResume || cmd.RunID != last.ResumedBy || len(cmd.Resume.Decisions) != 2 {
		t.Fatalf("resume command = %+v (%v)", cmd, ok)
	}
	want := []wire.Decision{{CallID: "c1", Decision: "approve"}, {CallID: "c2", Decision: "deny", Reason: "not this address"}}
	for i, d := range cmd.Resume.Decisions {
		if d != want[i] {
			t.Errorf("decision %d = %+v, want %+v", i, d, want[i])
		}
	}
	decided, _ := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{Status: "decided", RunID: run.ID})
	if len(decided.Approvals) != 2 || decided.Pending != 0 {
		t.Fatalf("decided = %+v", decided)
	}
	for _, a := range decided.Approvals {
		if a.ResumedBy != last.ResumedBy || a.Actor == nil {
			t.Errorf("decided approval = %+v", a)
		}
	}
	if byRun, _ := f.l.RunApprovals(ctx, f.s, run.ID); len(byRun[run.ID]) != 2 {
		t.Errorf("RunApprovals = %+v", byRun)
	}
}

// The inbox lists what expires first first, what never does last, and the
// decided ones after, newest decision first.
func TestApprovalsAreListedByExpiry(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	f := setupClock(t, c.now, sessions.WithPolicy(sessions.Policy{ApprovalExpiry: -1, MaxPinAge: -1, QueueTTL: -1}))
	ctx := context.Background()
	runs := map[string]string{} // name by run id
	for _, p := range []struct{ name, expires string }{
		{"never", ""}, {"late", "2026-11-03T15:00:00.000000000Z"}, {"soon", "2026-11-03T13:00:00.000000000Z"},
		{"soon too", "2026-11-03T13:00:00.000000000Z"}, {"decided first", "2026-11-03T12:30:00.000000000Z"}, {"decided last", ""},
	} {
		c.add(time.Second)
		run := f.parkOn(t, refund)
		runs[run.ID] = p.name
		if p.expires != "" {
			f.tx(t, func(tx store.Tx) error {
				_, err := store.Exec(tx, `UPDATE runs SET approvals_expire_at = ? WHERE id = ?`, p.expires, run.ID)
				return err
			})
		}
		if strings.HasPrefix(p.name, "decided") {
			f.decide(t, alice, run.ID, "deny")
			f.claim(t)
		}
	}
	page, err := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range page.Approvals {
		got = append(got, runs[a.RunID])
	}
	if want := "soon, soon too, late, never, decided last, decided first"; strings.Join(got, ", ") != want {
		t.Errorf("listed %s, want %s", strings.Join(got, ", "), want)
	}
}

// Every decision writes its approval.decided (resource_kind approval,
// data.chain_run_id the chain's first run); the resume its run.queued.
func TestDecisionEvents(t *testing.T) {
	f := setup(t)
	run := f.parkOn(t, refund, email)
	res := f.decide(t, alice, run.ID, "approve")
	if ts := strings.Join(f.typesOf(t, "approval"), ","); ts != "approval.requested,approval.requested,approval.decided,approval.decided" {
		t.Errorf("approval events = %s", ts)
	}
	sel := events.ForScope(f.s, false)
	sel.ResourceKind = "approval"
	evs, _ := f.log.List(context.Background(), sel, 0, 100)
	for _, e := range evs {
		var d struct {
			Chain string `json:"chain_run_id"`
		}
		if json.Unmarshal(e.Data, &d) != nil || d.Chain != run.ID {
			t.Errorf("%s data = %s, want chain_run_id %s", e.Type, e.Data, run.ID)
		}
	}
	if res.ChainID != run.ID {
		t.Errorf("the resume's chain = %q", res.ChainID)
	}
}

// A parked run that is cancelled takes its approvals with it.
func TestCancelClosesApprovals(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	run := f.parkOn(t, refund)
	if _, err := f.l.Cancel(ctx, f.s, alice, run.ID, "never mind"); err != nil {
		t.Fatal(err)
	}
	page, _ := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{})
	if len(page.Approvals) != 1 || page.Approvals[0].Status != "cancelled" || page.Pending != 0 {
		t.Fatalf("approvals = %+v", page)
	}
	if _, err := f.l.Decide(ctx, f.s, alice, page.Approvals[0].ID, "approve", "", "", page.Approvals[0].ArgsSHA256); !errors.Is(err, sessions.ErrNotPending) {
		t.Errorf("deciding a cancelled approval: %v, want ErrNotPending", err)
	}
}

// A park nobody could decide ends the run at once, failed with the
// reason, not after a person decided it: weft refuses a resume whose
// waiting calls share an id, and a park without a call has no approval.
func TestAParkNobodyCanDecideFails(t *testing.T) {
	twin := refund
	twin.Args = json.RawMessage(`{"order":43}`)
	for name, tc := range map[string]struct {
		calls []wire.PendingCall
		want  string
	}{
		"one id twice": {[]wire.PendingCall{refund, twin}, `share the id "c1"`},
		"no id":        {[]wire.PendingCall{{Tool: "refund"}}, "has no id"},
		"no call":      {nil, "names no waiting call"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			run := f.parkOn(t, tc.calls...)
			got, err := f.l.Get(ctx, f.s, run.ID)
			if err != nil || got.Status != sessions.StatusFailed || !strings.Contains(got.Error, tc.want) {
				t.Fatalf("run = %+v, %v, want failed: %s", got, err, tc.want)
			}
			if page, err := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{}); err != nil || page.Total != 0 {
				t.Errorf("approvals = %+v, %v, want none", page, err)
			}
		})
	}
}

// Arguments that are not JSON travel as a JSON string of their bytes;
// the record's hash is of what it shows, and it is decided as any other.
func TestDecideArgumentsThatAreNotJSON(t *testing.T) {
	f := setup(t)
	args := json.RawMessage(`"{\"order\":4"`)
	run := f.parkOn(t, wire.PendingCall{CallID: "c1", Tool: "refund", Args: args})
	page, err := f.l.Approvals(context.Background(), f.s, sessions.ApprovalQuery{RunID: run.ID})
	if err != nil || len(page.Approvals) != 1 || string(page.Approvals[0].Args) != string(args) ||
		page.Approvals[0].ArgsSHA256 != sessions.ArgsSHA256(args) {
		t.Fatalf("approvals = %+v, %v", page, err)
	}
	if res := f.decide(t, alice, run.ID, "deny"); res.ResumeOf != run.ID {
		t.Errorf("resume = %+v", res)
	}
}

// TestADecisionTooLongForItsResumeIsRefused: the text is refused, not
// the run: the approval stays pending and a shorter one decides it.
func TestADecisionTooLongForItsResumeIsRefused(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	run := f.parkOn(t, refund, email)
	page, err := f.l.Approvals(ctx, f.s, sessions.ApprovalQuery{RunID: run.ID})
	if err != nil || len(page.Approvals) != 2 {
		t.Fatalf("approvals = %+v, %v", page, err)
	}
	a := page.Approvals[0]
	limit := wire.DecisionTextLimit(2)
	for _, long := range []string{strings.Repeat("x", limit+1), strings.Repeat("<", limit/6+1)} {
		if _, err := f.l.Decide(ctx, f.s, alice, a.ID, "resolve", "", long, a.ArgsSHA256); !errors.Is(err, sessions.ErrInvalid) {
			t.Errorf("a text of %d bytes: %v, want ErrInvalid", len(long), err)
		}
	}
	if got, err := f.l.Approval(ctx, f.s, a.ID); err != nil || got.Status != sessions.ApprovalPending {
		t.Fatalf("after the refusals = %+v, %v", got, err)
	}
	if _, err := f.l.Decide(ctx, f.s, alice, a.ID, "resolve", "", strings.Repeat("x", limit), a.ArgsSHA256); err != nil {
		t.Errorf("a text at the limit: %v", err)
	}
}
