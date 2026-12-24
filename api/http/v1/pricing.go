package v1

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
	pricing "github.com/weftbase/weftbase/observe/cost"
)

// Cost: the server prices usage at read time from a pricing
// table (observe/cost: the table, its file format and the formula) —
// never stored, never sent anywhere, nothing fetched. An operator
// replaces the default with Pricing, WEFT_PRICING=<path> or weftbase
// dev --pricing <path>.
//
// # On the wire
//
// Every priced object carries cost_usd (null when unknown — never 0 for
// an unpriced model), cost_known, cache ("exact" | "not_reported"), and
// when unknown cost_badge ("unpriced": no row matches the model;
// "unknown": the figure cannot be computed yet or at all) with
// cost_reason naming why in one short line ("openai/x has no price";
// a set's "2 of 9 turns unpriced: no price for openai/x, acme/y" — never
// one clause per run), and unpriced_models: the provider/model pairs
// without a price behind the figure, deduped and sorted (a run row's
// delegated_unpriced_models the same for its subagents), so a page can
// say it once over its rows. Both lists, and the reason's, stop at five
// models: a sixth and more read as one last element "(+n)".
//
// A scripted model — every model of the wefttest provider, and the
// runtime's scripted engine — that no row
// of the table matches is priced by a built-in
// rule: an exact $0 (cost_known true, cache "exact") with cost_badge
// "scripted". Nothing bills it; the rule is Go code, not a pricing.json
// row, so an override file cannot lose it (a row that matches — a test
// pricing its scripted model — wins, as every first match does). Any
// other provider that wraps a scripted model ships its own row: the rule
// covers only the models this repository knows nothing bills.
//
// The core reports a run's usage once, at its end. Until then, and when
// the end never arrived, a run row has what the steps that ended used
// (usage_partial, the cost "so far"), and in a set's figure the run is
// "unknown", that part in cost_partial. With no step ended its cost is
// "unknown" ("running: usage arrives at run end").
//
// Run rows (lists, documents, children, search hits, live frames,
// the export) and a step's children[] add
// delegated_cost_usd / delegated_cost_known / delegated_cost_reason. A
// core run's usage includes its Subagent children's (the core
// rolls them up) — the runs whose id is <run id>/<step>/<call> — so
// cost_usd is the run's own model calls: its usage minus those direct
// children's, each call's part priced at the model that answered it, and
// delegated_cost_usd is the sum of its Subagent descendants' own costs —
// two numbers, never folded (null and known false when any is unpriced
// or running). A weft session's step runs its calls after its run ended,
// so that run's usage never held the children's: nothing is subtracted,
// and they are delegated all the same. The runs linked to it by
// weft.caller.run.id — a Generate inside a tool handler — are neither:
// they carry their own figures on their own rows.
//
// A session's and a turn's figures come from the store, which counted
// each run's own usage once (obsdb.Bill): cost_usd prices exactly what
// usage counts, the turns' runs and their Subagent children. Apart, each
// with a cost of its own and in no other figure: delegated_* (the
// sessions the turns started, whose own rows price the same calls),
// generated_* (a Generate inside a handler) and summarizer_* (the
// session's compactions). A step's cost_usd prices its own model call
// (step_finish's usage).
//
// The model that answered is what the call's span names
// (gen_ai.response.model; the provider is its answering attempt's), or
// for a step without that span what its step_finish names, then on the
// run's provider: only an attempt names another. When neither names one
// it is the model asked for, and usage that no record of a step accounts
// for is the run's model's.

// Pricing sets the table the server prices usage with.
// Without it New uses cost.Default. The table replaces the default
// whole.
func Pricing(t pricing.Table) Option {
	return func(c *config) {
		t.Models = slices.Clone(t.Models)
		if t.Source == "" {
			t.Source = pricing.SourceOption
		}
		c.pricing = &t
	}
}

// resolvePricing is New's rule: the Pricing option, else the default
// table. Reading WEFT_PRICING is the CLI's business, never the
// server's.
func resolvePricing(c *config) {
	if c.pricing != nil {
		// A Go-built row without a provider is the any-provider row, as
		// a file's missing provider loads.
		for i := range c.pricing.Models {
			if c.pricing.Models[i].Provider == "" {
				c.pricing.Models[i].Provider = pricing.AnyProvider
			}
		}
		return
	}
	t := pricing.Default()
	c.pricing = &t
}

// Cost badges (cost_badge).
const (
	costUnpriced = pricing.BadgeUnpriced // no row matches the model
	costUnknown  = "unknown"             // the figure could not be computed
	costScripted = pricing.BadgeScripted // a known, exact $0: a scripted model
	// costEstimate is a known figure priced at a stand-in model's rates:
	// a summarizer call whose own model was not recorded, priced at its
	// turn's.
	costEstimate = "estimate"
)

// estimateReason is cost_reason's words on a summarizer figure priced
// at its turn's model (costEstimate).
const estimateReason = "priced at the turn's model: the summarizer's model was not recorded"

// Cache marks (cache) and the words on a scripted figure.
const (
	cacheExact       = pricing.CacheExact
	cacheNotReported = pricing.CacheNotReported
	scriptedReason   = pricing.ScriptedReason
	cacheNote        = pricing.CacheNote
)

// cacheOf is observe/cost's CacheOf.
func cacheOf(u core.Usage) string { return pricing.CacheOf(u) }

// costFields is the cost block every priced object carries.
type costFields struct {
	CostUSD    *float64 `json:"cost_usd"`
	CostKnown  bool     `json:"cost_known"`
	CostBadge  string   `json:"cost_badge,omitempty"`
	CostReason string   `json:"cost_reason,omitempty"`
	Cache      string   `json:"cache"`
	// UnpricedModels are the provider/model pairs without a price
	// behind the figure, deduped in order (absent when none).
	UnpricedModels []string `json:"unpriced_models,omitempty"`
	// CostPartial is an unknown set figure's known part: how many of its
	// runs are priced (statistics: of its models and the runs whose usage is
	// not known), of how many, and what is known of their
	// sum — "≥ $x · k of n runs priced": of a run that is not priced whole,
	// what the steps that ended or the models with a price come to. Absent
	// on a known figure, and when no part is priced.
	CostPartial *costPartial `json:"cost_partial,omitempty"`
}

// costPartial is cost_partial: usd is the priced parts' sum (rounded
// as cost_usd), priced of of the set's parts are known whole.
type costPartial struct {
	USD    float64 `json:"usd"`
	Priced int     `json:"priced"`
	Of     int     `json:"of"`
}

// delegatedFields is a run's subagent bill beside its own.
type delegatedFields struct {
	DelegatedCostUSD    *float64 `json:"delegated_cost_usd"`
	DelegatedCostKnown  bool     `json:"delegated_cost_known"`
	DelegatedCostReason string   `json:"delegated_cost_reason,omitempty"`
	// DelegatedUnpricedModels are the subagents' unpriced models.
	DelegatedUnpricedModels []string `json:"delegated_unpriced_models,omitempty"`
}

// cost is one computed figure before it goes on the wire.
type cost struct {
	usd           float64
	known         bool
	badge, reason string
	cache         string
	// models are the unpriced models behind the figure (deduped). A
	// set's figure also counts its runs, those not known yet and those
	// without a price; why is a tally's first unknown part's reason
	// ("<run id>: running: …").
	models                  []string
	runs, unknown, unpriced int
	why                     string
	// floor is what the priced parts of an unknown set come to.
	floor  float64
	priced int
}

// addModels adds ms to the deduped list, kept sorted: a set's (or a
// run's subagents') models read in one order whatever order the runs
// were summed in (a children read's order is not the page's), so
// unpriced_models, delegated_unpriced_models and a reason's list are
// stable — and the five a cap keeps are the same five.
func addModels(list []string, ms ...string) []string {
	for _, m := range ms {
		if i, found := slices.BinarySearch(list, m); !found {
			list = slices.Insert(list, i, m)
		}
	}
	return list
}

// maxModels caps a model list on the wire and in a reason: the first
// maxModels, then "(+n)" for the rest — the truncation said, never
// silent.
const maxModels = 5

// capModels is list cut at maxModels, its last element "(+n)" when cut.
func capModels(list []string) []string {
	if len(list) <= maxModels {
		return list
	}
	return append(slices.Clone(list[:maxModels]), fmt.Sprintf("(+%d)", len(list)-maxModels))
}

// fields is c on the wire: rounded, null when unknown.
func (c cost) fields() costFields {
	out := costFields{CostKnown: c.known, CostBadge: c.badge, CostReason: c.reason, Cache: c.cache, UnpricedModels: capModels(c.models)}
	if !c.known && (c.priced > 0 || c.floor > 0) {
		out.CostPartial = &costPartial{USD: round6(c.floor), Priced: c.priced, Of: c.runs}
	}
	if c.known && c.cache == cacheNotReported && out.CostReason == "" {
		out.CostReason = cacheNote
	}
	if c.known {
		v := round6(c.usd)
		out.CostUSD = &v
	}
	return out
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// price is u's cost on provider/model under t (observe/cost's
// formula), as the figure the coster sums.
func price(t *pricing.Table, provider, model string, u core.Usage) cost {
	q := t.Price(provider, model, u)
	return cost{usd: q.USD, known: q.Known, badge: q.Badge, reason: q.Reason, cache: q.Cache, models: q.Models}
}

// priceModels is price over the parts of one run: known when every
// model's is.
func priceModels(t *pricing.Table, parts []obsdb.ModelUsage) cost {
	if len(parts) == 1 {
		c := price(t, parts[0].Provider, parts[0].Model, parts[0].Usage)
		c.floor, c.runs = c.usd, 1
		return c
	}
	out := cost{known: true, cache: cacheExact, runs: 1}
	var reasons []string
	scripted := len(parts) > 0
	for _, p := range parts {
		c := price(t, p.Provider, p.Model, p.Usage)
		scripted = scripted && c.badge == costScripted
		out.floor += c.usd
		if c.cache == cacheNotReported {
			out.cache = cacheNotReported
		}
		if !c.known {
			out.known, out.badge = false, c.badge
			out.models, reasons = addModels(out.models, c.models...), append(reasons, c.reason)
		}
	}
	if out.known {
		out.usd = out.floor
	}
	out.reason = strings.Join(reasons, ", ")
	if scripted {
		out.badge, out.reason = costScripted, scriptedReason
	}
	return out
}

// coster prices run rows for one request: it reads each run's subagent
// children once (obsdb's Runs with the run as parent) and memoizes each
// run's split, so a page of rows and their trees costs one children
// read per run.
type coster struct {
	ctx   context.Context
	db    obsdb.DB
	table *pricing.Table
	kids  map[string][]obsdb.RunRow
	memo  map[string]runCost
	// capped marks the runs whose children primeTrees stopped short of
	// (its primeChildCap, or ChildRuns' obsdb.ErrChildRunsCapped): their
	// figures and counts read not known, never read one at a time.
	capped map[string]bool
	primed int // child rows primeTrees read so far
}

// runCost is one run's own and delegated figures.
type runCost struct {
	own, delegated cost
	// soFar is own of a run that has not reported its usage: what its
	// steps that ended cost.
	soFar *cost
	id    string // the run's, named in a tally's reason
	// split says the usage below is known: the children were read and
	// the run has a Subagent child; ownUsage is the run's usage without
	// theirs, delUsage its Subagent children's summed (each already its
	// whole subtree's).
	split              bool
	ownUsage, delUsage core.Usage
}

// total is own + delegated: the run's whole bill (search's sort key).
func (rc runCost) total() (float64, bool) {
	return rc.own.usd + rc.delegated.usd, rc.own.known && rc.delegated.known
}

func (s *Server) coster(ctx context.Context) *coster {
	return &coster{ctx: ctx, db: s.db, table: s.pricing, kids: map[string][]obsdb.RunRow{}, memo: map[string]runCost{}, capped: map[string]bool{}}
}

// under counts the runs under id at any depth, from the children
// already read (prime, primeTrees): no read of its own. truncated says
// a level was not read whole.
func (c *coster) under(id string, depth int) (n int, truncated bool) {
	if depth > 32 {
		return 0, true
	}
	truncated = c.capped[id]
	for _, k := range c.kids[id] {
		below, cut := c.under(k.ID, depth+1)
		n += 1 + below
		truncated = truncated || cut
	}
	return n, truncated
}

// prime records a run's children already read (a run document's).
func (c *coster) prime(id string, kids []obsdb.RunRow) {
	if kids == nil {
		kids = []obsdb.RunRow{}
	}
	c.kids[id] = kids
}

// primeTrees reads the subagent trees of a page of runs before they are
// priced: one obsdb.TreeReader.ChildRuns read per
// level of the trees — the page's runs, then their core Subagent
// children, … — instead of a children read per run, so a runs list or
// a search page costs as many reads as its deepest tree has levels. A
// run already primed is not read again. Without a TreeReader, or when
// a level's read fails, it stops: the runs left unprimed read their
// children one at a time (children), as before. Bounded: once
// primeChildCap child rows have been read for this coster (or a level
// holds more than ChildRuns reads, obsdb.ErrChildRunsCapped), the
// level's runs are capped — their cost and children counts read not
// known (children_unknown), not read again run by run.
func (c *coster) primeTrees(recs []obsdb.RunRow) {
	tr, ok := c.db.(obsdb.TreeReader)
	if !ok {
		return
	}
	var ids []string
	for _, r := range recs {
		if _, done := c.kids[r.ID]; !done {
			ids = append(ids, r.ID)
		}
	}
	for len(ids) > 0 {
		kids, err := tr.ChildRuns(c.ctx, ids)
		n := 0
		for _, k := range kids {
			n += len(k)
		}
		if errors.Is(err, obsdb.ErrChildRunsCapped) || (err == nil && c.primed+n > primeChildCap) {
			slog.DebugContext(c.ctx, "weftbase: a page's subagent trees hold too many child runs to read: their cost and counts are not known",
				"cap", primeChildCap, "runs", len(ids))
			for _, id := range ids {
				c.capped[id] = true
			}
			return
		}
		if err != nil {
			slog.DebugContext(c.ctx, "weftbase: a page's subagent children could not be read at once; reading them per run", "err", err)
			return
		}
		c.primed += n
		var next []string
		for _, id := range ids {
			c.prime(id, kids[id])
			for _, k := range c.kids[id] { // the scope's: a hidden child is never walked
				if _, done := c.kids[k.ID]; !done {
					next = append(next, k.ID)
				}
			}
		}
		ids = next
	}
}

// primeChildCap bounds the child rows primeTrees reads for one coster
// (a request): obsdb.ChildRunsCap, the bound the per-run walk had
// (costerChildPages × 500). A variable for tests.
var primeChildCap = obsdb.ChildRunsCap

// errChildrenCapped is children's answer for a run primeTrees capped.
var errChildrenCapped = fmt.Errorf("more than %d child runs under the runs read: too many to read at once", obsdb.ChildRunsCap)

// costerChildPages bounds the children walk of one run: 20 pages of 500.
const costerChildPages = 20

// children is the run's direct subagent children.
func (c *coster) children(id string) ([]obsdb.RunRow, error) {
	if k, ok := c.kids[id]; ok {
		return k, nil
	}
	if c.capped[id] {
		return nil, errChildrenCapped
	}
	var out []obsdb.RunRow
	q := obsdb.RunQuery{ParentRunID: id, Limit: 500}
	for pages := 0; ; pages++ {
		if pages == costerChildPages {
			return nil, fmt.Errorf("more than %d children", costerChildPages*500)
		}
		page, err := c.db.Runs(c.ctx, q)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Runs...)
		if page.NextBefore == nil || len(page.Runs) == 0 {
			break
		}
		q.Before, q.BeforeID = *page.NextBefore, page.NextBeforeID
	}
	c.prime(id, out)
	return c.kids[id], nil
}

// cost is rec's own and delegated figures (memoized).
func (c *coster) cost(rec obsdb.RunRow) runCost {
	if rc, ok := c.memo[rec.ID]; ok {
		return rc
	}
	c.memo[rec.ID] = runCost{} // a cycle (never written by the core) reads as zero, not a hang
	rc := c.compute(rec)
	c.memo[rec.ID] = rc
	return rc
}

func (c *coster) compute(rec obsdb.RunRow) runCost {
	all, err := c.children(rec.ID)
	if err != nil {
		slog.DebugContext(c.ctx, "weftbase: a run's subagent children could not be read: its cost is not known", "run", rec.ID, "err", err)
		why := "the run's subagent children could not be read, so its own usage cannot be told from theirs"
		if errors.Is(err, errChildrenCapped) {
			why = "the run's subagent children are past the " + strconv.Itoa(obsdb.ChildRunsCap) + " child runs one read takes, so its own usage cannot be told from theirs"
		}
		return runCost{
			own:       cost{badge: costUnknown, reason: why, cache: cacheOf(rec.Usage)},
			delegated: cost{badge: costUnknown, reason: why, why: rec.ID + ": " + why},
		}
	}
	ownUsage, delUsage := obsdb.OwnUsage(rec, all), obsdb.LostChildren(rec, all)
	var parts []runCost
	for _, k := range all {
		delUsage = delUsage.Add(k.Usage)
		kc := c.cost(k)
		kc.id = k.ID
		parts = append(parts, kc)
	}
	// The cause is carried: one child whose figure is unknown (running,
	// its end never arrived, its children unreadable) makes the
	// delegated figure unknown, not unpriced.
	if rec.ChildLost(all) {
		parts = append(parts, runCost{id: rec.ID, own: cost{badge: costUnknown, reason: childLost}, delegated: cost{known: true}})
	}
	del := tally("child run", parts)
	out := runCost{own: priceModels(c.table, obsdb.OwnModels(rec, all)), delegated: del, split: len(parts) > 0, ownUsage: ownUsage, delUsage: delUsage}
	if why := usagePending(rec); why != "" {
		soFar := out.own
		if rec.Usage == (core.Usage{}) {
			out.split = false
		} else {
			out.soFar = &soFar
		}
		out.own = cost{badge: costUnknown, reason: why, cache: cacheOf(ownUsage), floor: soFar.floor, runs: 1}
	}
	return out
}

// tally sums the whole bills of some runs (each one's own + delegated),
// a run's Subagent children or a chain's runs, called noun in its reason,
// into one figure, known when every part is. Otherwise its
// badge is "unknown" when any run is not known yet (still running, its
// end never arrived: it has a price, its usage has not arrived), else
// "unpriced"; and its reason is one line counting the runs — every
// descendant, never one clause per run: "2 of 3 child runs unpriced: no
// price for openai/x, acme/y", "1 of 3 child runs' cost not known yet
// (p/0/c: running: …)".
func tally(noun string, parts []runCost) cost {
	out := cost{known: true}
	for _, p := range parts {
		out.usd += p.own.usd + p.delegated.usd
		out.floor += p.own.floor + p.delegated.floor
		if p.own.known {
			out.priced++
		}
		out.priced += p.delegated.priced
		out.models = addModels(out.models, p.own.models...)
		out.models = addModels(out.models, p.delegated.models...)
		out.runs += 1 + p.delegated.runs
		out.unknown += p.delegated.unknown
		out.unpriced += p.delegated.unpriced
		if p.own.badge == costUnknown && out.why == "" {
			out.why = p.id + ": " + p.own.reason
		}
		if out.why == "" {
			out.why = p.delegated.why
		}
		switch {
		case p.own.badge == costUnknown:
			out.unknown++
		case !p.own.known:
			out.unpriced++
		}
		if !p.delegated.known && p.delegated.unknown+p.delegated.unpriced == 0 {
			out.unknown++ // its children could not be read: none counted
		}
	}
	return out.settle(noun, true)
}

// settle makes a sum that counted its runs a figure: known when every
// run is, else why it is not, in runs. yet is whether what is not known
// may still arrive.
func (c cost) settle(noun string, yet bool) cost {
	if c.unknown+c.unpriced == 0 {
		return c
	}
	c.known, c.usd = false, 0
	if c.unknown > 0 {
		c.badge = costUnknown
		word := ""
		if yet {
			word = " yet"
		}
		c.reason = fmt.Sprintf("%d of %d %ss' cost not known%s (%s)", c.unknown, c.runs, noun, word, c.why)
		if c.unpriced > 0 {
			c.reason += fmt.Sprintf("; %d unpriced", c.unpriced)
		}
	} else {
		c.badge = costUnpriced
		c.reason = fmt.Sprintf("%d of %d %ss unpriced", c.unpriced, c.runs, noun)
	}
	if len(c.models) > 0 {
		c.reason += ": no price for " + strings.Join(capModels(c.models), ", ")
	}
	return c
}

// billCost prices a bill: known when every run's usage is and every model
// of it has a price. A bill of scripted
// models alone is the scripted badge's exact $0.
func (s *Server) billCost(b obsdb.Bill) cost {
	out := cost{known: true}
	open, scripted := 0, len(b) > 0
	for _, p := range b {
		q := priceModels(s.pricing, p.Models)
		pending := p.Open + p.Unreported
		out.runs += p.Runs
		out.unknown += pending
		open += p.Open
		out.usd += q.usd
		out.floor += q.floor
		if q.known {
			out.priced += p.Runs - pending
		} else {
			out.unpriced += p.Runs - pending
			if p.Runs > pending {
				out.models = addModels(out.models, q.models...)
			}
		}
		scripted = scripted && q.badge == costScripted
	}
	if out.why = unreported; open > 0 {
		out.why = runningUsage
	}
	out = out.settle("run", open > 0)
	usage := b.Usage()
	if out.cache = cacheOf(usage); usage == (core.Usage{}) {
		out.cache = cacheExact // a $0 that nothing can have overstated
	}
	if out.known && scripted {
		out.badge, out.reason, out.cache = costScripted, scriptedReason, cacheExact
	}
	return out
}

// runningUsage and unreported are why a run's usage is not known.
const (
	runningUsage = "running: usage arrives at run end"
	unreported   = "the run's end never arrived, its spans report no usage, or its records are not stored"
	childLost    = "a Subagent's own records are not stored: which model spent its part of the usage is not known"
	untraced     = "nothing of the run was traced: its usage is not recorded"
)

// billFields is a bill's cost on the wire, nil for the bill of no run.
func (s *Server) billFields(b obsdb.Bill) *costFields {
	if len(b) == 0 {
		return nil
	}
	f := s.billCost(b).fields()
	return &f
}

// usagePending says why a run's usage is not its bill yet: the core
// reports a run's usage once, at its end (run_finish, the invoke_agent
// span), so a running run — or one whose end never arrived (Finished
// unset: the same records set both) — has at most a part of it; a derived
// run whose stock spans report no usage has none either
// (derivedUsageUnknown). "" when the usage is recorded.
func usagePending(rec obsdb.RunRow) string {
	switch pending, open := rec.UsagePending(); {
	case !pending:
		return ""
	case open:
		return runningUsage
	case rec.Finished == nil:
		return "the run's end (run_finish or its invoke_agent span) never arrived: its whole usage is not recorded"
	}
	return derivedUsageUnknown
}

// derivedUsageUnknown is the cost reason of a derived run (or step)
// whose stock spans report no usage, or only zeros (weft's record contract
// §9): its cost is unknown, never a known $0. A derived run's row holds
// the fold, which cannot tell absent keys from zero ones, so both read
// this way — on the row and on its steps alike.
const derivedUsageUnknown = "the stock spans report no (or zero) usage (gen_ai.usage.* absent or 0 on the root and its chat spans): the cost is unknown"

// row is row(rec) with its cost.
func (c *coster) row(rec obsdb.RunRow) runRow {
	out := row(rec)
	c.fill(&out, rec)
	return out
}

// soFar is the reason beside a cost that is a part.
const soFar = "so far: the steps that have ended"

// fill sets a run row's cost blocks.
func (c *coster) fill(out *runRow, rec obsdb.RunRow) {
	rc := c.cost(rec)
	out.costFields, out.bill = rc.own.fields(), rc
	if rc.soFar != nil {
		out.UsagePartial, out.costFields = true, rc.soFar.fields()
		out.CostReason = cmp.Or(out.CostReason, soFar)
	}
	out.delegatedFields = rc.delegated.delegatedFields()
	if rc.split {
		own, del := rc.ownUsage, rc.delUsage
		out.OwnUsage, out.DelegatedUsage = &own, &del
	}
	// The children the cost read (primed for a page, else read for this
	// row): their count and failures ride on the row, no read more.
	// When that read failed (or only a set's part is held) the count is
	// not known: children_unknown, never an absent count that reads as
	// "no subagents".
	kids, read := c.kids[rec.ID]
	if !read {
		out.ChildrenUnknown = true
	}
	for _, k := range kids {
		out.ChildrenCount++
		if k.Status == obsdb.StatusFailed {
			out.ChildrenFailed++
		}
	}
}

func (c cost) delegatedFields() delegatedFields {
	out := delegatedFields{DelegatedCostKnown: c.known, DelegatedCostReason: c.reason, DelegatedUnpricedModels: capModels(c.models)}
	if c.known {
		v := round6(c.usd)
		out.DelegatedCostUSD = &v
	}
	return out
}

// ── /v1/meta and GET /v1/settings/pricing ─────────────────────────

// metaPricing is /v1/meta's pricing block.
type metaPricing struct {
	Source string `json:"source"`
	// Path is the override file's, under db.path's rule (mayReadDBPath);
	// absent for the default table, a Go-built one, or another caller.
	Path   string `json:"path,omitempty"`
	Dated  string `json:"dated"`
	Models int    `json:"models"`
}

func (s *Server) metaPricing(r *http.Request) metaPricing {
	out := metaPricing{Source: s.pricing.Source, Dated: s.pricing.Dated, Models: len(s.pricing.Models)}
	if hostDetails(r) {
		out.Path = s.pricing.Path
	}
	return out
}

// pricingDoc is GET /v1/settings/pricing: the effective table in the
// override file's shape (so it saves as a WEFT_PRICING file and loads
// back — LoadPricing accepts the source and path keys), plus where it
// came from.
type pricingDoc struct {
	Source string               `json:"source"`
	Path   string               `json:"path,omitempty"`
	Dated  string               `json:"dated"`
	Note   string               `json:"note,omitempty"`
	Models []pricing.ModelPrice `json:"models"`
}

// servePricing answers GET /v1/settings/pricing (capability pricing):
// every valid identity may read it — prices are not secrets — and the
// file's path follows db.path's rule.
func (s *Server) servePricing(w http.ResponseWriter, r *http.Request) {
	doc := pricingDoc{Source: s.pricing.Source, Dated: s.pricing.Dated, Note: s.pricing.Note, Models: s.pricing.Models}
	if doc.Models == nil {
		doc.Models = []pricing.ModelPrice{}
	}
	if hostDetails(r) {
		doc.Path = s.pricing.Path
	}
	writeJSON(w, r, http.StatusOK, doc)
}
