package v1

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
)

// The agents that worked together, of any one of them:
//
//	GET /v1/sessions/{id}/family
//	GET /v1/runs/{id}/family

type familyDoc struct {
	Nodes []familyNode `json:"nodes"` // depth first, each level by start
	More  bool         `json:"more,omitempty"`
}

// familyNode is a session, or a run that is no turn of one: a run that
// waited and those that went on from it are one.
type familyNode struct {
	ID     string  `json:"id"`
	Parent *string `json:"parent"`
	Kind   string  `json:"kind"`
	// RunID is a run's: the newest, when it waited and went on.
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Agent     string `json:"agent"`
	Status    string `json:"status"` // one of obsdb.TurnStatus
	// Asked is its prompt, cut at askedMax characters, Answered the
	// result line of the call that started it; null: not recorded.
	Asked    *string     `json:"asked"`
	Answered *string     `json:"answered"`
	From     *familyFrom `json:"from"` // null for the first node
	Started  time.Time   `json:"started"`
	Finished *time.Time  `json:"finished"`
	// Usage and the cost are its own: the nodes add up.
	Usage core.Usage `json:"usage"`
	costFields
	Issues int `json:"issues"`
}

// familyFrom is the call that started a node; null is what the records do
// not say.
type familyFrom struct {
	SessionID string  `json:"session_id,omitempty"`
	Namespace string  `json:"namespace,omitempty"`
	TurnKey   string  `json:"turn_key,omitempty"`
	RunID     *string `json:"run_id"`
	Step      *int    `json:"step"` // the turn's under a turn_key, else the run's
	CallID    *string `json:"call_id"`
}

const askedMax = 500

func (s *Server) serveSessionFamily(w http.ResponseWriter, r *http.Request, id string) {
	key := sessionOf(r, id)
	s.serveFamily(w, r, obsdb.FamilyQuery{Session: key}, "session", key.String())
}

func (s *Server) serveRunFamily(w http.ResponseWriter, r *http.Request, id string) {
	s.serveFamily(w, r, obsdb.FamilyQuery{Run: id}, "run", id)
}

func (s *Server) serveFamily(w http.ResponseWriter, r *http.Request, q obsdb.FamilyQuery, kind, id string) {
	fam, err := s.db.Family(r.Context(), q)
	if err != nil {
		dbError(w, r, kind, id, err)
		return
	}
	ctl := s.control(r)
	answered, err := s.handedBack(r.Context(), fam.Nodes)
	if err != nil {
		dbError(w, r, "family of "+kind, id, err)
		return
	}
	newest := make([]runRow, len(fam.Nodes)) // of the runs
	for i, n := range fam.Nodes {
		if len(n.Runs) > 0 {
			newest[i] = row(n.Runs[len(n.Runs)-1])
		}
	}
	ctl.decorate(newest)
	if ctl.unavailable(w, r) {
		return
	}
	out := familyDoc{Nodes: make([]familyNode, len(fam.Nodes)), More: fam.More}
	for i, n := range fam.Nodes {
		f := familyNode{ID: "session:" + n.Session.String(), Kind: "session", SessionID: n.Session.ID, Namespace: n.Session.Namespace,
			Agent: n.Agent, Status: string(n.Status), Started: n.Started, Finished: n.Finished, Answered: answered[i],
			Usage: n.Bill.Usage(), costFields: s.billCost(n.Bill).fields()}
		for _, t := range n.Turns {
			f.Issues += turnIssues(t)
		}
		if len(n.Runs) > 0 {
			f.ID, f.Kind, f.RunID = "run:"+n.Runs[0].ID, "run", newest[i].ID
			f.SessionID, f.Namespace, f.Status = newest[i].SessionID, newest[i].Namespace, newest[i].Status
			if f.Status != statusWaiting && f.Status != statusRunning {
				f.Finished = newest[i].Finished
			}
			for _, run := range n.Runs[:len(n.Runs)-1] {
				f.Issues += runIssues(run)
			}
			f.Issues += newest[i].Issues
		}
		if n.Prompt != "" {
			asked := cutRunes(n.Prompt, askedMax)
			f.Asked = &asked
		}
		if n.Parent >= 0 {
			by := out.Nodes[n.Parent]
			f.Parent = &by.ID
			f.From = &familyFrom{TurnKey: n.From.Turn, SessionID: by.SessionID, Namespace: by.Namespace}
			if n.From.Run.ID != "" {
				f.From.RunID = &n.From.Run.ID
			}
			if n.From.Step >= 0 {
				f.From.Step = &fam.Nodes[i].From.Step
			}
			if n.From.Call != "" {
				f.From.CallID = &n.From.Call
			}
		}
		out.Nodes[i] = f
	}
	writeJSON(w, r, http.StatusOK, out)
}

// handedBack are the result lines of the calls that started the nodes, as
// the steps' lines have them. A call no record of the node names the step
// of is looked for in its run, and that step set.
func (s *Server) handedBack(ctx context.Context, nodes []obsdb.FamilyNode) ([]*string, error) {
	type step struct {
		run string
		own int
	}
	calls := map[int]*obsdb.FamilyCall{} // by node
	b := &lineBuilder{s: s, ctx: ctx, of: linesOf{runs: map[string]obsdb.RunRow{}}}
	ranges := map[string]obsdb.RunSteps{}
	for i := range nodes {
		c := nodes[i].From
		if c == nil || c.Run.ID == "" || c.Call == "" {
			continue
		}
		calls[i], b.of.runs[c.Run.ID] = c, c.Run
		at := obsdb.RunSteps{Run: c.Run.ID, From: -1, To: allSteps}
		if c.Step >= 0 {
			at.From = madeAt(c).own
			at.To = at.From + 1
		}
		if was, ok := ranges[at.Run]; ok {
			at.From, at.To = min(was.From, at.From), max(was.To, at.To)
		}
		ranges[at.Run] = at
	}
	if len(calls) == 0 {
		return make([]*string, len(nodes)), nil
	}
	var err error
	if b.recs, err = s.db.StepRecords(ctx, slices.Collect(maps.Values(ranges))); err != nil {
		return nil, err
	}
	for i, c := range calls {
		if c.Step < 0 {
			if c.Step = stepOfCall(c, b.recs[c.Run.ID]); c.Step < 0 {
				delete(calls, i)
				continue
			}
		}
		b.of.steps = append(b.of.steps, madeAt(c))
	}
	var resumes []obsdb.RunSteps
	for _, rec := range b.of.runs { // the last step of each, for lastOf
		b.of.steps = append(b.of.steps, lineAt{run: rec.ID, own: ownFirst(rec) + max(rec.Steps-1, 0), inTurn: -1})
		if rec.ResumedBy != "" {
			resumes = append(resumes, decidedIn(rec.ResumedBy))
		}
	}
	if b.resumed, err = s.db.StepRecords(ctx, resumes); err != nil {
		return nil, err
	}
	made, next := map[step]*madeStep{}, map[string][]*madeStep{}
	for _, c := range calls {
		at := madeAt(c)
		k := step{at.run, at.own}
		if made[k] != nil {
			continue
		}
		m := b.made(at)
		if made[k] = m; c.Next != "" && m.calls.handedBack && m.lacks() {
			next[c.Next] = append(next[c.Next], m)
		}
	}
	inputs := slices.Collect(maps.Keys(next))
	said, err := s.db.Transcripts(ctx, inputs, inputs)
	if err != nil {
		return nil, err
	}
	for id, ms := range next {
		takeResults(said[id], ms)
	}
	out := make([]*string, len(nodes))
	for i, c := range calls {
		at := madeAt(c)
		m := made[step{at.run, at.own}]
		if got := m.calls.of[c.Call]; got != nil && got.Result != nil && !m.calls.stripped[c.Call] {
			out[i] = resultLine(got.Result)
		}
	}
	return out, nil
}

// madeAt is the step a call was made in.
func madeAt(c *obsdb.FamilyCall) lineAt {
	at := lineAt{run: c.Run.ID, own: c.Step, inTurn: -1}
	if c.Turn != "" {
		at.own, at.inTurn = ownStep(c.Run, c.Step), c.Step
	}
	return at
}

// stepOfCall is the step whose spans name the call, -1 for none or more
// than one: a call id may repeat.
func stepOfCall(c *obsdb.FamilyCall, recs obsdb.StepRecords) int {
	own := -1
	for _, sp := range recs.Spans {
		if sp.Attrs["gen_ai.tool.call.id"] != c.Call {
			continue
		}
		if n := spanStep(sp); own >= 0 && n != own {
			return -1
		} else {
			own = n
		}
	}
	if own >= 0 && c.Turn != "" {
		own += max(c.Run.FirstStep, 0) - ownFirst(c.Run)
	}
	return own
}
