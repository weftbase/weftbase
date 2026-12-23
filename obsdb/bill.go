package obsdb

import (
	"cmp"
	"slices"
	"strings"

	"github.com/weftbase/weft/core"
)

// Bill is what a set of runs spent, by the model that was asked: what a
// reader prices. A model call is in one part of one run's: a run that
// reports its Subagent children's usage in its own counts here without
// them. Sorted by provider, then model.
type Bill []BillPart

// BillPart is one model's part of a Bill: its runs, those of them that
// are not over (a run reports its usage when it ends), and those that
// are and never reported any — their end never arrived, a run made of
// stock spans that carry none, or a Subagent child only its parent's
// usage tells of: its tokens are counted under no model.
type BillPart struct {
	ModelUsage
	Runs, Open, Unreported int
}

// Usage is the bill's total.
func (b Bill) Usage() (u core.Usage) {
	for _, p := range b {
		u = u.Add(p.Usage)
	}
	return u
}

// OwnUsage is what r spent itself: its usage without that of the
// Subagent children it holds, stored (among kids) or lost. A run holds
// the usage of the children whose id is below its own (<id>/…, the record
// contract); a session's step or a stock agent never held its child's.
func OwnUsage(r RunRow, kids []RunRow) core.Usage {
	own := LessUsage(r.Usage, r.LostUsage)
	for _, k := range kids {
		if r.holds(k) {
			own = LessUsage(own, k.Usage)
		}
	}
	return own
}

func (r RunRow) holds(k RunRow) bool { return strings.HasPrefix(k.ID, r.ID+"/") }

// UsagePending is whether r's usage is not its bill: a run reports it
// when it ends. open is whether it still may.
func (r RunRow) UsagePending() (pending, open bool) {
	open = r.Status == StatusRunning
	return open || r.Finished == nil || r.Derived && r.Usage == (core.Usage{}), open
}

// ChildLost is whether a Subagent child of r, whose stored children are
// kids, is stored nowhere: LostUsage that no child of r can still report.
func (r RunRow) ChildLost(kids []RunRow) bool {
	return r.LostUsage != (core.Usage{}) && !slices.ContainsFunc(kids, func(k RunRow) bool {
		pending, _ := k.UsagePending()
		return pending && r.holds(k)
	})
}

// BillOf is one run's part of a bill, its children (kids) apart.
func BillOf(r RunRow, kids []RunRow) []BillPart {
	p := BillPart{ModelUsage: ModelUsage{Provider: r.Provider, Model: r.Model, Usage: OwnUsage(r, kids)}, Runs: 1}
	if pending, open := r.UsagePending(); open {
		p.Open = 1
	} else if pending {
		p.Unreported = 1
	}
	if r.LostUsage == (core.Usage{}) {
		return []BillPart{p}
	}
	lost := BillPart{ModelUsage: ModelUsage{Usage: r.LostUsage}}
	if r.ChildLost(kids) {
		lost.Runs, lost.Unreported = 1, 1
	}
	return []BillPart{p, lost}
}

// SumBill is parts as a Bill, one part per model; nil for none.
func SumBill(parts []BillPart) Bill {
	parts = slices.Clone(parts)
	slices.SortStableFunc(parts, func(a, b BillPart) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})
	var out Bill
	for _, p := range parts {
		n := len(out)
		if n == 0 || out[n-1].Provider != p.Provider || out[n-1].Model != p.Model {
			out = append(out, p)
			continue
		}
		o := &out[n-1]
		o.Usage, o.Runs, o.Open, o.Unreported = o.Usage.Add(p.Usage), o.Runs+p.Runs, o.Open+p.Open, o.Unreported+p.Unreported
	}
	return out
}

// LessUsage is u without o, never below zero.
func LessUsage(u, o core.Usage) core.Usage {
	return core.Usage{
		InputTokens:       max(u.InputTokens-o.InputTokens, 0),
		OutputTokens:      max(u.OutputTokens-o.OutputTokens, 0),
		CachedInputTokens: max(u.CachedInputTokens-o.CachedInputTokens, 0),
		CacheWriteTokens:  max(u.CacheWriteTokens-o.CacheWriteTokens, 0),
		ReasoningTokens:   max(u.ReasoningTokens-o.ReasoningTokens, 0),
	}
}
