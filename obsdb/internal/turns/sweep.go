package turns

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// SweepRun is a run as retention looks at it. Trace is "" for a run
// whose row names a trace it was not in of late (a fork's, that shares
// the id).
type SweepRun struct {
	ID, Parent, Caller, ResumedFrom, Trace string
	Session                                obsdb.SessionKey
	// Parked is whether its row has calls pending.
	Parked bool
}

// Sweepable groups what retention may delete: old are the runs that ended
// before the limit, young those that did not and share a trace, a parent,
// a caller or a resume with one of old. A turn with what its calls
// started, a run's tree and the runs that resume one another go together
// or not at all: a group with a young run stays, as does one that waits
// for a person: a parked run none resumed, or a session of waiting.
func Sweepable(old, young []SweepRun, waiting map[obsdb.SessionKey]bool) [][]string {
	stored, resumed := map[string]bool{}, map[string]bool{}
	for _, r := range slices.Concat(old, young) {
		stored[r.ID], resumed[r.ResumedFrom] = true, true
	}
	// A run a session's call started names the call, which has no run.
	ofCall := func(r SweepRun) bool {
		return r.Session.IsZero() && (r.Parent != "" && !stored[r.Parent] || r.Caller != "" && !stored[r.Caller])
	}
	called := map[string]bool{} // the traces with one
	for _, r := range slices.Concat(old, young) {
		called[r.Trace] = called[r.Trace] || ofCall(r)
	}
	type link struct {
		id      string // of a run or, with inTrace, a trace
		inTrace bool
		session obsdb.SessionKey
	}
	links := func(r SweepRun) []link {
		ls := []link{{id: r.ID}, {id: r.Parent}, {id: r.Caller}, {id: r.ResumedFrom}}
		if !r.Session.IsZero() {
			ls = append(ls, link{r.Trace, true, r.Session})
		}
		if !r.Session.IsZero() && called[r.Trace] || ofCall(r) {
			ls = append(ls, link{id: r.Trace, inTrace: true})
		}
		return slices.DeleteFunc(ls, func(l link) bool { return l.id == "" })
	}
	of := make([]int, len(old)) // the group each is of, by its first run
	for i := range of {
		of[i] = i
	}
	find := func(i int) int {
		for of[i] != i {
			of[i] = of[of[i]]
			i = of[i]
		}
		return i
	}
	at := map[link]int{}
	for i, r := range old {
		for _, l := range links(r) {
			if j, ok := at[l]; ok {
				a, b := find(i), find(j)
				of[max(a, b)] = min(a, b)
			} else {
				at[l] = i
			}
		}
	}
	keep := map[int]bool{}
	for _, r := range young {
		for _, l := range links(r) {
			if i, ok := at[l]; ok {
				keep[find(i)] = true
			}
		}
	}
	for i, r := range old {
		if waiting[r.Session] || r.Parked && r.Session.IsZero() && !resumed[r.ID] {
			keep[find(i)] = true
		}
	}
	place := map[int]int{}
	var out [][]string
	for i, r := range old {
		g := find(i)
		if keep[g] {
			continue
		}
		n, ok := place[g]
		if !ok {
			n = len(out)
			place[g], out = n, append(out, nil)
		}
		out[n] = append(out[n], r.ID)
	}
	return out
}

// Unpark takes Parked off the runs that over (nil: none) says wait no more.
func Unpark(ctx context.Context, runs []SweepRun, over func(context.Context, []string) ([]string, error)) error {
	var parked []string
	for _, r := range runs {
		if r.Parked {
			parked = append(parked, r.ID)
		}
	}
	if over == nil || len(parked) == 0 {
		return nil
	}
	ids, err := over(ctx, parked)
	if err != nil {
		return err
	}
	ended := map[string]bool{}
	for _, id := range ids {
		ended[id] = true
	}
	for i := range runs {
		runs[i].Parked = runs[i].Parked && !ended[runs[i].ID]
	}
	return nil
}

// Waiting are the sessions that wait for a person, and those that wait
// for such a one: a subagent's parent, at any depth. They are looked for
// among the sessions of the parked runs and those with an open request.
func Waiting(ctx context.Context, src Source, runs []SweepRun, now time.Time) (map[obsdb.SessionKey]bool, error) {
	asked, err := src.SessionsAsking(ctx, now)
	if err != nil {
		return nil, err
	}
	seen := map[obsdb.SessionKey]bool{}
	for _, k := range asked {
		seen[k] = true
	}
	for _, r := range runs {
		if r.Parked && !r.Session.IsZero() {
			seen[r.Session] = true
		}
	}
	out := map[obsdb.SessionKey]bool{}
	next := slices.Collect(maps.Keys(seen))
	up := map[obsdb.SessionKey]bool{} // reached from a subagent that waits
	for len(next) > 0 {
		var parents []obsdb.SessionKey
		for chunk := range slices.Chunk(next, foldChunk) {
			ss, err := read(ctx, src, chunk, scope{}, now)
			if err != nil {
				return nil, err
			}
			for _, s := range ss {
				k := s.row.Key()
				if s.row.Waiting == nil && !up[k] {
					continue
				}
				out[k] = true
				if p := s.row.Parent(); !p.IsZero() && !out[p] && !up[p] {
					up[p] = true
					parents = append(parents, p)
				}
			}
		}
		next = parents
	}
	return out, nil
}
