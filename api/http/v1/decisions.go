package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// What was decided about the calls a run waited for. GET /v1/runs/{id}
// serves `decided` on the run that asked: on a weft session's step from
// the session's own records (source "session"; sessionDecisions), on a
// run another resumed from what that resume applied; and on the resume
// itself `resumes`, the same calls. Read time, never stored, and from
// fields, never from what a result says:
//
//   - the calls and how each was decided: the resume's
//     weft.resume.calls, on its invoke_agent span (source
//     "resume_calls"); without it the results the resume began with, each
//     told by its span (source "transcript"): denied when the span says
//     so, approved when the call ran, else not_recorded (a resolved call
//     has no span, and neither has one whose span was lost); without those
//     the spans alone (source "spans"), which have no resolved call;
//     else no list and the hole not_recorded;
//   - a resolved call's result and a denial's reason: the result the
//     resume began with, which is "DENIED: " and the reason (DENIED alone
//     gives none); a badge says not_recorded without a transcript;
//   - who: the resume's weft.approval.actor metadata, an opaque id the
//     app chose, or the ledger's record (control.approvals), which also
//     says that an expiry denied it.
//
// A read that fails is said (error), never an empty list.

// approvalActorKey is the run metadata naming who decided a resume's
// calls (weft.approval.actor): an opaque id, metadata every identity
// reads — the decided block's actor and a decision mark's.
const approvalActorKey = "weft.approval.actor"

// decisionsCap bounds the calls one decisions block lists (core's
// weft.resume.calls cap; past it More counts the rest).
const decisionsCap = 32

// decisionDoc is what was decided about one run's calls. Run is the
// other side: on `decided` the resume, on `resumes` the run it resumed;
// absent in a session, which has no resume. At is the resume's start (the
// moment it applied the decisions), a session's last decision; Actor the
// resume's weft.approval.actor (metadata, never content). Source is
// session, resume_calls, transcript, spans or none — then Hole is
// not_recorded.
type decisionDoc struct {
	Run   string    `json:"run,omitempty"`
	At    time.Time `json:"at"`
	Actor string    `json:"actor,omitempty"`
	// ActorKind is set where Actor is the ledger's record of who
	// decided (operator: a Console session; key: an API key's id).
	ActorKind string        `json:"actor_kind,omitempty"`
	Source    string        `json:"source"`
	Calls     []decidedCall `json:"calls"`
	More      int           `json:"more,omitempty"`
	Hole      string        `json:"hole,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// decidedCall is one call's decision. Outcome is approved, denied,
// resolved, resolve_error, expired or not_recorded; Derived says it was
// read from spans, no record naming it. Via is how it was decided: user,
// signed, rule, grant, deadline (a session's), else the span's
// approved_by. Who names every approver a quorum needed, " + "-joined,
// as KeyID their keys. ReasonBadge and ResultBadge say not_recorded for a
// denial's reason and a resolved call's result. EditedArgsSHA256 is the
// hash of the arguments an approver put in place of the model's, which
// no record holds.
type decidedCall struct {
	CallID string `json:"call_id"`
	// ApprovalID is the ledger's approval record of the call.
	ApprovalID       string     `json:"approval_id,omitempty"`
	Name             string     `json:"name,omitempty"`
	Outcome          string     `json:"outcome"`
	Derived          bool       `json:"derived,omitempty"`
	Via              string     `json:"via,omitempty"`
	KeyID            string     `json:"key_id,omitempty"`
	GrantID          string     `json:"grant_id,omitempty"`
	Who              string     `json:"who,omitempty"`
	Reason           string     `json:"reason,omitempty"`
	ReasonBadge      string     `json:"reason_badge,omitempty"`
	Result           string     `json:"result,omitempty"`
	ResultBadge      string     `json:"result_badge,omitempty"`
	EditedArgsSHA256 string     `json:"edited_args_sha256,omitempty"`
	At               *time.Time `json:"at,omitempty"`
}

// denied is the result text weft gives a denied call: alone, or before
// ": " and the reason.
const denied = "DENIED"

// runDecisions fills the run page's decided / resumes blocks.
func (s *Server) runDecisions(r *http.Request, rec obsdb.RunRow, page *runPage) {
	ctx := r.Context()
	if rec.SessionID != "" && rec.StoppedBy == stoppedCallsReturned {
		turn, err := s.turnOf(ctx, rec)
		if err != nil {
			page.Decided = &decisionDoc{Calls: []decidedCall{}, Error: "the turn: " + err.Error()}
		} else if turn != nil {
			page.Decided = sessionDecisions(rec, turn.Approvals)
		}
	}
	if rec.ResumedBy != "" && rec.Pending > 0 {
		if det, err := s.db.Run(ctx, rec.ResumedBy); err != nil {
			page.Decided = &decisionDoc{Run: rec.ResumedBy, Calls: []decidedCall{}, Error: "the resume: " + err.Error()}
		} else {
			d := s.decisionsOf(ctx, det.RunRow)
			d.Run = det.ID
			page.Decided = &d
		}
	}
	if rec.ResumedFrom != "" {
		d := s.decisionsOf(ctx, rec)
		d.Run = rec.ResumedFrom
		page.Resumes = &d
	}
}

// decisionsOf composes what resume applied to the calls it was given.
func (s *Server) decisionsOf(ctx context.Context, resume obsdb.RunRow) decisionDoc {
	out := decisionDoc{At: resume.Started, Actor: resume.Meta[approvalActorKey], Calls: []decidedCall{}}
	spans, err := s.db.RunSpans(ctx, resume.ID)
	if err != nil {
		out.Error = "the resume's spans: " + err.Error()
		return out
	}
	batches, err := s.db.TranscriptBatches(ctx, resume.ID)
	if err != nil {
		out.Error = "the resume's transcript: " + err.Error()
		return out
	}
	// In time order: a model may give a call of its own the id of one the
	// resume was given, and the first is the one meant.
	slices.SortStableFunc(spans, func(a, b obsdb.Span) int { return a.Start.Compare(b.Start) })
	results, names := preStepResults(batches)
	byCall := map[string]obsdb.Span{}
	var calls string
	var firstChat time.Time
	var step0 []obsdb.Span
	for _, sp := range spans {
		if attrString(sp.Attrs, "weft.run.id") != "" && attrString(sp.Attrs, "weft.run.id") != resume.ID {
			continue
		}
		switch {
		case strings.HasPrefix(sp.Name, "invoke_agent"):
			if v := attrString(sp.Attrs, "weft.resume.calls"); v != "" {
				calls = v
			}
		case strings.HasPrefix(sp.Name, "chat"):
			if spanStep(sp) == 0 && (firstChat.IsZero() || sp.Start.Before(firstChat)) {
				firstChat = sp.Start
			}
		case strings.HasPrefix(sp.Name, "execute_tool"):
			if id := attrString(sp.Attrs, "gen_ai.tool.call.id"); id != "" {
				if _, seen := byCall[id]; !seen && spanStep(sp) == 0 {
					byCall[id] = sp
					step0 = append(step0, sp)
				}
				if names[id] == "" {
					names[id] = attrString(sp.Attrs, "gen_ai.tool.name")
				}
			}
		}
	}
	// A call the resume was given ran before its first model call, or was
	// denied; any other of step 0 is the model's own.
	applied := func(sp obsdb.Span) bool {
		return spanOutcome(sp) == string(obsdb.ApprovalDenied) || firstChat.IsZero() || sp.Start.Before(firstChat)
	}
	switch {
	case calls != "":
		out.Source = "resume_calls"
		for _, kv := range strings.Split(calls, ",") {
			if rest, ok := strings.CutPrefix(kv, "…+"); ok {
				out.More, _ = strconv.Atoi(rest)
				continue
			}
			id, kind, _ := strings.Cut(kv, "=")
			out.Calls = append(out.Calls, decidedCall{CallID: id, Outcome: kind})
		}
	case len(results.order) > 0:
		out.Source = "transcript"
		for _, id := range results.order {
			c := decidedCall{CallID: id, Outcome: string(obsdb.ApprovalUnclear), Derived: true}
			if sp, ok := byCall[id]; ok && applied(sp) {
				c.Outcome = spanOutcome(sp)
			}
			out.Calls = append(out.Calls, c)
		}
	default:
		out.Source = "spans"
		for _, sp := range step0 {
			if applied(sp) {
				out.Calls = append(out.Calls, decidedCall{CallID: attrString(sp.Attrs, "gen_ai.tool.call.id"), Outcome: spanOutcome(sp), Derived: true})
			}
		}
		if len(out.Calls) == 0 {
			out.Source = "none"
			out.Hole = string(obsdb.HoleNotRecorded)
		}
	}
	if len(out.Calls) > decisionsCap {
		out.More += len(out.Calls) - decisionsCap
		out.Calls = out.Calls[:decisionsCap]
	}
	for i := range out.Calls {
		c := &out.Calls[i]
		c.Name = names[c.CallID]
		res, hasRes := results.by[c.CallID]
		if sp, ok := byCall[c.CallID]; ok {
			c.Via = attrString(sp.Attrs, "weft.tool.approved_by")
			if obsdb.AttrTrue(sp.Attrs, "weft.tool.denied") && !sp.Start.IsZero() {
				at := sp.Start.UTC()
				c.At = &at
			}
		}
		switch {
		case c.Outcome == string(obsdb.ApprovalResolved) && hasRes:
			c.Result = res
		case c.Outcome == string(obsdb.ApprovalResolved):
			c.ResultBadge = string(obsdb.HoleNotRecorded)
		case c.Outcome == string(obsdb.ApprovalDenied) && hasRes:
			c.Reason = strings.TrimPrefix(strings.TrimPrefix(res, denied), ": ")
		case c.Outcome == string(obsdb.ApprovalDenied):
			c.ReasonBadge = string(obsdb.HoleNotRecorded)
		}
	}
	return out
}

// spanOutcome is how the span of a call a resume was given says it was
// decided.
func spanOutcome(sp obsdb.Span) string {
	if obsdb.AttrTrue(sp.Attrs, "weft.tool.denied") {
		return string(obsdb.ApprovalDenied)
	}
	return string(obsdb.ApprovalApproved)
}

// preStepSet is a resume's pre-step results in call order.
type preStepSet struct {
	order []string
	by    map[string]string // the result's text
}

// preStepResults reads a resume's pre-step tool results — the step-0
// output batches holding tool messages before the model's first
// assistant message (the decided calls, weft's ADR 0007) — and every call's
// tool name the transcript names.
func preStepResults(batches []obsdb.TranscriptBatch) (preStepSet, map[string]string) {
	out := preStepSet{by: map[string]string{}}
	names := map[string]string{}
	type part struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		CallID  string `json:"call_id"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	type message struct {
		Role    string `json:"role"`
		Content []part `json:"content"`
	}
	done := false
	for _, b := range batches {
		var msgs []message
		if json.Unmarshal(b.Messages, &msgs) != nil {
			continue
		}
		for _, m := range msgs {
			for _, p := range m.Content {
				// An id may repeat: of the input's steps the last one asked
				// for the decided calls.
				if p.Type == "tool_call" && p.ID != "" && (b.Input || names[p.ID] == "") {
					names[p.ID] = p.Name
				}
			}
		}
		if b.Input || b.Step != 0 || done {
			continue
		}
		for _, m := range msgs {
			if m.Role != "tool" {
				done = true
				break
			}
			for _, p := range m.Content {
				if p.Type != "tool_result" || p.CallID == "" {
					continue
				}
				if _, seen := out.by[p.CallID]; !seen {
					out.order = append(out.order, p.CallID)
				}
				out.by[p.CallID] = p.Content
				if names[p.CallID] == "" {
					names[p.CallID] = p.Name
				}
			}
		}
	}
	return out, names
}

// attrString reads a string attribute, "" when absent or not a string.
func attrString(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}
