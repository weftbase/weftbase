package obsdb

import (
	"cmp"
	"slices"

	"github.com/weftbase/weft/core"
)

// Bill is what a set of runs spent, by the model that was asked: what a
// reader prices. A model call is in one part of one run's: a run that
// reports its Subagent children's usage in its own counts here without
// them. Sorted by provider, then model.
type Bill []BillPart

// BillPart is one model's part of a Bill: its runs, those of them that
// are not over (a run reports its usage when it ends), and those that
// are and never reported any — their end never arrived, or a run made of
// stock spans that carry none.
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

// BillOf is one run's part of a bill: own is what it spent itself.
func BillOf(r RunRow, own core.Usage) BillPart {
	p := BillPart{ModelUsage: ModelUsage{Provider: r.Provider, Model: r.Model, Usage: own}, Runs: 1}
	switch {
	case r.Status == StatusRunning:
		p.Open = 1
	case r.Finished == nil, r.Derived && r.Usage == (core.Usage{}):
		p.Unreported = 1
	}
	return p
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
