package obsdb

import (
	"cmp"
	"slices"
	"strings"

	"github.com/weftbase/weft/core"
)

// Bill is what a set of runs spent, by the model that answered: what a
// reader prices. A model call is in one part of one run's: a run that
// reports its Subagent children's usage in its own counts here without
// them.
type Bill []BillPart

// BillPart is the runs that used the same models: how many, those of them
// that are not over (a run reports its usage when it ends), and those that
// are and never reported any: their end never arrived, or a run made of
// stock spans that carry none. Of both, Models has what the steps that
// ended used. A Subagent child only its parent's usage tells of is a part
// of its own, its tokens under no model.
type BillPart struct {
	Models                 []ModelUsage // sorted by provider, then model
	Runs, Open, Unreported int
}

// Usage is the bill's total.
func (b Bill) Usage() (u core.Usage) {
	for _, p := range b {
		for _, m := range p.Models {
			u = u.Add(m.Usage)
		}
	}
	return u
}

// OwnUsage is what r spent itself: its usage without that of the
// Subagent children it holds, stored (among kids) or lost. A run holds
// the usage of the children whose id is below its own (<id>/…, the record
// contract); a session's step or a stock agent never held its child's.
// What a child that never reported used is in none.
func OwnUsage(r RunRow, kids []RunRow) core.Usage {
	own := LessUsage(r.Usage, r.LostUsage)
	for _, k := range kids {
		if pending, _ := k.UsagePending(); !pending && r.holds(k) {
			own = LessUsage(own, k.Usage)
		}
	}
	return own
}

// OwnModels is OwnUsage by the model that answered. What the records of
// the run's steps do not account for is its own model's.
func OwnModels(r RunRow, kids []RunRow) []ModelUsage {
	left := OwnUsage(r, kids)
	var parts []ModelUsage
	for _, m := range r.Answered {
		rest := LessUsage(left, m.Usage)
		m.Usage, left = LessUsage(left, rest), rest
		if m.Usage != (core.Usage{}) {
			parts = append(parts, m)
		}
	}
	if left != (core.Usage{}) || len(parts) == 0 {
		parts = append(parts, ModelUsage{Provider: r.Provider, Model: r.Model, Usage: left})
	}
	_, parts = SumModelUsage(parts)
	return parts
}

// LostChildren is what of r's usage no stored child accounts for: its
// LostUsage without what those of kids that never reported say they used.
func LostChildren(r RunRow, kids []RunRow) core.Usage {
	lost := r.LostUsage
	for _, k := range kids {
		if pending, _ := k.UsagePending(); pending && r.holds(k) {
			lost = LessUsage(lost, k.Usage)
		}
	}
	return lost
}

func (r RunRow) holds(k RunRow) bool { return strings.HasPrefix(k.ID, r.ID+"/") }

// UsagePending is whether r's usage is not its bill: a run reports it
// when it ends, and until then Usage is what its steps that ended used.
// open is whether it still may.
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
	p := BillPart{Models: OwnModels(r, kids), Runs: 1}
	if pending, open := r.UsagePending(); open {
		p.Open = 1
	} else if pending {
		p.Unreported = 1
	}
	if r.LostUsage == (core.Usage{}) {
		return []BillPart{p}
	}
	lost := BillPart{Models: []ModelUsage{{Usage: LostChildren(r, kids)}}}
	if r.ChildLost(kids) {
		lost.Runs, lost.Unreported = 1, 1
	}
	return []BillPart{p, lost}
}

// SumBill is parts as a Bill, one part per set of models; nil for none.
func SumBill(parts []BillPart) Bill {
	parts = slices.Clone(parts)
	slices.SortStableFunc(parts, func(a, b BillPart) int { return slices.CompareFunc(a.Models, b.Models, compareModels) })
	var out Bill
	for _, p := range parts {
		n := len(out)
		if n == 0 || slices.CompareFunc(out[n-1].Models, p.Models, compareModels) != 0 {
			p.Models = slices.Clone(p.Models)
			out = append(out, p)
			continue
		}
		o := &out[n-1]
		for i, m := range p.Models {
			o.Models[i].Usage = o.Models[i].Usage.Add(m.Usage)
		}
		o.Runs, o.Open, o.Unreported = o.Runs+p.Runs, o.Open+p.Open, o.Unreported+p.Unreported
	}
	return out
}

func compareModels(a, b ModelUsage) int {
	return cmp.Or(strings.Compare(a.Provider, b.Provider), strings.Compare(a.Model, b.Model))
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
