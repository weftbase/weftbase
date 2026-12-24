package v1

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// GET /v1/stats: numbers across
// runs — runs, failures, tokens, cost, latency, TTFT, retries, denials —
// grouped by agent, model, tool, error type or step, with a series
// over the window for sparklines. Read through the database's
// obsdb.Aggregator (SQLite's span_stats rollup written at ingest,
// ClickHouse's native GROUP BY); capability "stats", present when the
// database aggregates — which also turns on /v1/runs?q= (search)'s error_class
// facet and the error_class filter on /v1/runs?q= (search) and /v1/runs.
//
// The parameters:
//
//	by          agent | model | tool | error_type | step (required)
//	since       the window's start: RFC 3339, or a duration back from
//	            until (90m, 24h, 7d); default 24h
//	until       the window's end, RFC 3339; default now
//	agent       the agent's name, exact
//	tag.<k>=<v> metadata matches, /v1/runs' meaning
//	public_id   /v1/runs' meaning
//	parent      "" the top-level runs | "*" every run, subagent
//	            children included (each counted under its own agent) |
//	            a run id its children. The default depends on by:
//	            agent and error_type group runs, and count the
//	            top-level ones (a child run is its parent's work, as
//	            /v1/runs lists them); model, tool and step group calls,
//	            and count every run's (parent=*): a group's runs_query
//	            then says all=1
//	status      /v1/runs' status words (default: any); an unknown
//	            value is 400, as since, until and by are
//
// since and until must lie in 1678..2262 (Unix nanoseconds), else 400.
//
// Two keys to read with care: by=model keys on the model name alone
// (gen_ai.request.model), so two providers' models of one name are one
// group — its cost still priced per provider/model part; by=step keys a
// call on its own run's step index, and a replay numbers its steps from
// 0 at its from_step (not the source's ordinal the diff aligns on), so
// a replay from step 3 counts under step 0.
//
// A run is in the window when it started in [since, until); its spans
// count with it, in its bucket; a turn likewise. The series has
// statsBuckets buckets of bucket_ms each (the window cut in 24 equal
// parts: an hour over a day, seven over a week). What each number counts
// per by is obsdb.StatsGroup's table; on the wire:
//
//	runs, failed,       the group's runs — a session's step is one — those
//	cancelled           that failed and, apart, those canceled
//	failure_rate        failed / runs for agent and error_type,
//	                    failed_calls / (calls - unknown_calls) for model,
//	                    tool and step; null with nothing to divide
//	turns               by=agent: the sessions' turns by status, their
//	                    failure_rate and their own duration_ms (without
//	                    the time a person had them); null when a filter
//	                    only a run can pass is set (parent, status)
//	calls, failed_calls model calls (tool calls for by=tool)
//	unknown_calls       by=tool: calls that were cut off or lost their
//	                    answer (obsdb.UnknownOutcomes); in calls, not in
//	                    failed_calls
//	summaries           the compactions a model summarized, which are no
//	                    calls; their tokens and cost are in the group's
//	input_tokens,
//	output_tokens       the model calls' own usage (never a run's
//	                    rolled-up total: a subagent's tokens are its own)
//	cost_usd …          the pricing block (pricing.go), each model's
//	                    usage priced at its model at read time; unknown
//	                    — never $0 — when a model with usage has no
//	                    price; null for by=tool (no model usage)
//	duration_ms         {p50, p95, n}: how long the finished runs worked
//	                    for agent and error_type (outcomes' own: a chain is
//	                    one run, its waits left out), call durations
//	                    otherwise; null when n=0
//	ttft_ms             {p50, p95, n} over the model calls' weft.ttft_ms;
//	                    null when none
//	retry_rate          retried / calls (model calls that took more
//	                    than one attempt); null for by=tool or no calls
//	denials             refused tool calls: problems.denied's rule, and a
//	                    session's denied approvals
//	series[]            {runs, failed, cancelled, calls, failed_calls,
//	                    input_tokens, output_tokens} per bucket, oldest first
//	delegated           by=agent alone: {runs, input_tokens,
//	                    output_tokens, cost block} — the model calls of the
//	                    runs below the agent's runs in their Subagent
//	                    trees whose agent is another (what its subagents
//	                    spent for it; never in its own figures above;
//	                    a call can be in several groups' delegated, so
//	                    never sum delegated across groups)
//	runs_query          agent and error_type groups with a key: the
//	                    /v1/runs?q= (search) query string (all=1, the window as
//	                    since/until, every filter read) whose total is
//	                    the group's runs — what a card links to
//
// Percentiles are nearest-rank and exact on both backends. Content-off
// safe: every number is a span attribute or a run column — no prompt,
// answer or tool argument is read. Groups past obsdb.MaxStatsGroups are
// cut, the body says how many (groups_cut).

// statsBuckets is the series' bucket count (obsdb.StatsBuckets).
const statsBuckets = obsdb.StatsBuckets

// statsDefaultWindow is since's default.
const statsDefaultWindow = 24 * time.Hour

type statsBody struct {
	By       string    `json:"by"`
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until"`
	Buckets  int       `json:"buckets"`
	BucketMS int64     `json:"bucket_ms"`
	// BucketStarts is each bucket's start, in series order: bucket i
	// covers [bucket_starts[i], bucket_starts[i] + bucket_ms).
	BucketStarts []time.Time  `json:"bucket_starts"`
	Groups       []statsGroup `json:"groups"`
	// OutcomesCapped: the outcomes (by=agent) were read from the
	// window's newest statsTotalRows runs only.
	OutcomesCapped bool `json:"outcomes_capped,omitempty"`
	// TurnsCapped: the window holds more sessions than one answer reads;
	// turns, summaries and denied approvals are the newest sessions'.
	TurnsCapped bool `json:"turns_capped,omitempty"`
	GroupsCut   int  `json:"groups_cut,omitempty"`
}

type statsGroup struct {
	Key          string      `json:"key"`
	Runs         int64       `json:"runs"`
	Failed       int64       `json:"failed"`
	Cancelled    int64       `json:"cancelled"`
	FailureRate  *float64    `json:"failure_rate"`
	Turns        *statsTurns `json:"turns"`
	Calls        int64       `json:"calls"`
	FailedCalls  int64       `json:"failed_calls"`
	UnknownCalls int64       `json:"unknown_calls,omitempty"`
	Summaries    int64       `json:"summaries,omitempty"`
	InputTokens  int64       `json:"input_tokens"`
	OutputTokens int64       `json:"output_tokens"`
	costFields
	DurationMS *statsPercentiles `json:"duration_ms"`
	TTFTMS     *statsPercentiles `json:"ttft_ms"`
	Retried    int64             `json:"retried"`
	RetryRate  *float64          `json:"retry_rate"`
	Denials    int64             `json:"denials"`
	Series     []statsBucket     `json:"series"`
	// Outcomes and OutcomeSeries are by=agent's (absent with a status
	// filter): the group's runs and turns by status, the runs' as the
	// ledger has them, with the tokens and the cost of its own calls;
	// over the window, and per bucket (series order). A parked run and
	// its resume are one run.
	Outcomes      *statsTotalBucket  `json:"outcomes,omitempty"`
	OutcomeSeries []statsTotalBucket `json:"outcome_series,omitempty"`
	// Delegated is by=agent's: what the agent's subagents spent for it
	// (obsdb.StatsGroup.Delegated), beside its own figures above.
	Delegated *statsDelegated `json:"delegated,omitempty"`
	// RunsQuery is the /v1/runs?q= (search) query string whose total is this
	// group's runs (agent and error_type groups with a key; absent
	// otherwise — no runs filter reproduces a model's, tool's or step's).
	RunsQuery string `json:"runs_query,omitempty"`
}

// statsDelegated is an agent group's subagent bill: the descendant
// runs that made a model call, their calls' tokens and the cost block.
type statsDelegated struct {
	Runs         int64 `json:"runs"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	costFields
}

type statsPercentiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	N   int64   `json:"n"`
}

// statsTurns is the turns that began, by how they stand
// (obsdb.TurnStatus).
type statsTurns struct {
	Count       int64 `json:"count"`
	Queued      int64 `json:"queued"`
	Running     int64 `json:"running"`
	Waiting     int64 `json:"waiting"`
	Succeeded   int64 `json:"succeeded"`
	Failed      int64 `json:"failed"`
	Cancelled   int64 `json:"cancelled"`
	Interrupted int64 `json:"interrupted"`
	Ended       int64 `json:"ended"`
	Unknown     int64 `json:"unknown"`
	Dropped     int64 `json:"dropped"`
	// FailureRate is failed / (succeeded + failed).
	FailureRate *float64 `json:"failure_rate"`
	// DurationMS is the finished turns' own time: start to end without
	// what they waited for a person.
	DurationMS *statsPercentiles `json:"duration_ms"`
}

func turnsOf(c obsdb.TurnCounts, took obsdb.Percentiles) *statsTurns {
	return &statsTurns{Count: c.Turns, Queued: c.Queued, Running: c.Running, Waiting: c.Waiting, Succeeded: c.Succeeded, Failed: c.Failed,
		Cancelled: c.Cancelled, Interrupted: c.Interrupted, Ended: c.Ended, Unknown: c.Unknown, Dropped: c.Dropped,
		FailureRate: ratio(c.Failed, c.Succeeded+c.Failed), DurationMS: percentilesOf(took)}
}

type statsBucket struct {
	Runs         int64 `json:"runs"`
	Failed       int64 `json:"failed"`
	Cancelled    int64 `json:"cancelled"`
	Calls        int64 `json:"calls"`
	FailedCalls  int64 `json:"failed_calls"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// windowSince reads since: RFC 3339, or a duration back from until —
// Go's (90m, 24h) or whole days (7d).
func windowSince(v string, until time.Time) (time.Time, error) {
	if v == "" {
		return until.Add(-statsDefaultWindow), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if days, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 && n <= 100_000 { // a Duration holds ~292 years
			return until.Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	} else if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return until.Add(-d), nil
	}
	return time.Time{}, errors.New("since must be RFC 3339 or a positive duration (90m, 24h, 7d)")
}

// timed gives a route that reads statistics statsLimit, its wait for a
// place among the two that may read at once included. The place is free
// again once the answer begins: a client slow to take it holds up nobody.
func (s *Server) timed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), s.statsLimit)
		defer cancel()
		r = r.WithContext(ctx)
		select {
		case s.statsReads <- struct{}{}:
			free := sync.OnceFunc(func() { <-s.statsReads })
			defer free()
			h(answering{w, free}, r)
		case <-ctx.Done():
			outOfTime(w, r) // or the client left: nobody reads an answer
		}
	}
}

// answering calls begun before the answer's first write.
type answering struct {
	http.ResponseWriter
	begun func()
}

func (a answering) WriteHeader(status int) {
	a.begun()
	a.ResponseWriter.WriteHeader(status)
}

func (a answering) Write(b []byte) (int, error) {
	a.begun()
	return a.ResponseWriter.Write(b)
}

func (a answering) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// outOfTime answers for a timed route whose time is up; false for any
// other.
func outOfTime(w http.ResponseWriter, r *http.Request) bool {
	if !errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		return false
	}
	narrow := "ask for a later since"
	if r.URL.Path == "/v1/stats" {
		narrow += ", an earlier until or one agent"
	}
	writeError(w, r, http.StatusServiceUnavailable, "stats_too_slow", "the statistics took too long and were stopped, so that other reads do not wait for them: "+narrow)
	return true
}

func (s *Server) serveStats(w http.ResponseWriter, r *http.Request) {
	agg, ok := s.db.(obsdb.Aggregator)
	if !ok { // the group registers only when it is; kept for a swapped DB
		writeError(w, r, http.StatusNotImplemented, "not_implemented", offStats)
		return
	}
	q := r.URL.Query()
	buckets := statsBuckets
	if v := q.Get("buckets"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > obsdb.MaxStatsBuckets {
			badRequest(w, r, "buckets is 1 to "+strconv.Itoa(obsdb.MaxStatsBuckets))
			return
		}
		buckets = n
	}
	if q.Get("by") == "total" {
		s.serveStatsTotal(w, r, buckets)
		return
	}
	query := obsdb.StatsQuery{
		RunQuery: obsdb.RunQuery{Agent: q.Get("agent"), PublicID: q.Get("public_id"), ParentRunID: "*", Meta: tagParams(q)},
		By:       obsdb.StatsBy(q.Get("by")),
		Buckets:  buckets,
	}
	// Runs are counted top-level by default where the groups are runs
	// (agent, error_type): a subagent's child run is its parent's work.
	// Where they are calls (model, tool, step) every run's calls count.
	// parent=* (every run), parent=<id> or parent= (top-level) says
	// otherwise.
	if query.By.RunLevel() {
		query.ParentRunID = ""
	}
	if _, set := q["parent"]; set {
		query.ParentRunID = parentParam(q)
	}
	// /v1/runs' other filters, its words and its defaults — any status.
	word, ok := statusParam(w, r, q)
	if !ok {
		return
	}
	if word == statusQueued {
		badRequest(w, r, "a queued run has no statistics yet: status is "+strings.Join(runStatuses[1:], ", "))
		return
	}
	query.Status = traceStatus(word)
	query.Until = time.Now().UTC()
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, r, "until must be RFC 3339: "+err.Error())
			return
		}
		query.Until = t
	}
	since, err := windowSince(q.Get("since"), query.Until)
	if err != nil {
		badRequest(w, r, err.Error())
		return
	}
	query.Since = since
	page, err := agg.Stats(r.Context(), query)
	if errors.Is(err, obsdb.ErrInvalidStats) {
		badRequest(w, r, err.Error())
		return
	}
	if err != nil {
		dbError(w, r, "stats", "", err)
		return
	}
	out := statsBody{By: string(page.By), Since: page.Since, Until: page.Until, Buckets: page.Buckets,
		BucketMS: page.Bucket.Milliseconds(), BucketStarts: bucketStarts(page.Since, page.Bucket, page.Buckets),
		Groups: make([]statsGroup, 0, len(page.Groups)), GroupsCut: page.GroupsCut, TurnsCapped: page.TurnsCapped}
	// The runs, for the group and each bucket, are counted as the list
	// shows them.
	var pass outcomePass
	runs := map[string]*outcomeSeries{}
	if query.By.RunLevel() {
		ctl := s.control(r)
		pass, err = s.outcomes(r.Context(), ctl, query.RunQuery, word, page.Since, page.Until, page.Buckets)
		if ctl.unavailable(w, r) {
			return
		}
		if err != nil {
			dbError(w, r, "stats", "", err)
			return
		}
		out.OutcomesCapped = pass.capped
		if runs = pass.byAgent; page.By == obsdb.StatsByErrorType {
			runs = pass.byError
			page.Groups = slices.DeleteFunc(page.Groups, func(g obsdb.StatsGroup) bool { return runs[g.Key] == nil })
		}
	}
	// A group none of whose runs left a trace is one all the same.
	for _, name := range slices.Sorted(maps.Keys(runs)) {
		if page.GroupsCut == 0 && !slices.ContainsFunc(page.Groups, func(g obsdb.StatsGroup) bool { return g.Key == name }) {
			page.Groups = append(page.Groups, obsdb.StatsGroup{Key: name, Series: make([]obsdb.StatsBucket, page.Buckets)})
		}
	}
	for _, g := range page.Groups {
		if page.By == obsdb.StatsByErrorType {
			failedAs(&g, runs[g.Key])
		}
		if page.By == obsdb.StatsByAgent {
			tell(&g, runs[g.Key])
		}
		sg := s.statsGroupOf(page.By, g)
		sg.RunsQuery = runsQueryOf(q, query, page.By, g.Key)
		if page.By == obsdb.StatsByAgent && query.CountsTurns() {
			sg.Turns = turnsOf(g.Turns, g.TurnTime)
		}
		if o := runs[g.Key]; o != nil {
			sg.DurationMS = o.total.DurationMS
			if page.By == obsdb.StatsByAgent {
				s.spend(o, g, query)
				sg.Outcomes = &o.total
				sg.OutcomeSeries = o.series
			}
		}
		out.Groups = append(out.Groups, sg)
	}
	if page.By == obsdb.StatsByErrorType {
		slices.SortStableFunc(out.Groups, func(a, b statsGroup) int { return cmp.Compare(b.Runs, a.Runs) })
	}
	writeJSON(w, r, http.StatusOK, out)
}

// failedAs gives a kind of error the runs that count as failed with it. Of
// those whose own trace does not say so the usage is not known.
func failedAs(g *obsdb.StatsGroup, o *outcomeSeries) {
	g.Unknown.Unreported += max(o.total.Runs-g.Runs, 0)
	g.Runs, g.Failed = o.total.Runs, o.total.Failed
	for i := range g.Series {
		g.Series[i].Runs, g.Series[i].Failed = o.series[i].Runs, o.series[i].Failed
	}
}

// tell adds to a group the runs the trace store knows nothing of, whose
// usage is then not known.
func tell(g *obsdb.StatsGroup, o *outcomeSeries) {
	if o == nil {
		return
	}
	add := func(u *obsdb.UnknownRuns, more obsdb.UnknownRuns) {
		u.Open, u.Unreported = u.Open+more.Open, u.Unreported+more.Unreported
	}
	add(&g.Unknown, o.total.untold)
	g.Series = append(g.Series, make([]obsdb.StatsBucket, max(len(o.series)-len(g.Series), 0))...)
	for i := range o.series {
		add(&g.Series[i].Unknown, o.series[i].untold)
	}
}

// callsFailed is the part of a group's calls that failed, of those whose
// outcome is known.
func callsFailed(g obsdb.StatsGroup) *float64 { return ratio(g.FailedCalls, g.Calls-g.UnknownCalls) }

// ratio is n / d, null when d is 0, rounded to 6 decimals.
func ratio(n, d int64) *float64 {
	if d == 0 {
		return nil
	}
	v := round6(float64(n) / float64(d))
	return &v
}

func percentilesOf(p obsdb.Percentiles) *statsPercentiles {
	if p.N == 0 {
		return nil
	}
	return &statsPercentiles{P50: round6(p.P50), P95: round6(p.P95), N: p.N}
}

func (s *Server) statsGroupOf(by obsdb.StatsBy, g obsdb.StatsGroup) statsGroup {
	out := statsGroup{Key: g.Key, Runs: g.Runs, Failed: g.Failed, Cancelled: g.Cancelled, Calls: g.Calls, FailedCalls: g.FailedCalls, UnknownCalls: g.UnknownCalls, Summaries: g.Summaries,
		InputTokens: g.Usage.InputTokens, OutputTokens: g.Usage.OutputTokens,
		costFields: s.statsCost(by, g).fields(),
		DurationMS: percentilesOf(g.Duration), TTFTMS: percentilesOf(g.TTFT),
		Retried: g.Retried, Denials: g.Denials, Series: make([]statsBucket, len(g.Series))}
	if !by.RunLevel() {
		out.FailureRate = callsFailed(g)
	}
	if by != obsdb.StatsByTool {
		out.RetryRate = ratio(g.Retried, g.Calls)
	}
	if by == obsdb.StatsByAgent {
		d := &statsDelegated{Runs: g.DelegatedRuns, InputTokens: g.Delegated.InputTokens, OutputTokens: g.Delegated.OutputTokens}
		if g.DelegatedRuns == 0 && g.DelegatedUnknown == (obsdb.UnknownRuns{}) {
			d.costFields = cost{known: true, cache: cacheExact}.fields() // nothing delegated: an exact $0
		} else {
			d.costFields = s.priceModels(g.DelegatedModels, g.Delegated, g.DelegatedUnknown).fields()
		}
		out.Delegated = d
	}
	for i, b := range g.Series {
		out.Series[i] = statsBucket{Runs: b.Runs, Failed: b.Failed, Cancelled: b.Cancelled, Calls: b.Calls, FailedCalls: b.FailedCalls,
			InputTokens: b.Usage.InputTokens, OutputTokens: b.Usage.OutputTokens}
	}
	return out
}

// statsCost prices a group's model usage, each provider/model part at
// its own row (PricingTable.price): known when every part with usage
// is priced and every run's usage is known, else unpriced naming the
// models, or unknown saying why — never $0 for either. A part with no
// usage costs nothing whatever its price. A tool group has no model
// usage: unknown, saying so.
func (s *Server) statsCost(by obsdb.StatsBy, g obsdb.StatsGroup) cost {
	if by == obsdb.StatsByTool {
		return cost{badge: costUnknown, reason: "tool calls carry no model usage to price", cache: cacheExact}
	}
	return s.priceModels(g.Models, g.Usage, g.Unknown)
}

// priceModels prices usage split by model, each part at its own row:
// statsCost's rule, for a group's own calls and its delegated ones.
func (s *Server) priceModels(models []obsdb.ModelUsage, usage core.Usage, unknown obsdb.UnknownRuns) cost {
	out := cost{known: true, cache: cacheOf(usage)}
	var unpriced, parts, scriptedParts, scriptedIdle, otherIdle int
	for _, m := range models {
		if m.Usage == (core.Usage{}) {
			// A scripted model reports no usage by design: its part is an
			// exact $0, not "no usage recorded". Any other model's idle
			// part (its calls failed before usage arrived) is not scripted:
			// it keeps the group off the scripted label.
			if price(s.pricing, m.Provider, m.Model, m.Usage).badge == costScripted {
				scriptedIdle++
			} else {
				otherIdle++
			}
			continue
		}
		parts++
		c := price(s.pricing, m.Provider, m.Model, m.Usage)
		if c.badge == costScripted {
			scriptedParts++
		}
		if !c.known {
			unpriced++
			name := m.Provider + "/" + m.Model
			if m.Provider == "" && m.Model == "" {
				name = "(no model)"
			}
			out.models = addModels(out.models, name)
			continue
		}
		out.usd += c.usd
	}
	missing := int(unknown.Open + unknown.Unreported)
	out.floor, out.priced, out.runs = out.usd, parts-unpriced, parts+missing
	switch {
	case missing > 0:
		out.known, out.usd, out.badge = false, 0, costUnknown
		out.reason = fmt.Sprintf("the usage of %d runs is not known", missing)
		if missing == 1 {
			out.reason = "the usage of 1 run is not known"
		}
		if unknown.Open > 0 {
			out.reason += " yet (" + runningUsage + ")"
		} else {
			out.reason += " (" + unreported + ")"
		}
		if unpriced > 0 {
			out.reason += "; no price for " + strings.Join(capModels(out.models), ", ")
		}
	case parts == 0 && scriptedIdle > 0 && otherIdle == 0:
		// Every call was scripted (zero usage by design): an exact $0,
		// as each of its runs reads.
		return cost{known: true, badge: costScripted, reason: scriptedReason, cache: cacheExact}
	case parts == 0:
		// No call reported usage (none ran, or every one failed before
		// its usage arrived): nothing to price, not a $0.
		return cost{badge: costUnknown, reason: "no model usage recorded", cache: cacheExact}
	case unpriced > 0:
		out.known, out.usd, out.badge = false, 0, costUnpriced
		out.reason = fmt.Sprintf("%d of %d models unpriced: no price for %s", unpriced, parts, strings.Join(capModels(out.models), ", "))
	case parts > 0 && scriptedParts == parts && otherIdle == 0:
		// Every model is scripted: the exact $0 says so (pricing.go).
		out.badge, out.reason, out.cache = costScripted, scriptedReason, cacheExact
	}
	return out
}

// runsQueryOf is a run-level group's /v1/runs?q= (search) query string — its
// key and every filter the stats query read, the window as since/until
// on the start — whose total is the group's runs; "" for a group no
// runs filter reproduces (model, tool, step; an unnamed agent, a
// failure with no error type).
func runsQueryOf(params url.Values, q obsdb.StatsQuery, by obsdb.StatsBy, key string) string {
	v := url.Values{}
	switch {
	case key == "":
		return ""
	case by == obsdb.StatsByAgent:
		v.Set("agent", key)
	case by == obsdb.StatsByErrorType:
		if q.Agent != "" {
			v.Set("agent", q.Agent)
		}
		v.Set("error_type", key)
		v.Set("status", string(obsdb.StatusFailed))
	default:
		return ""
	}
	switch q.ParentRunID {
	case "*":
		v.Set("all", "1")
	case "":
	default:
		v.Set("parent", q.ParentRunID)
	}
	for k, val := range q.Meta {
		v.Set("tag."+k, val)
	}
	if p := params.Get("public_id"); p != "" {
		v.Set("public_id", p)
	}
	if q.Status != "" && by != obsdb.StatsByErrorType {
		v.Set("status", params.Get("status"))
	}
	v.Set("since", q.Since.UTC().Format(time.RFC3339Nano))
	v.Set("until", q.Until.UTC().Format(time.RFC3339Nano))
	return v.Encode()
}

func bucketStarts(since time.Time, width time.Duration, n int) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		out[i] = since.Add(time.Duration(i) * width)
	}
	return out
}

// statsTotal is GET /v1/stats?by=total: the window as one series, no
// grouping — what a runs-over-time chart and the overview's tiles read.
//
// The runs are counted from their rows (newest first, at most
// statsTotalRows of them: Capped says the window held more and the
// oldest buckets are short), each in the bucket it started in, under its
// status — the ledger's word where it holds the run, as the
// runs list shows it — and a run of the ledger that left no trace is
// counted too (at its admission). Top-level runs only unless parent says
// otherwise, and a parked run with its resumes is one run, counted at the
// last that left a trace (at the first where none did).
//
// The turns, the tokens and the cost are the store's (obsdb.StatsByTotal):
// each model call of every run, subagents' included, and each summary,
// once, at its own model.
type statsTotal struct {
	By           string             `json:"by"`
	Since        time.Time          `json:"since"`
	Until        time.Time          `json:"until"`
	Buckets      int                `json:"buckets"`
	BucketMS     int64              `json:"bucket_ms"`
	BucketStarts []time.Time        `json:"bucket_starts"`
	Total        statsTotalBucket   `json:"total"`
	Series       []statsTotalBucket `json:"series"`
	Capped       bool               `json:"capped,omitempty"`
	TurnsCapped  bool               `json:"turns_capped,omitempty"`
}

type statsTotalBucket struct {
	// T is the bucket's start (the window's on total).
	T           time.Time `json:"t"`
	Runs        int64     `json:"runs"`
	Succeeded   int64     `json:"succeeded"`
	Failed      int64     `json:"failed"`
	Cancelled   int64     `json:"cancelled"`
	Waiting     int64     `json:"waiting"`
	Queued      int64     `json:"queued"`
	Running     int64     `json:"running"`
	Interrupted int64     `json:"interrupted"`
	// FailureRate is failed / (succeeded + failed): of the runs that
	// ended on their own. A cancelled run is neither.
	FailureRate  *float64 `json:"failure_rate"`
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	// ApprovalsExpired and ApprovalsDenied count the approvals that
	// lapsed with nobody deciding, and that a person refused, by when
	// that happened: by=total's alone, absent elsewhere.
	ApprovalsExpired *int64 `json:"approvals_expired,omitempty"`
	ApprovalsDenied  *int64 `json:"approvals_denied,omitempty"`
	// What the tokens come to.
	costFields
	// Turns are the turns that began; null when a filter only a run can
	// pass is set (parent).
	Turns *statsTurns `json:"turns"`
	// DurationMS is how long the bucket's finished runs worked: a chain
	// is one, without what it waited for a person. Null when none
	// finished.
	DurationMS *statsPercentiles `json:"duration_ms"`

	durations []float64
	untold    obsdb.UnknownRuns // the runs without a trace that a worker had
}

// add counts r under the status of its chain's end.
func (b *statsTotalBucket) add(r, end runRow) {
	b.Runs++
	switch end.Status {
	case statusQueued:
		b.Queued++
	case statusSucceeded:
		b.Succeeded++
	case statusFailed:
		b.Failed++
	case statusCancelled:
		b.Cancelled++
	case statusWaiting:
		b.Waiting++
	case statusRunning:
		b.Running++
	case statusInterrupted:
		b.Interrupted++
	}
	if r.Finished != nil && r.ResumedBy == "" && r.Status != statusWaiting && !r.LedgerOnly {
		ended := *r.Finished
		if r.endedParked != nil && r.parkedAt.Before(ended) {
			ended = *r.parkedAt // the rest of it was a wait
		}
		b.durations = append(b.durations, float64((ended.Sub(r.Started)+r.workedBefore).Microseconds())/1000)
	}
}

func (b *statsTotalBucket) finish() {
	b.FailureRate = ratio(b.Failed, b.Succeeded+b.Failed)
	b.DurationMS = percentilesOf(obsdb.PercentilesOf(b.durations))
}

// spend sets what the store counted of a group beside its runs: the
// tokens, their cost and the turns, over the window and by bucket.
func (s *Server) spend(o *outcomeSeries, g obsdb.StatsGroup, q obsdb.StatsQuery) {
	set := func(b *statsTotalBucket, models []obsdb.ModelUsage, u core.Usage, unknown obsdb.UnknownRuns, turns obsdb.TurnCounts, took obsdb.Percentiles) {
		b.InputTokens, b.OutputTokens = u.InputTokens, u.OutputTokens
		if b.costFields = (cost{known: true, cache: cacheExact}).fields(); len(models) > 0 || unknown != (obsdb.UnknownRuns{}) { // no call: an exact $0
			b.costFields = s.priceModels(models, u, unknown).fields()
		}
		if q.CountsTurns() {
			b.Turns = turnsOf(turns, took)
		}
	}
	set(&o.total, g.Models, g.Usage, g.Unknown, g.Turns, g.TurnTime)
	for i := range o.series {
		b := obsdb.StatsBucket{}
		if i < len(g.Series) {
			b = g.Series[i]
		}
		set(&o.series[i], b.Models, b.Usage, b.Unknown, b.Turns, b.TurnTime)
	}
}

// statsTotalRows bounds the runs one by=total answer counts: past it the
// answer says capped (its oldest buckets short).
const statsTotalRows = 200_000

func (s *Server) serveStatsTotal(w http.ResponseWriter, r *http.Request, buckets int) {
	q := r.URL.Query()
	until := s.now().UTC()
	if v := q.Get("until"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, r, "until must be RFC 3339: "+err.Error())
			return
		}
		until = t
	}
	since, err := windowSince(q.Get("since"), until)
	if err != nil || !since.Before(until) {
		badRequest(w, r, "since must be RFC 3339 or a positive duration (90m, 24h, 7d), before until")
		return
	}
	width := until.Sub(since) / time.Duration(buckets)
	if width <= 0 {
		badRequest(w, r, "the window is too short for that many buckets")
		return
	}
	if q.Get("status") != "" {
		badRequest(w, r, "by=total counts the runs of every status, each under its own: it takes no status")
		return
	}
	query := obsdb.RunQuery{Agent: q.Get("agent"), PublicID: q.Get("public_id"), Meta: tagParams(q)}
	if _, set := q["parent"]; set {
		query.ParentRunID = parentParam(q)
	}
	ctl := s.control(r)
	pass, err := s.outcomes(r.Context(), ctl, query, "", since, until, buckets)
	if ctl.unavailable(w, r) {
		return
	}
	if err != nil {
		dbError(w, r, "stats", "", err)
		return
	}
	// Every run's calls, each once: a subagent's is on no top-level run.
	calls := obsdb.StatsQuery{RunQuery: query, By: obsdb.StatsByTotal, Since: since, Until: until, Buckets: buckets}
	if calls.ParentRunID == "" {
		calls.ParentRunID = "*"
	}
	page, err := s.db.(obsdb.Aggregator).Stats(r.Context(), calls)
	if errors.Is(err, obsdb.ErrInvalidStats) {
		badRequest(w, r, err.Error())
		return
	}
	if err != nil {
		dbError(w, r, "stats", "", err)
		return
	}
	var all obsdb.StatsGroup // none: nothing in the window
	if len(page.Groups) > 0 {
		all = page.Groups[0]
	}
	tell(&all, &pass.total)
	s.spend(&pass.total, all, calls)
	out := statsTotal{By: "total", Since: since, Until: until, Buckets: buckets, BucketMS: width.Milliseconds(),
		BucketStarts: bucketStarts(since, width, buckets), Total: pass.total.total, Series: pass.total.series, Capped: pass.capped, TurnsCapped: page.TurnsCapped}
	// The approvals that lapsed or were refused in the window (by when
	// they were decided): the sessions' from their records, a parked run's
	// from the ledger: a run whose call was never
	// made can still end succeeded, and this is where that shows.
	out.Total.ApprovalsDenied, out.Total.ApprovalsExpired = &all.ApprovalsDenied, &all.ApprovalsExpired
	for i := range out.Series {
		var b obsdb.StatsBucket
		if i < len(all.Series) {
			b = all.Series[i]
		}
		out.Series[i].ApprovalsDenied, out.Series[i].ApprovalsExpired = &b.ApprovalsDenied, &b.ApprovalsExpired
	}
	if s.ledger != nil {
		if _, sc, _ := authz.From(r.Context()); !sc.IsZero() {
			from, err := s.keptSince(r.Context())
			if err != nil {
				dbError(w, r, "stats", "", err)
				return
			}
			if from.Before(since) {
				from = since
			}
			ds, err := s.ledger.ApprovalDecisions(r.Context(), sc, from, until, q.Get("agent"))
			if err != nil {
				writeError(w, r, http.StatusServiceUnavailable, "unavailable", "the control store could not be read: "+err.Error())
				return
			}
			for _, d := range ds {
				i := min(int(d.At.Sub(since)/width), buckets-1)
				for _, b := range []*statsTotalBucket{&out.Total, &out.Series[i]} {
					switch d.Status {
					case sessions.ApprovalExpired:
						*b.ApprovalsExpired++
					case sessions.ApprovalDenied:
						*b.ApprovalsDenied++
					}
				}
			}
		}
	}
	writeJSON(w, r, http.StatusOK, out)
}

// outcomeSeries is one key's runs by outcome: over the window, and per
// bucket.
type outcomeSeries struct {
	total  statsTotalBucket
	series []statsTotalBucket
}

type outcomePass struct {
	total   outcomeSeries
	byAgent map[string]*outcomeSeries
	byError map[string]*outcomeSeries // the failed ones by their kind
	capped  bool
}

// outcomes reads the window's run rows that query keeps (newest first,
// at most statsTotalRows) and counts those of the status word ("" all) as
// the list shows them.
func (s *Server) outcomes(ctx context.Context, ctl *control, query obsdb.RunQuery, word string, since, until time.Time, buckets int) (outcomePass, error) {
	query.Status = "" // the ledger's word wins
	width := until.Sub(since) / time.Duration(buckets)
	starts := bucketStarts(since, width, buckets)
	fresh := func() *outcomeSeries {
		o := &outcomeSeries{total: statsTotalBucket{T: since}, series: make([]statsTotalBucket, buckets)}
		for i := range o.series {
			o.series[i] = statsTotalBucket{T: starts[i]}
		}
		return o
	}
	pass := outcomePass{total: *fresh(), byAgent: map[string]*outcomeSeries{}, byError: map[string]*outcomeSeries{}}
	recs, err := s.db.Outcomes(ctx, query, since, until, statsTotalRows+1)
	if err != nil {
		return pass, err
	}
	if pass.capped = len(recs) > statsTotalRows; pass.capped {
		recs = recs[:statsTotalRows]
	}
	cost := s.coster(ctx)
	count := func(r runRow) {
		end, here := ctl.endOf(cost, r)
		if !here && !end.untold || word != "" && (!here || end.Status != word) {
			return
		}
		i := min(int(r.Started.Sub(since)/width), buckets-1)
		add := func(o *outcomeSeries) {
			for _, b := range []*statsTotalBucket{&o.series[i], &o.total} {
				if here {
					b.add(r, end)
				}
				if end.untold && end.Status == statusRunning {
					b.untold.Open++
				} else if end.untold {
					b.untold.Unreported++
				}
			}
		}
		of := func(by map[string]*outcomeSeries, key string) *outcomeSeries {
			if by[key] == nil {
				by[key] = fresh()
			}
			return by[key]
		}
		add(&pass.total)
		add(of(pass.byAgent, r.Agent))
		if here && end.Status == statusFailed {
			add(of(pass.byError, end.ErrorType))
		}
	}
	traced := make(map[string]bool, len(recs))
	for page := range slices.Chunk(recs, 500) {
		rows := make([]runRow, len(page))
		for i, rec := range page {
			rows[i], traced[rec.ID] = row(rec), true
		}
		ctl.decorate(rows)
		var next []string
		for _, r := range rows {
			ctl.rows[r.ID] = r
			for id := r.ResumedBy; ctl.ledger[id].ID != ""; id = ctl.ledger[id].ResumedBy {
				next = append(next, id)
			}
		}
		ctl.fetch(cost, next)
		for _, r := range rows {
			count(r)
		}
		if ctl.err != nil {
			return pass, ctl.err
		}
	}
	// The runs that left no trace.
	q, ok, err := s.admittedQuery(ctl, query, view{chains: true})
	if err != nil {
		return pass, err
	}
	if ok {
		if q.Since, q.Until, q.Limit = since, until, statsTotalRows; pass.capped {
			q.Since = recs[len(recs)-1].Started
		}
		admitted, _, err := s.ledger.Admitted(ctx, ctl.sc, q)
		if err != nil {
			ctl.fail(err)
			return pass, err
		}
		pass.capped = pass.capped || len(admitted) == q.Limit
		admitted = slices.DeleteFunc(admitted, func(a sessions.Admitted) bool { return traced[a.ID] })
		for page := range slices.Chunk(admitted, 500) {
			ids := make([]string, len(page))
			for i, a := range page {
				ids[i] = a.ID
			}
			if ctl.fetch(cost, ids); ctl.err != nil {
				return pass, ctl.err
			}
			for _, id := range ids {
				if r := ctl.rows[id]; r.LedgerOnly { // else a trace of another window has it
					count(r)
				}
			}
		}
	}
	for _, o := range slices.Concat([]*outcomeSeries{&pass.total}, mapValues(pass.byAgent), mapValues(pass.byError)) {
		for i := range o.series {
			o.series[i].finish()
		}
		o.total.finish()
	}
	return pass, nil
}

func mapValues[K comparable, V any](m map[K]V) []V {
	out := make([]V, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
