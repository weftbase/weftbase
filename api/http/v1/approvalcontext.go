package v1

import (
	"errors"
	"net/http"
	"slices"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// approvalDetail is GET /v1/approvals/{id}: the approval, and what a
// person reads to decide it.
type approvalDetail struct {
	approvalDoc
	Context approvalContext `json:"context"`
}

// approvalContext is where the call was made: null is not recorded, or
// not stored yet.
type approvalContext struct {
	SessionID string `json:"session_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	TurnKey   string `json:"turn_key,omitempty"`
	// Position is absent for a tenant's key: the trace store counts the
	// turns of every tenant's session of that id.
	Position *int `json:"position,omitempty"`
	// Step is the turn's index of the step that asked, the run's own when
	// there is no turn.
	Step       *int       `json:"step"`
	Input      *string    `json:"input"` // the user's message
	InputBytes int        `json:"input_bytes"`
	Text       *string    `json:"text"` // what the agent wrote with the call
	TextBytes  int        `json:"text_bytes"`
	Before     []stepLine `json:"before"`
	BeforeMore int        `json:"before_more"`
	// ToolDescription is the tool's as the model was given it.
	ToolDescription *string        `json:"tool_description"`
	Others          []otherCall    `json:"others"` // the other calls of the same run
	After           *approvalAfter `json:"after"`  // null: the run has not gone on
}

type otherCall struct {
	ID     string `json:"id"`
	Tool   string `json:"tool"`
	Status string `json:"status"`
}

type approvalAfter struct {
	RunID string    `json:"run_id"`
	Call  *callLine `json:"call"` // null: its step is not stored
}

// beforeMax is how many steps before the asking one a context shows.
const beforeMax = 20

// withinApproval is the request narrowed to the approval's own tenant:
// everything beside the record itself is read under it.
func (s *Server) withinApproval(r *http.Request, a sessions.Approval) (*http.Request, error) {
	p, sc, _ := authz.From(r.Context())
	within, err := sc.Within(a.TenantID)
	if err != nil {
		return nil, err
	}
	return s.withLedger(r.WithContext(authz.With(r.Context(), p, within))), nil
}

func (s *Server) approvalContext(ctl *control, a sessions.Approval, place bool) (approvalContext, error) {
	out := approvalContext{Before: []stepLine{}, Others: []otherCall{}}
	for _, o := range ctl.approvalsFor(a.RunID)[a.RunID] {
		if o.ID != a.ID {
			out.Others = append(out.Others, otherCall{o.ID, o.Tool, o.Status})
		}
	}
	ctl.lookup([]string{a.RunID})
	if first := ctl.ledger[ctl.ledger[a.RunID].ChainID]; first.Input != nil {
		text := inputText(*first.Input)
		out.Input, out.InputBytes = cutText(text, stepTextMax), len(text)
	}
	if a.ResumedBy != "" {
		out.After = &approvalAfter{RunID: a.ResumedBy}
	}

	det, turn, err := s.runInTurn(ctl.ctx, a.RunID)
	if errors.Is(err, obsdb.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	of, err := s.ofRun(ctl.ctx, det, turn)
	if err != nil {
		return out, err
	}
	own := len(of.steps) - 1 // the asking step: the last the run has
	if turn != nil {
		out.SessionID, out.Namespace, out.TurnKey = det.SessionID, det.Namespace, turn.Key
		if place {
			out.Position = &turn.Position
		}
		if own >= 0 {
			at := of.steps[own]
			of = ofTurn(turn)
			own = slices.IndexFunc(of.steps, func(st lineAt) bool { return st.inTurn == at.inTurn })
		}
	}
	if own >= 0 {
		first := max(own-beforeMax, 0)
		b := &lineBuilder{s: s, ctx: ctl.ctx, of: of, ctl: ctl}
		var page stepLines
		if err := b.page(linesPage{from: of.shown(of.steps[first]), limit: own - first + 1}, &page); err != nil {
			return out, err
		}
		out.Before, out.BeforeMore = page.Steps, first
		asking := &page.Steps[own-first]
		i := slices.IndexFunc(asking.Calls, func(c callLine) bool { return c.CallID == a.CallID })
		// The records of a run that has just stopped may still be on
		// their way: a step that is not seen to ask came before.
		if i >= 0 && (det.Pending > 0 || asking.Calls[i].Args != nil) {
			out.Before = page.Steps[:own-first]
			out.Step, out.Text, out.TextBytes = &asking.Step, asking.Text, asking.TextBytes
			if out.After != nil {
				out.After.Call = &asking.Calls[i]
			}
			if out.ToolDescription, err = s.offered(ctl, a, of.steps[own].own); err != nil {
				return out, err
			}
		}
	}
	if turn == nil {
		err = s.beforeRun(ctl, a.RunID, &out)
	}
	return out, err
}

// offered is the tool's description in the catalog the run's step was
// sent with, nil when none is recorded.
func (s *Server) offered(ctl *control, a sessions.Approval, step int) (*string, error) {
	recs, err := s.db.Requests(ctl.ctx, a.RunID, obsdb.RequestQuery{Step: &step})
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	catalogs, err := s.db.Catalogs(ctl.ctx, a.RunID)
	for _, c := range catalogs {
		if c.Hash != recs[len(recs)-1].CatalogHash {
			continue
		}
		for _, t := range c.Tools {
			if t.Name == a.Tool && t.Description != "" {
				return &t.Description, nil
			}
		}
	}
	return nil, err
}

// beforeRun adds the steps of the runs the run goes on from, which a run
// of no session has no turn to hold together.
func (s *Server) beforeRun(ctl *control, id string, out *approvalContext) error {
	for range maxLinks {
		if id = ctl.ledger[id].ResumeOf; id == "" {
			return nil
		}
		det, err := s.db.Run(ctl.ctx, id)
		if errors.Is(err, obsdb.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		of, err := s.ofRun(ctl.ctx, det, nil)
		if err != nil {
			return err
		}
		left := beforeMax - len(out.Before)
		if left == 0 || len(of.steps) == 0 {
			out.BeforeMore += len(of.steps)
			continue
		}
		b := &lineBuilder{s: s, ctx: ctl.ctx, of: of, ctl: ctl}
		var page stepLines
		if err := b.page(linesPage{tail: true, limit: left}, &page); err != nil {
			return err
		}
		out.Before = append(page.Steps, out.Before...)
		out.BeforeMore += page.Total - len(page.Steps)
	}
	return nil
}
