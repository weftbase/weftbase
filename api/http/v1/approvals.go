package v1

import (
	"errors"
	"maps"
	"net/http"
	"strconv"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// Approvals: every call a run parked on is one
// approval of the run ledger. The inbox lists them (pending first), a
// decision binds to the arguments its decider saw (args_sha256), and
// the run resumes once every approval of it is decided.

// approvalRoutes are the approval operations.
func (s *Server) approvalRoutes() []Route {
	return []Route{
		{"GET", "/v1/approvals", authz.ApprovalsRead, s.serveApprovals},
		{"GET", "/v1/approvals/{id}", authz.ApprovalsRead, withID("id", s.serveApproval)},
		{"POST", "/v1/approvals/{id}/decision", authz.ApprovalsDecide, withID("id", s.serveApprovalDecision)},
	}
}

// approvalError maps the approval errors onto their codes; the rest are
// the control surface's.
func approvalError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, sessions.ErrArgsChanged):
		writeError(w, r, http.StatusConflict, "args_changed", err.Error())
	case errors.Is(err, sessions.ErrNotPending):
		writeError(w, r, http.StatusConflict, "not_pending", err.Error())
	default:
		controlError(w, r, err)
	}
}

// serveApprovals is GET /v1/approvals: pending first (what expires first,
// then the oldest request), then decided (newest decision first). status is pending,
// decided, or one status (approved, denied, resolved, expired,
// cancelled); agent, tool and run narrow; limit (100, at most 500) and
// offset page. include=app adds the calls the apps' own sessions wait on,
// on the first page.
func (s *Server) serveApprovals(w http.ResponseWriter, r *http.Request) {
	if !s.needLedger(w, r) {
		return
	}
	q := r.URL.Query()
	aq := sessions.ApprovalQuery{Status: q.Get("status"), Agent: q.Get("agent"), Tool: q.Get("tool"), RunID: q.Get("run")}
	switch aq.Status {
	case "", "pending", "decided", sessions.ApprovalApproved, sessions.ApprovalDenied, sessions.ApprovalResolved,
		sessions.ApprovalExpired, sessions.ApprovalCancelled:
	default:
		badRequest(w, r, "status is pending, decided, approved, denied, resolved, expired or cancelled")
		return
	}
	for name, dst := range map[string]*int{"limit": &aq.Limit, "offset": &aq.Offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				badRequest(w, r, name+" is a non-negative integer")
				return
			}
			*dst = n
		}
	}
	_, sc, _ := authz.From(r.Context())
	switch q.Get("include") {
	case "":
	case "app":
		if !sc.ProjectLevel() {
			writeError(w, r, http.StatusForbidden, "forbidden",
				"include=app needs a project's credential: the trace store does not say whose an app's session is")
			return
		}
	default:
		badRequest(w, r, "include is app")
		return
	}
	page, err := s.ledger.Approvals(r.Context(), sc, aq)
	if err != nil {
		approvalError(w, r, err)
		return
	}
	ctl := s.control(r)
	out := approvalsPage{Approvals: ctl.approvalDocs(page.Approvals), Total: page.Total, Pending: page.Pending, NextOffset: page.NextOffset}
	if q.Get("include") == "app" && aq.Offset == 0 {
		open := obsdb.OpenWaitPage{}
		if aq.RunID == "" && (aq.Status == "" || aq.Status == sessions.ApprovalPending) {
			open, err = s.db.OpenWaits(r.Context(), obsdb.OpenWaitQuery{Agent: aq.Agent, Tool: aq.Tool, Limit: appWaitsMax})
			if err != nil {
				dbError(w, r, "app waits", "", err)
				return
			}
		}
		waits := make([]appWait, len(open.Waits))
		for i, o := range open.Waits {
			waits[i] = appWait{SessionID: o.Session.ID, Namespace: o.Session.Namespace, TurnKey: o.Turn, Position: o.Position,
				Agent: o.Agent, Service: o.Service, Wait: heldOf(o.Approval)}
			ctl.redactHeld(&waits[i].Wait)
		}
		out.AppWaits, out.AppWaitsMore = &waits, open.More
	}
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, out)
}

// approvalDoc is an approval on the wire: the ledger's record, with its
// AgentVersion as run rows carry it (id, number, the labels it holds
// now).
type approvalDoc struct {
	sessions.Approval
	AgentVersion versionRef `json:"agent_version"`
	// ActorName is the name of the key that decided, when the caller's
	// scope covers that key.
	ActorName string `json:"actor_name,omitempty"`
}

type approvalsPage struct {
	Approvals  []approvalDoc `json:"approvals"`
	Total      int           `json:"total"`
	Pending    int           `json:"pending"`
	NextOffset *int          `json:"next_offset"`
	// AppWaits is a list of its own: it is of the trace store, and
	// neither total counts it.
	AppWaits     *[]appWait `json:"app_waits,omitempty"`
	AppWaitsMore bool       `json:"app_waits_more,omitempty"`
}

// appWait is a call that waits in an app's own session.
type appWait struct {
	SessionID string   `json:"session_id"`
	Namespace string   `json:"namespace,omitempty"`
	TurnKey   string   `json:"turn_key"`
	Position  int      `json:"position"`
	Agent     string   `json:"agent"`
	Service   string   `json:"service,omitempty"`
	Wait      heldCall `json:"wait"`
}

const appWaitsMax = 100

func (c *control) approval(a sessions.Approval) approvalDoc {
	return c.approvalDocs([]sessions.Approval{a})[0]
}

func (c *control) approvalDocs(as []sessions.Approval) []approvalDoc {
	c.nameKeys(as)
	out := make([]approvalDoc, len(as))
	for i, a := range as {
		out[i] = approvalDoc{Approval: a, AgentVersion: *c.versionRef(a.Agent, a.AgentVersion)}
		if a.Actor != nil && a.Actor.Kind == string(authz.Key) {
			out[i].ActorName = c.keyNames[a.Actor.ID]
		}
	}
	return out
}

// nameKeys reads the names of the keys that decided the approvals, those
// not asked for yet, in one read.
func (c *control) nameKeys(as []sessions.Approval) {
	var ask []string
	for _, a := range as {
		if a.Actor == nil || a.Actor.Kind != string(authz.Key) {
			continue
		}
		if _, ok := c.keyNames[a.Actor.ID]; !ok {
			c.keyNames[a.Actor.ID] = ""
			ask = append(ask, a.Actor.ID)
		}
	}
	if len(ask) == 0 || c.s.keys == nil || !c.controlled() || c.err != nil {
		return
	}
	names, err := c.s.keys.Names(c.ctx, c.sc, ask)
	c.fail(err)
	maps.Copy(c.keyNames, names)
}

// serveApproval is GET /v1/approvals/{id}: the approval and its context.
func (s *Server) serveApproval(w http.ResponseWriter, r *http.Request, id string) {
	if !s.needLedger(w, r) {
		return
	}
	_, sc, _ := authz.From(r.Context())
	a, err := s.ledger.Approval(r.Context(), sc, id)
	if err != nil {
		approvalError(w, r, err)
		return
	}
	ctl := s.control(r)
	out := approvalDetail{approvalDoc: ctl.approval(a)}
	if ctl.unavailable(w, r) {
		return
	}
	within, err := s.withinApproval(r, a)
	if err != nil {
		approvalError(w, r, err)
		return
	}
	ctl = s.control(within)
	if out.Context, err = s.approvalContext(ctl, a, sc.ProjectLevel()); err != nil {
		dbError(w, r, "context of approval", id, err)
		return
	}
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, out)
}

// serveApprovalDecision is POST /v1/approvals/{id}/decision: approve,
// deny, or resolve (content is the result the model reads; the tool
// does not run), bound to the arguments by args_sha256 (409 args_changed on
// another hash). 200 with the approval; resumed_by names the run that
// continues the parked one once this was its last pending approval. The
// same answer from the same caller again is a no-op (200); any other one
// on a decided approval is 409 not_pending.
func (s *Server) serveApprovalDecision(w http.ResponseWriter, r *http.Request, id string) {
	if !s.needLedger(w, r) {
		return
	}
	var body struct {
		Decision   string `json:"decision"`
		Reason     string `json:"reason"`
		Content    string `json:"content"`
		ArgsSHA256 string `json:"args_sha256"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	_, sc, _ := authz.From(r.Context())
	a, err := s.ledger.Decide(r.Context(), sc, actor(r), id, body.Decision, body.Reason, body.Content, body.ArgsSHA256)
	if err != nil {
		approvalError(w, r, err)
		return
	}
	// The decision counts, so it is a 200 with what can be read of the
	// names and labels around it.
	writeJSON(w, r, http.StatusOK, s.control(r).approval(a))
}
