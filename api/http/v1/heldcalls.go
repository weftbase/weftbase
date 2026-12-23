package v1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// heldCall is one call a decision was asked for, and what came of it:
// the one shape of it wherever a turn or a step has one. Three places
// know such calls: a weft session's own records (obsdb.Approval), the
// ledger's approvals of the runs Weftbase holds, and a run an app ran
// that stopped to wait.
type heldCall struct {
	// WaitID is weft's name of the approval in a session, ApprovalID the
	// ledger's (/v1/approvals/{id}); neither for a call a session grant
	// decided alone, and for a run of an app.
	WaitID     string `json:"wait_id,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	CallID     string `json:"call_id"`
	Tool       string `json:"tool,omitempty"`
	// SessionID is set for a call of a helper session: HelperCallID is
	// the call of this turn that started it.
	SessionID    string `json:"session_id,omitempty"`
	HelperCallID string `json:"helper_call_id,omitempty"`
	// RunID and Step are where this turn asked for it (Step in the
	// turn's numbers); null when the records do not say.
	RunID string `json:"run_id,omitempty"`
	Step  *int   `json:"step"`
	// State is one of obsdb.ApprovalState.
	State       string    `json:"state"`
	RequestedAt time.Time `json:"requested_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	ClosedAt    time.Time `json:"closed_at,omitzero"`
	// Args are the arguments waited on; on a turn's list only where the
	// answer reads the messages (the conversation).
	Args       json.RawMessage `json:"args,omitempty"`
	ArgsSHA256 string          `json:"args_sha256,omitempty"`
	RevisionOf string          `json:"revision_of,omitempty"` // the wait_id an edit closed to open this one
	// ApproversNeeded is how many people must approve, ApproversCounted
	// how many have.
	ApproversNeeded  int            `json:"approvers_needed,omitempty"`
	ApproversCounted int            `json:"approvers_counted"`
	Decisions        []heldDecision `json:"decisions"`
	// Answer says whether Weftbase can take the answer; set while the
	// call waits.
	Answer *heldAnswer `json:"answer,omitempty"`
	// NotRecorded names what a reader may look for and no record holds.
	NotRecorded []string `json:"not_recorded,omitempty"`
}

// heldDecision is one answer. Outcome is weft's word; an answer that is
// not applied (refused, or a rule that gave no verdict) changed nothing.
type heldDecision struct {
	Outcome          string    `json:"outcome"`
	Via              string    `json:"via,omitempty"`
	Applied          bool      `json:"applied"`
	Refused          string    `json:"refused,omitempty"`
	Who              string    `json:"who,omitempty"`
	KeyID            string    `json:"key_id,omitempty"`
	GrantID          string    `json:"grant_id,omitempty"`
	Always           bool      `json:"always,omitempty"`
	Reason           string    `json:"reason,omitempty"`
	Result           string    `json:"result,omitempty"`
	EditedArgsSHA256 string    `json:"edited_args_sha256,omitempty"`
	At               time.Time `json:"at,omitzero"`
	// Badge is not_recorded on a person's answer whose record has no
	// content: who, why and the result given are unknown.
	Badge string `json:"badge,omitempty"`
}

// heldAnswer is where a waiting call is answered. Here: at
// POST /v1/approvals/{approval_id}/decision; else Reason says who can.
type heldAnswer struct {
	Here   bool   `json:"here"`
	Reason string `json:"reason,omitempty"`
}

const (
	answeredByApp    = "Weftbase reads this session's records and cannot write to its store: the app answers it with weft (Session.ToolApprovals, then Storage.ToolApproval)"
	answeredByRunner = "the app that ran this run holds it: the app resumes it with the decision"
	answeredByNobody = "a subagent asked, and the call it ran in has ended: nothing can answer it"
)

// The parts of a held call that may be not_recorded.
const (
	partReason    = "reason"   // why the call needs a decision
	partDeciders  = "deciders" // who may decide
	partArgs      = "args"
	partExpiresAt = "expires_at"
	partOutcome   = "outcome"
)

// heldOf is an approval of a weft session.
func heldOf(a obsdb.Approval) heldCall {
	h := heldCall{WaitID: a.ID, CallID: a.CallID, Tool: a.Tool, HelperCallID: a.Helper, RunID: a.Run, State: string(a.State),
		RequestedAt: a.Requested, ExpiresAt: a.Expires, ClosedAt: a.Closed, ArgsSHA256: a.ArgsSHA256, RevisionOf: a.Revises,
		ApproversNeeded: a.Needed, ApproversCounted: a.Approved, Decisions: []heldDecision{}}
	if a.Helper != "" {
		h.SessionID = a.Session.ID
	}
	if a.Step >= 0 {
		h.Step = &a.Step
	}
	for _, d := range a.Decisions {
		hd := heldDecision{Outcome: d.Outcome, Via: d.Via, Applied: d.Applied, Refused: d.Refused, Who: d.Who, KeyID: d.KeyID, GrantID: d.GrantID,
			Always: d.Always, Reason: d.Reason, Result: resolvedText(d.Outcome, d.Result), EditedArgsSHA256: d.EditedArgsSHA256, At: d.At}
		if d.Outcome == "" {
			hd.Outcome = string(obsdb.HoleNotRecorded)
		}
		if !d.Content && (d.Via == "user" || d.Via == "signed") {
			hd.Badge = string(obsdb.HoleNotRecorded)
		}
		h.Decisions = append(h.Decisions, hd)
	}
	if a.ID != "" { // a grant's own use asks nobody
		h.NotRecorded = append(h.NotRecorded, partReason, partDeciders)
	}
	if a.Revises != "" {
		h.NotRecorded = append(h.NotRecorded, partArgs)
	}
	if a.State == obsdb.ApprovalUnclear {
		h.NotRecorded = append(h.NotRecorded, partOutcome)
	}
	if a.State == obsdb.ApprovalWaiting {
		h.Answer = &heldAnswer{Reason: answeredByApp}
	}
	return h
}

// resolvedText is the result a resolve recorded, as text: weft records
// its JSON, an error's as {"error": …}.
func resolvedText(outcome, result string) string {
	var s string
	if json.Unmarshal([]byte(result), &s) == nil {
		return s
	}
	var e struct {
		Error *string `json:"error"`
	}
	if outcome == "resolve_error" && json.Unmarshal([]byte(result), &e) == nil && e.Error != nil {
		return *e.Error
	}
	return result
}

// ledgerStates are the ledger's words for an approval as states.
var ledgerStates = map[string]obsdb.ApprovalState{
	sessions.ApprovalPending:   obsdb.ApprovalWaiting,
	sessions.ApprovalApproved:  obsdb.ApprovalApproved,
	sessions.ApprovalDenied:    obsdb.ApprovalDenied,
	sessions.ApprovalResolved:  obsdb.ApprovalResolved,
	sessions.ApprovalExpired:   obsdb.ApprovalExpired,
	sessions.ApprovalCancelled: obsdb.ApprovalEnded,
}

// heldInLedger is an approval of a run Weftbase holds; step is the one
// of its turn that asked, -1 when nothing of the run is stored.
func heldInLedger(a sessions.Approval, step int) heldCall {
	h := heldCall{ApprovalID: a.ID, CallID: a.CallID, Tool: a.Tool, RunID: a.RunID, State: string(ledgerStates[a.Status]), RequestedAt: a.RequestedAt,
		Args: a.Args, ArgsSHA256: a.ArgsSHA256, ApproversNeeded: 1, Decisions: []heldDecision{}, NotRecorded: []string{partReason}}
	if step >= 0 {
		h.Step = &step
	}
	if a.ExpiresAt != nil {
		h.ExpiresAt = *a.ExpiresAt
	}
	if a.DecidedAt != nil {
		h.ClosedAt = *a.DecidedAt
	}
	switch {
	case h.State == string(obsdb.ApprovalWaiting):
		h.Answer = &heldAnswer{Here: true}
	case a.Outcome != "":
		d := heldDecision{Outcome: a.Outcome, Applied: true, Reason: a.Reason, Result: a.Content, At: h.ClosedAt}
		if a.Actor != nil {
			d.Who, d.Via = a.Actor.ID, a.Actor.Kind
		}
		if h.Decisions = append(h.Decisions, d); h.State == string(obsdb.ApprovalApproved) {
			h.ApproversCounted = 1
		}
	}
	return h
}

// resumeWords are a resume's outcomes as the decisions that made them.
var resumeWords = map[string]string{string(obsdb.ApprovalApproved): "approve", string(obsdb.ApprovalDenied): "deny", string(obsdb.ApprovalResolved): "resolve"}

// heldByRun are the calls a run of an app stopped to wait for, as its
// records and those of the run that resumed it tell. Step is the run's
// own last one, at its place in the turn: first is the turn's index of
// the run's first step.
func (s *Server) heldByRun(ctx context.Context, rec obsdb.RunRow, first int) ([]heldCall, error) {
	step := first + max(rec.Steps-1, 0)
	base := heldCall{RunID: rec.ID, Step: &step, State: string(obsdb.ApprovalWaiting),
		Decisions: []heldDecision{}, NotRecorded: []string{partReason, partDeciders, partExpiresAt}}
	if rec.Finished != nil {
		base.RequestedAt = *rec.Finished
	}
	var out []heldCall
	if rec.ResumedBy != "" {
		resume, err := s.db.Run(ctx, rec.ResumedBy)
		if err != nil {
			return nil, err
		}
		doc := s.decisionsOf(ctx, resume.RunRow)
		if doc.Error != "" {
			return nil, errors.New(doc.Error)
		}
		for _, c := range doc.Calls {
			h := base
			h.CallID, h.Tool, h.State, h.ClosedAt = c.CallID, c.Name, c.Outcome, doc.At
			d := heldDecision{Outcome: resumeWords[c.Outcome], Applied: true, Who: cmp.Or(c.Who, doc.Actor), Via: c.Via, Reason: c.Reason, Result: c.Result, At: doc.At}
			if c.Outcome == string(obsdb.ApprovalUnclear) {
				h.NotRecorded, d.Outcome = append(slices.Clone(h.NotRecorded), partOutcome), c.Outcome
			}
			h.Decisions = []heldDecision{d}
			out = append(out, h)
		}
		return out, nil
	}
	sr, err := s.loadStepRun(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	calls, err := sr.waitingCalls()
	if err != nil {
		return nil, err
	}
	base.Answer = &heldAnswer{Reason: answeredByRunner}
	if rec.ParentRunID != "" {
		base.Answer = &heldAnswer{Reason: answeredByNobody}
	}
	for _, c := range calls {
		h := base
		h.CallID, h.Tool = c.ID, c.Name
		if h.Args = c.Args; len(c.Args) == 0 {
			h.NotRecorded = append(slices.Clone(h.NotRecorded), partArgs)
		}
		out = append(out, h)
	}
	return out, nil
}

// waitingCalls are the calls the run ended waiting for, by its
// run_finish.
func (sr *stepRun) waitingCalls() ([]core.ToolCallPart, error) {
	for i := 0; ; i++ {
		page, err := sr.eventPage(i)
		if err != nil {
			return nil, err
		}
		for _, pe := range page.Events {
			var h eventHead
			if json.Unmarshal(pe.Event, &h) != nil || h.Type != "run_finish" {
				continue
			}
			var out []core.ToolCallPart
			for _, a := range h.Approvals {
				out = append(out, a.Call)
			}
			return out, nil
		}
		if page.NextAfter == nil {
			return nil, nil
		}
	}
}

// turnWaits are the turn's held calls, in the order they were asked
// for. A caller without runs.content gets no argument, reason or result.
func (s *Server) turnWaits(ctl *control, c *coster, t obsdb.Turn, runs []runRow) ([]heldCall, error) {
	out, err := s.heldCalls(ctl, c, t, runs)
	if !ctl.content {
		for i := range out {
			out[i].Args = nil
			for j := range out[i].Decisions {
				d := &out[i].Decisions[j]
				d.Who, d.Reason, d.Result = "", "", ""
			}
		}
	}
	return out, err
}

// heldCalls are the ledger's for a turn it holds, the session's own, and
// those of a run an app holds.
func (s *Server) heldCalls(ctl *control, c *coster, t obsdb.Turn, runs []runRow) ([]heldCall, error) {
	out := []heldCall{}
	if t.LedgerRun != "" {
		head := ctl.ledgerRow(ctl.ledger[t.LedgerRun])
		if len(runs) > 0 {
			head = runs[0]
		}
		ch := ctl.chain(c, head)
		if ch == nil {
			return out, nil
		}
		for _, w := range ch.Waits {
			step := -1
			if i := slices.IndexFunc(t.Runs, func(r obsdb.RunRow) bool { return r.ID == w.Run }); i >= 0 {
				step = max(t.Runs[i].FirstStep, 0) + max(t.Runs[i].Steps-1, 0)
			}
			for _, a := range w.Approvals {
				out = append(out, heldInLedger(a.Approval, step))
			}
		}
		return out, nil
	}
	for _, a := range t.Approvals {
		out = append(out, heldOf(a))
	}
	for _, r := range t.Runs {
		if r.Pending == 0 {
			continue
		}
		held, err := s.heldByRun(ctl.ctx, r, max(r.FirstStep, 0))
		if err != nil {
			return nil, err
		}
		out = append(out, held...)
	}
	return out, nil
}

// waitedMS is how long the calls held the turn, a time two of them
// waited counted once. One no record closed is not counted: nothing says
// until when it waited.
func waitedMS(calls []heldCall, now time.Time) int64 {
	calls = slices.Clone(calls)
	slices.SortStableFunc(calls, func(a, b heldCall) int { return a.RequestedAt.Compare(b.RequestedAt) })
	var sum time.Duration
	var until time.Time
	for _, h := range calls {
		end := h.ClosedAt
		if h.State == string(obsdb.ApprovalWaiting) {
			end = now
		}
		from := h.RequestedAt
		if from.IsZero() || !end.After(from) {
			continue
		}
		if from.Before(until) {
			from = until
		}
		if end.After(from) {
			sum += end.Sub(from)
			until = end
		}
	}
	return sum.Milliseconds()
}

// outcomeOf is the word a run row's approvals_outcome has for the calls,
// the worst first.
func outcomeOf(calls []heldCall) string {
	rank := map[string]int{approvalsPending: 4, approvalsExpired: 3, approvalsDenied: 2, approvalsApproved: 1}
	best := ""
	for _, h := range calls {
		word := ""
		switch obsdb.ApprovalState(h.State) {
		case obsdb.ApprovalWaiting:
			word = approvalsPending
		case obsdb.ApprovalExpired, obsdb.ApprovalNoDecision:
			word = approvalsExpired
		case obsdb.ApprovalDenied:
			word = approvalsDenied
		case obsdb.ApprovalApproved, obsdb.ApprovalResolved, obsdb.ApprovalResolveError:
			word = approvalsApproved
		}
		if rank[word] > rank[best] {
			best = word
		}
	}
	return best
}

// sessionDecisions is the run page's decided block of a weft session's
// step: what its approvals, once closed, say of each call.
func sessionDecisions(rec obsdb.RunRow, approvals []obsdb.Approval) *decisionDoc {
	out := decisionDoc{Source: "session", Calls: []decidedCall{}}
	by := map[string][]obsdb.ApprovalDecision{} // by wait id
	for _, a := range approvals {
		if a.Run != rec.ID || a.Helper != "" {
			continue
		}
		c := decidedCall{CallID: a.CallID, Name: a.Tool, Outcome: string(a.State)}
		decisions := slices.DeleteFunc(slices.Clone(a.Decisions), func(d obsdb.ApprovalDecision) bool { return !d.Applied })
		if a.Revises != "" { // who edited it approved what it became
			decisions = append(slices.Clone(by[a.Revises]), decisions...)
		}
		if a.ID != "" {
			by[a.ID] = decisions
		}
		switch a.State {
		case obsdb.ApprovalWaiting, obsdb.ApprovalEnded, obsdb.ApprovalNoDecision, obsdb.ApprovalEdited:
			continue // not decided, or the approval that revises it says
		}
		if len(out.Calls) == decisionsCap {
			out.More++
			continue
		}
		var who, keys []string
		for _, d := range decisions {
			c.Via, c.GrantID, c.Reason, c.Result = d.Via, d.GrantID, d.Reason, resolvedText(d.Outcome, d.Result)
			if d.Who != "" && !slices.Contains(who, d.Who) {
				who = append(who, d.Who)
			}
			if d.KeyID != "" && !slices.Contains(keys, d.KeyID) {
				keys = append(keys, d.KeyID)
			}
			if d.EditedArgsSHA256 != "" {
				c.EditedArgsSHA256 = d.EditedArgsSHA256
			}
			byPerson := d.Via == "user" || d.Via == "signed"
			c.ReasonBadge, c.ResultBadge = "", ""
			if byPerson && !d.Content {
				switch a.State {
				case obsdb.ApprovalDenied:
					c.ReasonBadge = string(obsdb.HoleNotRecorded)
				case obsdb.ApprovalResolved, obsdb.ApprovalResolveError:
					c.ResultBadge = string(obsdb.HoleNotRecorded)
				}
			}
		}
		c.Who, c.KeyID = strings.Join(who, " + "), strings.Join(keys, " + ")
		if !a.Closed.IsZero() {
			at := a.Closed
			c.At = &at
			if at.After(out.At) {
				out.At = at
			}
		}
		out.Calls = append(out.Calls, c)
	}
	if len(out.Calls) == 0 {
		return nil
	}
	return &out
}

// stepHolds sets on the calls of the step (n in the run's own numbers)
// what is held of them: the ledger's word for a run Weftbase holds, else
// what the run's own records and its resume tell. A session's step has
// them from its turn already (assembleStep).
func (s *Server) stepHolds(ctl *control, rec obsdb.RunRow, n int, doc *stepDoc) error {
	if rec.Pending == 0 || n != ownFirstStep(rec)+max(rec.Steps-1, 0) {
		return nil
	}
	var held []heldCall
	if ctl.controlled() {
		for _, a := range ctl.approvalsFor(rec.ID)[rec.ID] {
			held = append(held, heldInLedger(a, n))
		}
	}
	if len(held) == 0 {
		var err error
		if held, err = s.heldByRun(ctl.ctx, rec, ownFirstStep(rec)); err != nil {
			return err
		}
	}
	for i := range doc.ToolCalls {
		c := &doc.ToolCalls[i]
		for _, h := range held {
			if h.CallID == c.CallID {
				c.hold(h)
			}
		}
	}
	return nil
}

// hold adds one approval to a step's call, whose arguments it has.
func (c *stepToolCall) hold(h heldCall) {
	h.Args = nil
	if args := string(c.Args); (args == "" || args == "null") && !slices.Contains(h.NotRecorded, partArgs) {
		h.NotRecorded = append(slices.Clone(h.NotRecorded), partArgs)
	}
	if h.State == string(obsdb.ApprovalWaiting) {
		c.Pending = true
	}
	c.Approvals = append(c.Approvals, h)
}
