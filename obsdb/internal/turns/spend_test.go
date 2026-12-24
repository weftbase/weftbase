package turns

import (
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// TestTurnTime: a turn's own time is start to end without what a person
// had it, each moment left out once.
func TestTurnTime(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	run := func(id, resumed string, from, to int) obsdb.RunRow {
		r := obsdb.RunRow{ID: id, ResumedFrom: resumed, Started: at(from)}
		if to > 0 {
			end := at(to)
			r.Finished = &end
		}
		return r
	}
	wait := func(from, to int) obsdb.Approval {
		a := obsdb.Approval{Requested: at(from)}
		if to > 0 {
			a.Closed = at(to)
		}
		return a
	}
	for _, c := range []struct {
		name      string
		status    obsdb.TurnStatus
		runs      []obsdb.RunRow
		approvals []obsdb.Approval
		took      int // -1: none
		waited    int
	}{
		{"no wait", obsdb.TurnSucceeded, []obsdb.RunRow{run("a", "", 0, 3), run("b", "", 3, 10)}, nil, 10, 0},
		{"two calls asked at once", obsdb.TurnSucceeded, []obsdb.RunRow{run("a", "", 0, 2), run("b", "", 9, 10)},
			[]obsdb.Approval{wait(2, 7), wait(2, 9), wait(3, 4)}, 3, 7},
		{"parked and resumed", obsdb.TurnFailed, []obsdb.RunRow{run("a", "", 0, 2), run("b", "a", 62, 65)}, nil, 5, 60},
		{"decided after the end", obsdb.TurnCancelled, []obsdb.RunRow{run("a", "", 0, 5)}, []obsdb.Approval{wait(4, 90)}, 4, 1},
		{"never closed", obsdb.TurnSucceeded, []obsdb.RunRow{run("a", "", 0, 5)}, []obsdb.Approval{wait(1, 0)}, 5, 0},
		{"still waiting", obsdb.TurnWaiting, []obsdb.RunRow{run("a", "", 0, 5)}, []obsdb.Approval{wait(5, 0)}, -1, 0},
		{"no end stored", obsdb.TurnInterrupted, []obsdb.RunRow{run("a", "", 0, 0)}, nil, -1, 0},
		{"parked, resumed and running", obsdb.TurnRunning, []obsdb.RunRow{run("a", "", 0, 2), run("b", "a", 62, 0)}, nil, -1, 60},
		{"decided and running", obsdb.TurnRunning, []obsdb.RunRow{run("a", "", 0, 2)}, []obsdb.Approval{wait(2, 9), wait(4, 12)}, -1, 10},
		{"resumed, then lost", obsdb.TurnFailed, []obsdb.RunRow{run("a", "", 0, 2), run("b", "a", 62, 0)}, nil, -1, 60},
		{"waiting again", obsdb.TurnWaiting, []obsdb.RunRow{run("a", "", 0, 2), run("b", "a", 62, 65)}, []obsdb.Approval{wait(65, 0)}, -1, 60},
		{"one of two decided", obsdb.TurnWaiting, []obsdb.RunRow{run("a", "", 0, 5)}, []obsdb.Approval{wait(3, 9), wait(4, 0)}, -1, 1},
	} {
		tn := &turn{Turn: obsdb.Turn{Status: c.status, Started: t0, Runs: c.runs, Approvals: c.approvals}}
		for _, a := range c.approvals {
			if c.status == obsdb.TurnWaiting && a.Closed.IsZero() {
				tn.Waiting = &obsdb.Waiting{Count: 1, Oldest: a.Requested}
			}
		}
		tn.time(nil)
		took := -1
		if tn.Took != nil {
			took = int(*tn.Took / time.Second)
		}
		if took != c.took || tn.Waited != time.Duration(c.waited)*time.Second {
			t.Errorf("%s: took %d s, waited %v; want %d and %d", c.name, took, tn.Waited, c.took, c.waited)
		}
	}
}

// TestWaitDecidedNotResumed: the wait of a run the ledger has resumed is
// over, before anything of the resume is stored.
func TestWaitDecidedNotResumed(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	end := t0.Add(2 * time.Second)
	tn := &turn{Turn: obsdb.Turn{Status: obsdb.TurnRunning, Started: t0, Runs: []obsdb.RunRow{{ID: "a", Started: t0, Finished: &end}}},
		ledger: []obsdb.LedgerRun{{ID: "a", Chain: "a", Started: t0}, {ID: "b", Chain: "a", Started: t0.Add(32 * time.Second)}}}
	if tn.time(nil); tn.Waited != 30*time.Second {
		t.Errorf("waited %v, want 30s", tn.Waited)
	}
}
