package turns

import (
	"context"
	"slices"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// statsBudget is how long Stats folds sessions before it answers with
// those it has, the last heard of first.
const statsBudget = 5 * time.Second

// Unknown is c with the runs of its group whose usage is not known: open
// ones, those that ended without a word, and those that reported more
// than is stored of them. What is missing of the last is their own calls,
// or, of a run that called a Subagent, a child: whose agent and model
// that was, nothing says.
func Unknown(by obsdb.StatsBy, c obsdb.StatsCell, open, ended, calls, child int64) obsdb.StatsCell {
	c.Unknown = obsdb.UnknownRuns{Open: open, Unreported: ended + calls}
	switch by {
	case obsdb.StatsByTotal:
		c.Unknown.Unreported += child
	case obsdb.StatsByAgent:
		c.DelegatedUnknown.Unreported = child
	}
	return c
}

// Stats is what q counts that no span carries (obsdb.StatsTurns), from
// the same turns every other read has.
func Stats(ctx context.Context, src Source, q obsdb.StatsQuery, now time.Time) (out obsdb.StatsTurns, err error) {
	if !q.CountsTurns() {
		return out, nil
	}
	buckets, width, err := obsdb.CheckStats(q)
	if err != nil {
		return out, err
	}
	// No Agent: a session's may not be all its turns'.
	all, err := listed(ctx, src, obsdb.SessionQuery{PublicID: q.PublicID, Meta: q.Meta, Since: q.Since}, now)
	if err != nil {
		return out, err
	}
	var kinds []string // the group's own are read off these alone
	switch q.By {
	case obsdb.StatsByModel:
		kinds = []string{obsdb.RecordCompaction}
	case obsdb.StatsByTool:
		kinds = []string{"approval.decision", "grant.use"}
	}
	if kinds != nil {
		keys, err := src.SessionsWith(ctx, kinds)
		if err != nil {
			return out, err
		}
		with := make(map[obsdb.SessionKey]bool, len(keys))
		for _, k := range keys {
			with[k] = true
		}
		all = slices.DeleteFunc(all, func(s obsdb.SessionSeen) bool { return !with[s.SessionKey] })
	}
	c := counter{q: q, out: &out, bucket: func(at time.Time) int { return min(int(at.Sub(q.Since)/width), buckets-1) }}
	sc, began := scope{q.PublicID, q.Meta}, time.Now()
	for chunk := range slices.Chunk(all, foldChunk) {
		if time.Since(began) > statsBudget {
			out.Capped = true
			break
		}
		ss, err := read(ctx, src, keysOf(chunk), sc, now)
		if err != nil {
			return out, err
		}
		if err := c.denied(ctx, src, ss, sc); err != nil {
			return out, err
		}
		for _, s := range ss {
			c.session(s, sc)
		}
	}
	return out, nil
}

type counter struct {
	q      obsdb.StatsQuery
	out    *obsdb.StatsTurns
	bucket func(time.Time) int
}

func (c counter) in(at time.Time) bool { return !at.Before(c.q.Since) && at.Before(c.q.Until) }

// of is whether the query keeps the turn, and its agent: its last run's,
// a dropped message's its session's.
func (c counter) of(s *session, t *turn, sc scope) (agent string, ok bool) {
	agent = s.row.Agent
	if n := len(t.Runs); n > 0 {
		agent = t.Runs[n-1].Agent
	} else if n := len(t.ledger); n > 0 {
		agent = t.ledger[n-1].Agent
	}
	return agent, t.in(sc) && (c.q.Agent == "" || c.q.Agent == agent)
}

// denied places the approvals the count needs placed: a denied one that
// names no tool, and one a grant decided, which way only its call says.
func (c counter) denied(ctx context.Context, src Source, ss []*session, sc scope) error {
	var ts []*turn
	for _, s := range ss {
		for _, t := range s.turns {
			if _, ok := c.of(s, t, sc); ok && c.in(t.Started) && slices.ContainsFunc(t.Approvals, func(a obsdb.Approval) bool {
				return a.State == obsdb.ApprovalUnclear || a.State == obsdb.ApprovalDenied && a.Tool == ""
			}) {
				ts = append(ts, t)
			}
		}
	}
	return placeApprovals(ctx, src, ts)
}

func (c counter) session(s *session, sc scope) {
	add := func(agent string, at time.Time, cell obsdb.StatsCell) {
		if c.q.By == obsdb.StatsByAgent {
			cell.Key = agent
		}
		cell.Bucket = c.bucket(at)
		c.out.Cells = append(c.out.Cells, cell)
	}
	summary := func(agent string, at time.Time, e obsdb.SessionEvent) {
		u, ok := obsdb.MarkerUsage(e.Body)
		if e.Kind != obsdb.RecordCompaction || !ok || c.q.By == obsdb.StatsByTool {
			return
		}
		key := ""
		switch c.q.By {
		case obsdb.StatsByAgent:
			key = agent
		case obsdb.StatsByModel:
			key = u.Model
		}
		c.out.Cells = append(c.out.Cells, obsdb.StatsCell{Key: key, Bucket: c.bucket(at), Summaries: 1})
		c.out.Models = append(c.out.Models, obsdb.StatsModelPart{Key: key, Bucket: c.bucket(at), ModelUsage: u})
	}
	runLevel := c.q.By.RunLevel()
	for _, t := range s.turns {
		agent, ok := c.of(s, t, sc)
		if !ok {
			continue
		}
		for _, a := range t.Approvals {
			if a.Subagent != "" {
				continue // its own session's
			}
			if a.State == obsdb.ApprovalDenied && c.in(t.Started) {
				switch c.q.By {
				case obsdb.StatsByTool:
					c.out.Cells = append(c.out.Cells, obsdb.StatsCell{Key: a.Tool, Bucket: c.bucket(t.Started), Denials: 1})
				case obsdb.StatsByAgent, obsdb.StatsByTotal:
					add(agent, t.Started, obsdb.StatsCell{Denials: 1})
				}
			}
			if c.q.By == obsdb.StatsByTotal && c.in(a.Closed) {
				switch a.State {
				case obsdb.ApprovalDenied:
					add(agent, a.Closed, obsdb.StatsCell{ApprovalsDenied: 1})
				case obsdb.ApprovalExpired:
					add(agent, a.Closed, obsdb.StatsCell{ApprovalsExpired: 1})
				}
			}
		}
		if !c.in(t.Started) {
			continue
		}
		for _, e := range t.events {
			summary(agent, t.Started, e)
		}
		if !runLevel {
			continue
		}
		var n obsdb.TurnCounts
		n.Count(t.Status)
		add(agent, t.Started, obsdb.StatsCell{Turns: n})
		if t.Took != nil {
			key := ""
			if c.q.By == obsdb.StatsByAgent {
				key = agent
			}
			c.out.Took = append(c.out.Took, obsdb.StatsTook{Key: key, Bucket: c.bucket(t.Started), MS: float64(*t.Took) / float64(time.Millisecond)})
		}
	}
	if sc.set() {
		return // no turn says whose they are
	}
	for _, e := range s.loose {
		if c.in(e.Time) && (c.q.Agent == "" || c.q.Agent == s.row.Agent) {
			summary(s.row.Agent, e.Time, e)
		}
	}
}
