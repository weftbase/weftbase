package turns

import (
	"slices"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// tree is a session's runs by the run that started them.
type tree struct {
	rows []obsdb.RunRow
	at   map[string]int
	kids map[string][]int
}

func treeOf(rows []obsdb.RunRow) tree {
	t := tree{rows: rows, at: make(map[string]int, len(rows)), kids: map[string][]int{}}
	for i, r := range rows {
		t.at[r.ID] = i
	}
	for i, r := range rows {
		if _, ok := t.at[r.ParentRunID]; ok && r.ParentRunID != "" {
			t.kids[r.ParentRunID] = append(t.kids[r.ParentRunID], i)
		}
	}
	return t
}

// bill adds rows[i] and the runs below it, each with what it spent
// itself. i has no parent among the rows.
func (t tree) bill(to []obsdb.BillPart, i int) []obsdb.BillPart {
	r := t.rows[i]
	kids := make([]obsdb.RunRow, 0, len(t.kids[r.ID]))
	for _, k := range t.kids[r.ID] {
		kids = append(kids, t.rows[k])
		to = t.bill(to, k)
	}
	return append(to, obsdb.BillOf(r, kids)...)
}

type span struct{ from, to time.Time }

// time sets the turn's own time and how long a person had it: between a
// parked run and its resume, and while an approval of the turn or of a
// session it started was open, whatever else ran meanwhile. A wait no
// record closed is not counted, nor what of a closed one it shares with
// the one the turn waits in.
func (t *turn) time(subagents map[obsdb.SessionKey][]obsdb.SessionEvent) {
	ended, stored := map[string]time.Time{}, map[string]bool{}
	var waits []span
	for _, r := range t.Runs {
		stored[r.ID] = true
		if r.Finished != nil {
			ended[r.ID] = *r.Finished
		}
	}
	for _, r := range t.Runs {
		if from, ok := ended[r.ResumedFrom]; ok {
			waits = append(waits, span{from, r.Started})
		}
	}
	for i, r := range t.ledger {
		if i == 0 || stored[r.ID] {
			continue
		}
		if from, ok := ended[t.ledger[i-1].ID]; ok {
			waits = append(waits, span{from, r.Started})
		}
	}
	add := func(as []obsdb.Approval) {
		for _, a := range as {
			if !a.Requested.IsZero() && !a.Closed.IsZero() {
				waits = append(waits, span{a.Requested, a.Closed})
			}
		}
	}
	add(t.Approvals)
	for _, k := range startedBy(t.events, subagents) {
		add(approvals(k, subagents[k], nil))
	}

	// Where the turn stops being measured: its end, or the wait it is in.
	var end, until time.Time
	switch t.Status {
	case obsdb.TurnSucceeded, obsdb.TurnFailed, obsdb.TurnCancelled, obsdb.TurnEnded:
		if n := len(t.Runs); n > 0 && t.Runs[n-1].Finished != nil {
			for _, at := range ended {
				end = latest(end, at)
			}
		}
		until = end
	case obsdb.TurnWaiting:
		if t.Waiting != nil {
			until = t.Waiting.Oldest
		}
	}
	slices.SortFunc(waits, func(a, b span) int { return a.from.Compare(b.from) })
	at := t.Started
	for _, w := range waits {
		from, to := latest(at, w.from), w.to
		if !until.IsZero() && to.After(until) {
			to = until
		}
		if to.After(from) {
			t.Waited += to.Sub(from)
			at = to
		}
	}
	if !end.IsZero() {
		took := end.Sub(t.Started) - t.Waited
		t.Took = &took
	}
}

// startedBy are the sessions the subagent calls among events started, and
// those theirs did.
func startedBy(events []obsdb.SessionEvent, of map[obsdb.SessionKey][]obsdb.SessionEvent) (out []obsdb.SessionKey) {
	for _, e := range events {
		if c := childOf(e); c != "" {
			if k := (obsdb.SessionKey{Namespace: e.Session.Namespace, ID: c}); !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	for i := 0; i < len(out); i++ {
		for _, k := range startedBy(of[out[i]], nil) {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}
