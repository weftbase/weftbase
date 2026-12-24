package main

import (
	"context"
	"testing"
	"time"

	"github.com/weftbase/weft/thread"
)

// The desk's story leaves the sessions its scene is about: read from the
// store itself, with no node.
func TestDeskStory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	st := thread.Memory()
	defer func() { _ = st.Close() }()
	if err := playDesk(ctx, 0, st); err != nil {
		t.Fatal(err)
	}

	var desk, fork, child *thread.Session
	for info, err := range st.Sessions(ctx, thread.SessionQuery{Namespace: deskNamespace}) {
		if err != nil {
			t.Fatal(err)
		}
		switch s := st.Session(info.Key); {
		case info.Definition == "price-checker":
			child = s
		case info.ForkOf != thread.SessionKey{}:
			fork = s
		default:
			desk = s
		}
	}
	if desk == nil || fork == nil || child == nil {
		t.Fatalf("sessions: desk %v, fork %v, child %v", desk, fork, child)
	}

	// How the desk's turns ended, in the order they started.
	var states []thread.TurnState
	for e, err := range desk.Entries(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		if e.Kind == thread.KindTurn && e.Phase == thread.PhaseStart {
			state, err := desk.Turn(e.Turn).State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			states = append(states, state)
		}
	}
	const answered, canceled = thread.TurnAnswered, thread.TurnCanceled
	want := []thread.TurnState{answered, answered, answered, answered, answered, canceled, answered, canceled, answered, answered, answered, answered}
	if len(states) != len(want) {
		t.Fatalf("the desk's turns = %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Errorf("turn %d is %v, want %v", i+1, states[i], want[i])
		}
	}

	closed, grantUses := map[string]string{}, 0
	for e, err := range desk.ApprovalAudit(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		switch e.Kind {
		case thread.AuditDecision:
			closed[e.Tool] = string(e.Outcome) + " by " + string(e.Actor)
		case thread.AuditGrantUse:
			grantUses++
		}
	}
	if closed["add_gift_wrap"] != "approve by op_maria" || closed["refund_shipping"] != "edit by op_maria" ||
		closed["cancel_order"] != "deny by op_maria" || grantUses != 1 {
		t.Errorf("decisions = %v, %d grant uses", closed, grantUses)
	}

	children := 0
	for c, err := range desk.Children(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		children++
		if c.Key != child.Key() || c.Subagent != "price_check" || c.State != answered {
			t.Errorf("the subagent's child = %+v", c)
		}
	}
	if children != 1 {
		t.Errorf("%d children, want 1", children)
	}

	for s, n := range map[*thread.Session]int{desk: 0, fork: 1} {
		if open, err := s.ToolApprovals(ctx); err != nil || len(open) != n {
			t.Errorf("session %v waits on %d calls (%v), want %d", s.Key(), len(open), err, n)
		}
	}
}
