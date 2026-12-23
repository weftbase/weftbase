package turns

import (
	"fmt"
	"testing"

	"github.com/weftbase/weftbase/obsdb"
)

// TestSweepable: what goes together, and what keeps it.
func TestSweepable(t *testing.T) {
	s1, s2 := obsdb.SessionKey{ID: "s1"}, obsdb.SessionKey{ID: "s2"}
	old := []SweepRun{
		{ID: "a", Trace: "t1", Session: s1}, {ID: "b", Trace: "t1", Session: s1}, // a turn, and what a call of it started
		{ID: "call/0/x", Parent: "call", Trace: "t1"},
		{ID: "c", Trace: "t2", Session: s2},                                                     // the first step of a turn that goes on
		{ID: "d", Trace: "t3"}, {ID: "d/0/y", Parent: "d", Trace: "t3"}, {ID: "e", Trace: "t3"}, // two runs of one trace
		{ID: "p", Parked: true}, {ID: "q", Parked: true}, {ID: "r", ResumedFrom: "q"},
		{ID: "f"}, {ID: "g", ResumedFrom: "f"},
	}
	young := []SweepRun{{ID: "c2", Trace: "t2", Session: s2}, {ID: "h", ResumedFrom: "g"}}
	if got := fmt.Sprint(Sweepable(old, young, nil)); got != "[[a b call/0/x] [d d/0/y] [e] [q r]]" {
		t.Errorf("groups = %s", got)
	}
	if got := fmt.Sprint(Sweepable(old, young, map[obsdb.SessionKey]bool{s1: true})); got != "[[d d/0/y] [e] [q r]]" {
		t.Errorf("groups while s1 waits = %s", got)
	}
}
