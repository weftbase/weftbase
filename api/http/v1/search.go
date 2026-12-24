package v1

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// GET /v1/runs?q= (search): runs found by what they said and did —
// prompt, answer, error, tool names — through the database's
// obsdb.Searcher, answered as run rows. Capability "search".
//
// The parameters:
//
//	q           search terms: whitespace-separated, "quoted phrase" one term;
//	            every term a case-insensitive substring of the run's prompt,
//	            answer, error or a tool name (obsdb.ParseSearch, SearchQuery)
//	agent       the agent's name, exact
//	tool        a tool the run called, exact name
//	status      running | succeeded | failed | interrupted
//	model       the run's model name, exact
//	error       a case-insensitive substring of the run's error
//	since       RFC 3339: started at or after
//	until       RFC 3339: started before
//	min_tokens  input + output tokens at least (a non-negative integer)
//	stopped_by  what ended the run, exact (has_tool_call:submit, usage_limit,
//	            canceled, …), or a prefix when it ends in ':' (has_tool_call:)
//	error_type  a failed run's kind, exact (max_steps, usage_limit, cancelled,
//	            model_error, …)
//	min_cost    USD at least (a non-negative number): the run's whole bill,
//	            own + delegated (pricing.go); an unpriced run never matches
//	error_class a failure class, exact (the facet's class string: the
//	            error text with numbers and ids normalised, obsdb.ErrorClass);
//	            capability stats
//	sort        started (default, newest first) | duration (longest first) |
//	            tokens (most first) | cost (own + delegated, most first;
//	            unpriced runs after every priced one, newest first)
//	limit       page size (0 = 50, max 500)
//	offset      rows to skip (0..100000); next_offset is the next page's
//
// and /v1/runs' own filters with their meaning there: session,
// public_id, parent ("" top-level only, "*" all, a run id its
// children), all, tag.<k>=<v>. Hits are run rows and nothing else: no
// snippet.

//
// Cost is computed at read time, never stored, so min_cost and
// sort=cost are applied here, not in SQL — one rule for both backends:
// The server reads the match's first costSortCap runs in the order asked
// (newest first for sort=cost), prices each (its own and its subagent
// children's cost), filters and orders them, and pages the result with
// offset and limit. A match larger than the cap is cut there, and the
// body says so: cost_sort_cap is the cap, present exactly when the
// match ran past it (total then counts the capped set).

// searchPage is GET /v1/runs?q= (search)'s body: the whole match's count, one
// page of run rows in the order asked, the order, and the next page's
// offset (null on the last page).
type searchPage struct {
	// Total and TotalExact: as on the list (runsPage).
	Total      int  `json:"total"`
	TotalExact bool `json:"total_exact"`
	// Partial: as on the list — the page was cut by the read's budget,
	// or the search reached its deepest offset (MaxSearchOffset) with
	// rows left: next_offset is then null.
	Partial    bool     `json:"partial,omitempty"`
	Runs       []runRow `json:"runs"`
	Sort       string   `json:"sort"`
	NextOffset *int     `json:"next_offset"`
	// CostSortCap is costSortCap when min_cost or sort=cost read a match
	// larger than it: the runs past it were neither priced nor listed.
	CostSortCap *int `json:"cost_sort_cap,omitempty"`
	// Facets are the match's facets (absent when the database cannot
	// aggregate: capability stats).
	Facets *searchFacets `json:"facets,omitempty"`
}

// searchFacets is /v1/runs?q= (search)'s facets block.
// error_class is the match's failures grouped by their normalised
// error text (obsdb.ErrorClass: numbers N, ids <id>, quoted strings
// kept), most runs first, at most errorClassFacetMax classes — counted
// over the match without its own error_class filter, so the facet
// lists the classes a click could switch to. Each class string is the
// error_class filter's value as it stands. error_class_capped is true
// when the match held more than obsdb.MaxErrorTexts distinct error
// texts: the rarest were not read, so the counts (and a class filter)
// cover the most frequent texts only.
type searchFacets struct {
	ErrorClass       []errorClassCount `json:"error_class"`
	ErrorClassCapped bool              `json:"error_class_capped,omitempty"`
}

type errorClassCount struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// errorClassFacetMax caps the facet's classes.
const errorClassFacetMax = 20

// errorClasses reads the error texts of query's match once
// (obsdb.Aggregator.ErrorCounts) and, when class is set, narrows
// query to the texts of that class (RunQuery.Errs: a class no text
// folds into matches no run); with facet it returns the error_class
// facet too. A database that cannot aggregate has no facet and answers
// a class filter 501. ok false: the answer was written.
func (s *Server) errorClasses(w http.ResponseWriter, r *http.Request, query *obsdb.SearchQuery, class string, facet bool) (*searchFacets, bool) {
	agg, isAgg := s.db.(obsdb.Aggregator)
	if !isAgg {
		if class != "" {
			writeError(w, r, http.StatusNotImplemented, "not_implemented", offStats)
			return nil, false
		}
		return nil, true
	}
	if !facet && class == "" {
		return nil, true
	}
	counts, capped, err := agg.ErrorCounts(r.Context(), *query)
	if errors.Is(err, obsdb.ErrInvalidSearch) {
		badRequest(w, r, err.Error())
		return nil, false
	}
	if err != nil {
		dbError(w, r, "error classes", "", err)
		return nil, false
	}
	if class != "" {
		query.Errs = obsdb.ErrorClassTexts(counts, class)
	}
	if !facet {
		return nil, true
	}
	out := &searchFacets{ErrorClass: []errorClassCount{}, ErrorClassCapped: capped}
	for _, c := range obsdb.ErrorClasses(counts, errorClassFacetMax) {
		out.ErrorClass = append(out.ErrorClass, errorClassCount{Class: c.Class, Count: c.Count})
	}
	return out, true
}

// costSortCap bounds the runs min_cost / sort=cost price per request.
// A var only so TestCostSortCap can lower it; nothing else writes it.
var costSortCap = 2000

// sortCost is sort=cost: the server's own order, not obsdb's.
const sortCost = "cost"

func (s *Server) serveSearch(w http.ResponseWriter, r *http.Request) {
	srch, ok := s.db.(obsdb.Searcher)
	if !ok { // the group registers only when it is; kept for a swapped DB
		writeError(w, r, http.StatusNotFound, "not_found", "this database cannot search")
		return
	}
	q := r.URL.Query()
	query := obsdb.SearchQuery{
		RunQuery: obsdb.RunQuery{
			Agent:       q.Get("agent"),
			Session:     sessionParam(q),
			PublicID:    q.Get("public_id"),
			StoppedBy:   q.Get("stopped_by"),
			ErrorType:   q.Get("error_type"),
			ParentRunID: parentParam(q),
			Meta:        tagParams(q),
		},
		Text:  q.Get("q"),
		Tool:  q.Get("tool"),
		Model: q.Get("model"),
		Error: q.Get("error"),
	}
	var minCost *float64
	if _, set := q["min_cost"]; set {
		v, err := strconv.ParseFloat(q.Get("min_cost"), 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			badRequest(w, r, "min_cost must be a non-negative number of USD")
			return
		}
		minCost = &v
	}
	byCost := false
	switch v := q.Get("sort"); v {
	case "", string(obsdb.SortStarted), string(obsdb.SortDuration), string(obsdb.SortTokens):
		query.Sort = obsdb.SearchSort(v)
	case sortCost:
		byCost = true
	default:
		badRequest(w, r, "sort must be started, duration, tokens or cost")
		return
	}
	// status and chains, as on the list (runview.go). The
	// search pages and counts first: total and next_offset are the trace
	// store's matches, and a page can hold fewer rows than limit.
	ctl := s.control(r)
	v, ok := viewParams(w, r, q, ctl, &query.RunQuery, false)
	if !ok {
		return
	}
	v.mapped = true
	if v := q.Get("all"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badRequest(w, r, "all must be true or false (1 or 0)")
			return
		}
		if b && query.ParentRunID == "" {
			query.ParentRunID = "*"
		}
	}
	for _, p := range []struct {
		name string
		dst  *time.Time
	}{{"since", &query.Since}, {"until", &query.Until}} {
		if v := q.Get(p.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				badRequest(w, r, p.name+" must be RFC 3339: "+err.Error())
				return
			}
			*p.dst = t
		}
	}
	if v := q.Get("min_tokens"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			badRequest(w, r, "min_tokens must be a non-negative integer")
			return
		}
		query.MinTokens = n
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > obsdb.MaxSearchOffset {
			badRequest(w, r, "offset must be an integer in 0.."+strconv.Itoa(obsdb.MaxSearchOffset))
			return
		}
		query.Offset = n
	}
	limit, ok := limitParam(w, r, q)
	if !ok {
		return
	}
	query.Limit = limit
	facets, ok := s.errorClasses(w, r, &query, q.Get("error_class"), true)
	if !ok {
		return
	}
	if byCost || minCost != nil {
		s.serveCostSearch(w, r, srch, query, byCost, minCost, facets, v, ctl)
		return
	}
	// As the list does: with a view that folds, the store is read until
	// limit rows are kept; next_offset is the next store row to read.
	want := obsdb.LimitOf(query.Limit)
	if v.folds() {
		query.Limit = max(want, fillStorePage)
	}
	out := searchPage{Runs: make([]runRow, 0, want), Sort: string(obsdb.SortStarted), Facets: facets, TotalExact: true}
	if query.Sort != "" {
		out.Sort = string(query.Sort)
	}
	c := s.coster(r.Context())
	from, exhausted := query.Offset, false
	var last pageKey // of the store's rows read
	deadline := s.now().Add(fillBudget)
	for scans := 0; ; scans++ {
		page, err := srch.Search(r.Context(), query)
		if errors.Is(err, obsdb.ErrInvalidSearch) {
			badRequest(w, r, err.Error())
			return
		}
		if err != nil {
			dbError(w, r, "search", "", err)
			return
		}
		out.Total = page.Total
		c.primeTrees(page.Runs)
		rows := make([]runRow, 0, len(page.Runs))
		for _, rec := range page.Runs {
			rows = append(rows, c.row(rec))
		}
		ctl.decorate(rows)
		for _, row := range rows {
			ctl.rows[row.ID] = row
		}
		v.prepare(ctl, c, rows)
		if ctl.unavailable(w, r) {
			return
		}
		read := len(rows)
		for i, row := range rows {
			if kept, ok := v.keep(ctl, c, row); ok {
				out.Runs = append(out.Runs, kept)
			}
			if v.folds() && len(out.Runs) >= want {
				read = i + 1
				break
			}
		}
		if read > 0 {
			last = keyOf(rows[read-1])
		}
		query.Offset += read
		exhausted = len(page.Runs) == 0 || query.Offset >= page.Total
		if !v.folds() || exhausted || len(out.Runs) >= want {
			break
		}
		if scans+1 >= fillScanPages || query.Offset > obsdb.MaxSearchOffset || !s.now().Before(deadline) {
			out.Partial = true
			break
		}
	}
	if next, cut := searchCursor(query.Offset, exhausted); next != nil || cut {
		out.NextOffset, out.Partial = next, out.Partial || cut
	}
	aq, withLedger, err := s.searchAdmitted(ctl, query, v)
	if err != nil {
		dbError(w, r, "search", "", err)
		return
	}
	if withLedger {
		// The runs that left no trace: in start order those between the
		// page's rows, else, as nothing they are sorted by is known, last.
		byStart := out.Sort == string(obsdb.SortStarted)
		read := byStart || exhausted
		if from > 0 {
			before := query
			before.Offset, before.Limit = from-1, 1
			page, err := srch.Search(r.Context(), before)
			if err != nil {
				dbError(w, r, "search", "", err)
				return
			}
			if read = read && len(page.Runs) > 0; read && byStart {
				aq.Before, aq.BeforeID = page.Runs[0].Started, page.Runs[0].ID
			}
		}
		if byStart && !exhausted {
			aq.End = last.at
		}
		if read {
			own := ctl.untraced(c, v, aq, maxUntraced)
			out.Total += own.total
			out.Partial = out.Partial || own.last != nil
			for _, row := range own.rows {
				if aq.End.IsZero() || !ahead(last, keyOf(row), false) {
					out.Runs = append(out.Runs, row)
				}
			}
			if byStart {
				byPlace(out.Runs, false)
			}
		}
	}
	if v.folds() || withLedger {
		out.TotalExact = from == 0 && exhausted && !out.Partial
		if out.TotalExact {
			out.Total = len(out.Runs)
		}
	}
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, out)
}

// maxUntraced is about how many runs without a trace a search page takes
// beside its limit: the offset counts the trace store's rows, so what is
// left out has no page of its own.
const maxUntraced = 500

// searchAdmitted is admittedQuery for a search: what it looks for in a
// trace leaves out the runs without one.
func (s *Server) searchAdmitted(ctl *control, query obsdb.SearchQuery, v view) (sessions.AdmittedQuery, bool, error) {
	aq, ok, err := s.admittedQuery(ctl, query.RunQuery, v)
	aq.Since, aq.Until = query.Since, query.Until
	return aq, ok && query.Text == "" && query.Tool == "" && query.Model == "" && query.Error == "" && query.MinTokens == 0, err
}

// searchCursor is a filled search's next_offset: the next store row to
// read, and only while the search can still be asked for it — past
// MaxSearchOffset there is none, and the page says partial (cut).
func searchCursor(offset int, exhausted bool) (next *int, cut bool) {
	switch {
	case exhausted:
		return nil, false
	case offset > obsdb.MaxSearchOffset:
		return nil, true
	}
	return &offset, false
}

// serveCostSearch is a search with min_cost or sort=cost: the match's
// first costSortCap runs in query's order (started for sort=cost),
// priced, filtered by minCost, ordered by cost when byCost (stable:
// ties keep the newest-first order; unpriced runs last), then paged by
// query's offset and limit.
func (s *Server) serveCostSearch(w http.ResponseWriter, r *http.Request, srch obsdb.Searcher,
	query obsdb.SearchQuery, byCost bool, minCost *float64, facets *searchFacets, v view, ctl *control) {
	offset, limit := query.Offset, obsdb.LimitOf(query.Limit)
	scan := query
	scan.Offset, scan.Limit = 0, 500
	var cands []obsdb.RunRow
	matched := 0
	for len(cands) < costSortCap {
		page, err := srch.Search(r.Context(), scan)
		if errors.Is(err, obsdb.ErrInvalidSearch) {
			badRequest(w, r, err.Error())
			return
		}
		if err != nil {
			dbError(w, r, "search", "", err)
			return
		}
		cands, matched = append(cands, page.Runs...), page.Total
		if len(page.Runs) == 0 || scan.Offset+len(page.Runs) >= page.Total {
			break
		}
		scan.Offset += len(page.Runs)
	}
	capped := matched > costSortCap
	if len(cands) > costSortCap {
		cands = cands[:costSortCap]
	}
	c := s.coster(r.Context())
	c.primeTrees(cands)
	type priced struct {
		rec   obsdb.RunRow
		usd   float64
		known bool
	}
	var hits []priced
	for _, rec := range cands {
		usd, known := c.cost(rec).total()
		if minCost != nil && (!known || round6(usd) < *minCost) {
			continue
		}
		hits = append(hits, priced{rec, usd, known})
	}
	if byCost {
		slices.SortStableFunc(hits, func(a, b priced) int {
			switch {
			case a.known != b.known:
				if a.known {
					return -1
				}
				return 1
			case !a.known: // both unpriced: newest first, as read
				return 0
			case a.usd > b.usd:
				return -1
			case a.usd < b.usd:
				return 1
			}
			return 0
		})
	}
	out := searchPage{Total: len(hits), Runs: []runRow{}, Sort: string(obsdb.SortStarted), Facets: facets}
	switch {
	case byCost:
		out.Sort = sortCost
	case query.Sort != "":
		out.Sort = string(query.Sort)
	}
	if capped {
		n := costSortCap
		out.CostSortCap = &n
	}
	next := offset
	for next < len(hits) && len(out.Runs) < limit && ctl.err == nil {
		// A page's worth of rows at a time: decorated and their chains
		// read together.
		end := min(next+max(limit-len(out.Runs), 1), len(hits))
		rows := make([]runRow, 0, end-next)
		for _, h := range hits[next:end] {
			rows = append(rows, c.row(h.rec))
		}
		ctl.decorate(rows)
		v.prepare(ctl, c, rows)
		for _, row := range rows {
			next++
			if kept, ok := v.keep(ctl, c, row); ok {
				out.Runs = append(out.Runs, kept)
				if len(out.Runs) >= limit {
					break
				}
			}
		}
	}
	if next < len(hits) {
		out.NextOffset = &next
	}
	aq, withLedger, err := s.searchAdmitted(ctl, query, v)
	if err != nil {
		dbError(w, r, "search", "", err)
		return
	}
	withLedger = withLedger && minCost == nil
	if withLedger && next == len(hits) && (offset == 0 || offset < len(hits)) { // last, as every run of an unknown cost
		own := ctl.untraced(c, v, aq, maxUntraced)
		out.Runs, out.Total, out.Partial = append(out.Runs, own.rows...), out.Total+own.total, own.last != nil
	}
	if ctl.unavailable(w, r) {
		return
	}
	folds := v.folds() || withLedger
	out.TotalExact = !folds || (offset == 0 && next >= len(hits) && !out.Partial)
	if folds && out.TotalExact {
		out.Total = len(out.Runs)
	}
	writeJSON(w, r, http.StatusOK, out)
}
