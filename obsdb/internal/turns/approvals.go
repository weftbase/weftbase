package turns

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// record is what the fold reads of an approval's records.
type record struct {
	At       time.Time `json:"at"`
	Entry    string    `json:"entry"`
	WaitID   string    `json:"wait_id"`
	CallID   string    `json:"call_id"`
	Tool     string    `json:"tool"`
	Args     string    `json:"args_sha256"`
	Expiry   time.Time `json:"expiry"`
	Quorum   int       `json:"quorum"`
	Revision string    `json:"revision_of"`

	Outcome string `json:"outcome"`
	Via     string `json:"via"`
	KeyID   string `json:"key_id"`
	GrantID string `json:"grant_id"`
	Edited  string `json:"edited_args_sha256"`
	Always  bool   `json:"always"`
	Refused string `json:"refused"`
	Content *struct {
		Who     string `json:"who"`
		Reason  string `json:"reason"`
		Content string `json:"content"`
	} `json:"content"`
}

// grant is a session grant as its grant.mint records it.
type grant struct {
	Tool    string `json:"tool"`
	Deny    bool   `json:"deny"`
	Content *struct {
		Who    string `json:"who"`
		Reason string `json:"reason"`
	} `json:"content"`
}

// grantsOf are the grants the session's events mint, by id.
func grantsOf(events []obsdb.SessionEvent) map[string]grant {
	out := map[string]grant{}
	for _, e := range events {
		if obsdb.SessionEventKind(e) != "grant.mint" {
			continue
		}
		var b struct {
			ID string `json:"grant_id"`
			grant
		}
		if json.Unmarshal(e.Body, &b) == nil && b.ID != "" {
			out[b.ID] = b.grant
		}
	}
	return out
}

// closing is the state an applied decision's outcome closes an approval
// in; an approve counts toward the quorum first.
var closing = map[string]obsdb.ApprovalState{
	"deny":          obsdb.ApprovalDenied,
	"edit":          obsdb.ApprovalEdited,
	"resolve":       obsdb.ApprovalResolved,
	"resolve_error": obsdb.ApprovalResolveError,
	"expired":       obsdb.ApprovalExpired,
	"canceled":      obsdb.ApprovalEnded,
}

// approvals are a turn's own, in the order they were asked for, each as
// its records leave it: waiting until one of them closed it.
func approvals(key obsdb.SessionKey, events []obsdb.SessionEvent, grants map[string]grant) []obsdb.Approval {
	var out []obsdb.Approval
	var decided, used []record
	at := map[string]int{} // by wait id
	seen := map[string]bool{}
	for _, e := range events {
		kind := obsdb.SessionEventKind(e)
		if kind != "approval.request" && kind != "approval.decision" && kind != "grant.use" {
			continue
		}
		var r record
		if json.Unmarshal(e.Body, &r) != nil {
			continue
		}
		if id := kind + r.Entry; r.Entry != "" {
			if kind == "grant.use" {
				id += r.GrantID
			}
			if seen[id] {
				continue // exported twice
			}
			seen[id] = true
		}
		if r.At.IsZero() {
			r.At = e.Time
		}
		switch kind {
		case "approval.decision":
			decided = append(decided, r)
		case "grant.use":
			used = append(used, r)
		default:
			if _, ok := at[r.WaitID]; ok || r.WaitID == "" {
				continue
			}
			at[r.WaitID] = len(out)
			out = append(out, obsdb.Approval{ID: r.WaitID, CallID: r.CallID, Tool: r.Tool, ArgsSHA256: r.Args, Revises: r.Revision,
				Session: key, Step: -1, State: obsdb.ApprovalWaiting, Requested: r.At, Expires: r.Expiry, Needed: max(r.Quorum, 1)})
		}
	}

	revised := map[string]bool{}
	for i := range out {
		if a := &out[i]; a.Revises != "" {
			revised[a.Revises] = true
			// Who edits a call approves what it became.
			approve(a, a.Requested)
		}
	}
	for _, r := range decided {
		i, ok := at[r.WaitID]
		if !ok {
			continue // its request is not stored
		}
		a := &out[i]
		state, closes := closing[r.Outcome]
		d := obsdb.ApprovalDecision{Outcome: r.Outcome, Via: r.Via, KeyID: r.KeyID, Applied: r.Refused == "" && (closes || r.Outcome == "approve"),
			Refused: r.Refused, Always: r.Always, EditedArgsSHA256: r.Edited, At: r.At}
		if c := r.Content; c != nil {
			d.Content, d.Who, d.Reason, d.Result = true, c.Who, c.Reason, c.Content
		}
		a.Decisions = append(a.Decisions, d)
		switch {
		case !d.Applied || a.State != obsdb.ApprovalWaiting:
		case !closes:
			approve(a, r.At)
		default:
			if state == obsdb.ApprovalEdited && !revised[a.ID] {
				// A deny grant refuses the edited arguments: weft opens no
				// approval for them and answers the call as denied.
				state = obsdb.ApprovalDenied
			}
			a.State, a.Closed = state, r.At
		}
	}
	for _, r := range used {
		g, minted := grants[r.GrantID]
		d := obsdb.ApprovalDecision{Via: "grant", GrantID: r.GrantID, Applied: true, At: r.At}
		if c := g.Content; c != nil {
			d.Content, d.Who, d.Reason = true, c.Who, c.Reason
		}
		state := obsdb.ApprovalUnclear
		switch {
		case g.Deny || r.Outcome == "denied":
			state, d.Outcome = obsdb.ApprovalDenied, "deny"
		case minted:
			state, d.Outcome = obsdb.ApprovalApproved, "approve"
		}
		// weft 0.28.0 records the use of a deny grant as "approved" too:
		// that word alone says nothing (place reads whether the call ran).
		// A later step may have asked about another call of the same id.
		i := slices.IndexFunc(out, func(a obsdb.Approval) bool {
			return a.CallID == r.CallID && a.State == obsdb.ApprovalWaiting && !a.Requested.After(r.At)
		})
		if i < 0 {
			i = len(out)
			out = append(out, obsdb.Approval{CallID: r.CallID, Tool: g.Tool, Session: key, Step: -1})
		}
		a := &out[i]
		a.State, a.Closed, a.Decisions = state, r.At, append(a.Decisions, d)
		if state == obsdb.ApprovalApproved {
			a.Approved = a.Needed
		}
	}
	return out
}

// approve counts one approver of a.
func approve(a *obsdb.Approval, at time.Time) {
	if a.Approved++; a.Approved >= a.Needed {
		a.State, a.Closed = obsdb.ApprovalApproved, at
	}
}

// settle says how the approvals no record closed stand: over is whether
// the turn was ended while they waited, open whether its last step still
// waits for its calls. Otherwise the turn went on without a record of
// why.
func (t *turn) settle(over, open bool, now time.Time) {
	for i := range t.Approvals {
		a := &t.Approvals[i]
		switch {
		case a.State != obsdb.ApprovalWaiting:
		case over:
			a.State = obsdb.ApprovalEnded
		case !open || !a.Expires.IsZero() && !now.Before(a.Expires):
			a.State = obsdb.ApprovalNoDecision
		}
	}
}

// adopt adds what the subagent sessions the turn's calls started wait for
// (f.Children): weft lists a subagent's open approvals on its parent.
func (t *turn) adopt(children map[obsdb.SessionKey]*session) {
	for _, h := range openSubagents(t.events) {
		c := children[h.child]
		if c == nil {
			continue
		}
		for _, a := range c.turns[len(c.turns)-1].Approvals {
			if a.State == obsdb.ApprovalWaiting {
				a.Subagent, a.Run, a.Step = h.call, "", -1
				t.Approvals = append(t.Approvals, a)
			}
		}
	}
}

// waits is what the turn's approvals wait for, nil for nothing.
func (t *turn) waits() *obsdb.Waiting {
	var w obsdb.Waiting
	for _, a := range t.Approvals {
		if a.State != obsdb.ApprovalWaiting {
			continue
		}
		if w.Count == 0 || a.Requested.Before(w.Oldest) {
			w.Oldest = a.Requested
		}
		if !a.Expires.IsZero() && (w.Expires.IsZero() || a.Expires.Before(w.Expires)) {
			w.Expires = a.Expires
		}
		w.Count++
	}
	if w.Count == 0 {
		return nil
	}
	return &w
}

type subagent struct {
	child obsdb.SessionKey
	call  string
	at    time.Time
}

// openSubagents are the subagent calls among events whose answer is not
// recorded.
func openSubagents(events []obsdb.SessionEvent) []subagent {
	made, answered := subagentsOf(events)
	return slices.DeleteFunc(made, func(h subagent) bool { return answered[h.child] })
}

// subagentsOf are the subagent calls among events, the first that names each
// session, and the sessions whose answer is recorded.
func subagentsOf(events []obsdb.SessionEvent) (made []subagent, answered map[obsdb.SessionKey]bool) {
	type body struct {
		Child string `json:"child_session"`
		Call  string `json:"call_id"`
	}
	answered = map[obsdb.SessionKey]bool{}
	for _, e := range events {
		kind := obsdb.SessionEventKind(e)
		if kind != subagentCall && kind != subagentResult {
			continue
		}
		var b body
		if json.Unmarshal(e.Body, &b) != nil || b.Child == "" {
			continue
		}
		k := obsdb.SessionKey{Namespace: e.Session.Namespace, ID: b.Child}
		if kind == subagentResult {
			answered[k] = true
		} else if !slices.ContainsFunc(made, func(h subagent) bool { return h.child == k }) {
			made = append(made, subagent{k, b.Call, e.Time})
		}
	}
	return made, answered
}

// placeApprovals gives the turns' approvals their steps, and says which
// way a grant decided where only the call can: by the ids of the calls
// each step's answer asked for, and those of the calls that ran. Of the
// steps that used one id for the tool it is the last that had begun by then.
func placeApprovals(ctx context.Context, src Source, ts []*turn) error {
	ts = slices.DeleteFunc(slices.Clone(ts), func(t *turn) bool { return len(t.Approvals) == 0 || len(t.Runs) == 0 })
	var asked []string
	var steps []traceStep
	for _, t := range ts {
		for _, r := range t.asking() {
			asked, steps = append(asked, r.ID), append(steps, traceStep{r.TraceID, r.FirstStep})
		}
	}
	if len(asked) == 0 {
		return nil
	}
	var said map[string][]obsdb.TranscriptBatch
	var ran []Call
	var g errgroup.Group
	g.Go(func() (err error) { said, err = src.Transcripts(ctx, asked, nil); return err })
	g.Go(func() (err error) { ran, err = src.TraceCalls(ctx, stepsOf(steps)); return err })
	if err := g.Wait(); err != nil {
		return err
	}
	at := byStep(ran)
	for _, t := range ts {
		t.placeCalls(said, at)
	}
	return nil
}

// asking are the runs of the turn's steps that asked for calls, in step
// order: of a step tried twice the attempt that was answered.
func (t *turn) asking() []obsdb.RunRow {
	var out []obsdb.RunRow
	for _, r := range t.Runs {
		if r.StoppedBy == callsReturned && r.FirstStep >= 0 {
			if n := len(out); n > 0 && out[n-1].FirstStep == r.FirstStep {
				out = out[:n-1]
			}
			out = append(out, r)
		}
	}
	return out
}

// callsOf are the calls a run's messages asked for: name by id.
func callsOf(said []obsdb.TranscriptBatch) map[string]string {
	out := map[string]string{}
	for _, b := range said {
		var msgs []core.Message
		if json.Unmarshal(b.Messages, &msgs) != nil {
			continue
		}
		for _, m := range msgs {
			for _, part := range m.Content {
				if c, ok := part.(core.ToolCallPart); ok {
					out[c.ID] = c.Name
				}
			}
		}
	}
	return out
}

func (t *turn) placeCalls(said map[string][]obsdb.TranscriptBatch, ran map[traceStep][]Call) {
	steps := t.asking()
	if len(steps) == 0 {
		return
	}
	last := steps[len(steps)-1]
	uses := map[string][]obsdb.RunRow{} // the steps that used a call id
	tools := map[string]string{}
	known := true // every step's calls are recorded
	for _, r := range steps {
		calls := callsOf(said[r.ID])
		known = known && len(calls) > 0
		for _, c := range ran[traceStep{r.TraceID, r.FirstStep}] {
			calls[c.CallID] = c.Tool
		}
		for id, name := range calls {
			uses[id], tools[r.ID+"\x00"+id] = append(uses[id], r), name
		}
	}
	byCall := map[string][]*obsdb.Approval{}
	for i := range t.Approvals {
		a := &t.Approvals[i]
		if id := cmp.Or(a.Subagent, a.CallID); a.Revises == "" { // an edit's is where what it revises is
			byCall[id] = append(byCall[id], a)
		}
	}
	for id, as := range byCall {
		for _, a := range as {
			r := obsdb.RunRow{FirstStep: -1}
			switch use := uses[id]; {
			case a.State == obsdb.ApprovalWaiting || a.State == obsdb.ApprovalEnded || len(steps) == 1:
				r = last
			case len(use) == 1 && known, len(use) == 1 && len(as) == 1:
				r = use[0]
			case known:
				at := a.Requested
				if at.IsZero() { // a grant's own use asks nobody
					at = a.Closed
				}
				for _, u := range use {
					if name := tools[u.ID+"\x00"+id]; u.EndedBy(at) && (a.Tool == "" || name == "" || name == a.Tool) {
						r = u
					}
				}
			}
			a.Run, a.Step = r.ID, r.FirstStep
		}
	}
	at := map[string]*obsdb.Approval{}
	for i := range t.Approvals {
		a := &t.Approvals[i]
		if by := at[a.Revises]; by != nil && a.Revises != "" {
			a.Run, a.Step = by.Run, by.Step
		}
		if a.ID != "" {
			at[a.ID] = a
		}
		a.Tool = cmp.Or(a.Tool, tools[a.Run+"\x00"+a.CallID])
		if a.State == obsdb.ApprovalUnclear && a.Step >= 0 && slices.ContainsFunc(ran[traceStep{last.TraceID, a.Step}],
			func(c Call) bool { return c.CallID == a.CallID && !c.Denied }) {
			a.State, a.Approved = obsdb.ApprovalApproved, a.Needed // it ran
			a.Decisions[len(a.Decisions)-1].Outcome = "approve"
		}
	}
}
