package turns

import (
	"slices"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// tree is a session's runs by the run that holds their usage: a core run
// reports what its Subagent children spent in its own, a session's step
// does not — the parent its children name is the call's step id, which
// no run has.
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

// bill adds rows[i] and the runs whose usage it holds, each with what it
// spent itself. i has no parent among the rows.
func (t tree) bill(to []obsdb.BillPart, i int) []obsdb.BillPart {
	r := t.rows[i]
	own := r.Usage
	for _, k := range t.kids[r.ID] {
		own = obsdb.LessUsage(own, t.rows[k].Usage)
		to = t.bill(to, k)
	}
	return append(to, obsdb.BillOf(r, own))
}

type span struct{ from, to time.Time }

// time sets the turn's own time and how long a person had it: between a
// parked run and its resume, and while an approval of the turn or of a
// session it started was open, whatever else ran meanwhile. A wait no
// record closed is not counted.
func (t *turn) time(helpers map[obsdb.SessionKey][]obsdb.SessionEvent) {
	var end time.Time
	ended := map[string]time.Time{}
	for _, r := range t.Runs {
		if r.Finished != nil {
			end, ended[r.ID] = latest(end, *r.Finished), *r.Finished
		}
	}
	if end.IsZero() {
		return
	}
	var waits []span
	for _, r := range t.Runs {
		if from, ok := ended[r.ResumedFrom]; ok {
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
	for _, k := range startedBy(t.events, helpers) {
		add(approvals(k, helpers[k], nil))
	}
	slices.SortFunc(waits, func(a, b span) int { return a.from.Compare(b.from) })
	at := t.Started
	for _, w := range waits {
		from, to := latest(at, w.from), w.to
		if to.After(end) {
			to = end
		}
		if to.After(from) {
			t.Waited += to.Sub(from)
			at = to
		}
	}
	switch t.Status {
	case obsdb.TurnSucceeded, obsdb.TurnFailed, obsdb.TurnCancelled, obsdb.TurnEnded:
		took := end.Sub(t.Started) - t.Waited
		t.Took = &took
	}
}

// startedBy are the sessions the helper calls among events started, and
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
