package v1

import (
	"errors"
	"net/http"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// Deletion (plan A7, §13.13): DELETE /v1/runs/{id} and
// DELETE /v1/sessions/{id}, like the kernel's retention sweeper, touch
// obsdb's tables only — a SQLite file that also holds thread's sessions
// keeps them byte-identical: the app's conversation store is the app's.

// Notes the two verbs answer with: what was deleted, said plainly.
const (
	deleteRunNote = "the run's observability rows (spans, records, app logs, search index) and its subagent children's " +
		"are deleted from weftbase's database, with the runs derived from stock spans under its tools"
	deleteSessionNote = "the session's observability rows (every run's spans, records, app logs, search index, " +
		"children included) are deleted from weftbase's database; the app's conversation store is untouched"
)

// deleteDoc is both verbs' 200 body.
type deleteDoc struct {
	Deleted   string `json:"deleted"` // "run" | "session"
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	// RunIDs are the runs removed: the run's whole chain (a parked run
	// and its resumes), or the session's runs. LedgerRuns and Approvals
	// count the control-store rows that went with them.
	RunIDs     []string `json:"run_ids,omitempty"`
	LedgerRuns int      `json:"ledger_runs"`
	Approvals  int      `json:"approvals"`
	Note       string   `json:"note"`
}

// serveDeleteRun answers DELETE /v1/runs/{id}: the run and its
// subagent children (run ids carry slashes: everything after
// /v1/runs/ is the id). A later read is 404. A live stream following
// the deleted run emits nothing more unless the app keeps writing to
// it; a later write starts a new run row under the same id.
//
// The whole logical run goes: every run of its chain (a parked run and
// what resumed it), their subagent children, the ledger rows and the
// approval records. The ledger goes first, in one transaction that
// refuses a run the platform still has in hand — queued, running,
// waiting on a person (409 run_active: cancel first) — and writes the
// audited run.deleted (a run only the trace store knows is audited
// too); the trace store's rows after it. A retry of a delete the trace
// store failed finds the ledger done and finishes.
func (s *Server) serveDeleteRun(w http.ResponseWriter, r *http.Request, id string) {
	ctl := s.control(r)
	cost := s.coster(r.Context())
	of, ok := ctl.read(cost, id)
	ids := []string{id}
	if ok {
		if ch := ctl.chain(cost, of); ch != nil {
			ids = ids[:0]
			for _, m := range ch.Runs {
				ids = append(ids, m.ID)
			}
		}
	}
	if ctl.unavailable(w, r) {
		return
	}
	if ok {
		ok = ctl.owns(ids)
		if ctl.unavailable(w, r) {
			return
		}
	}
	if !ok {
		notFound(w, r, "no run "+id)
		return
	}
	doc := deleteDoc{Deleted: "run", RunID: id, RunIDs: ids, Note: deleteRunNote}
	if ctl.controlled() {
		all, runs, approvals, err := s.ledger.Delete(r.Context(), ctl.sc, actor(r), ids)
		if !deleteRefused(w, r, err) {
			return
		}
		ids = all
		doc.RunIDs, doc.LedgerRuns, doc.Approvals = ids, runs, approvals
	}
	for _, run := range ids {
		if err := s.db.DeleteRun(r.Context(), run); err != nil && !errors.Is(err, obsdb.ErrNotFound) {
			deleteError(w, r, "run", run, err)
			return
		}
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// owns is whether every one of ids is the caller's to delete. The trace
// store is not tenant-scoped yet and cannot tell; the ledger can: a run
// it holds is its tenant's, and so is that run's subagent child. What the
// ledger does not hold (an app's own run) names no owner, and a tenant's
// key does not take it, its own half-done delete included. A project-level
// caller owns every tenant's runs. False is answered as for a run that
// does not exist. A ledger that cannot be read is c.err.
func (c *control) owns(ids []string) bool {
	if !c.controlled() || c.sc.ProjectLevel() {
		return true
	}
	roots := make([]string, len(ids))
	for i, id := range ids {
		roots[i] = sessions.RootRunID(id)
	}
	owners, err := c.s.ledger.Owners(c.ctx, c.sc, roots)
	if err != nil {
		c.fail(err)
		return false
	}
	for _, id := range roots {
		if owners[id] != c.sc.Tenant() {
			return false
		}
	}
	return true
}

// deleteRefused answers a failed ledger delete; true when it did not
// fail.
func deleteRefused(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, sessions.ErrActive):
		writeError(w, r, http.StatusConflict, "run_active", err.Error()+": cancel it (POST /v1/runs/{id}/cancel) first")
	default:
		writeError(w, r, http.StatusServiceUnavailable, "unavailable", "the control store could not delete: "+err.Error())
	}
	return false
}

// serveDeleteSession answers DELETE /v1/sessions/{id}, in ?namespace=
// (absent: none): every run of the session, the queued ones no trace
// names yet included, ledger first (one transaction: refused with 409
// run_active while a run of it is in hand, so no turn admitted meanwhile
// is left half-deleted), then the trace store's rows, those no run
// stands for included. Audited session.deleted. The ledger's sessions
// are the empty namespace's: a delete in another touches none of them.
func (s *Server) serveDeleteSession(w http.ResponseWriter, r *http.Request, id string) {
	key := sessionOf(r, id)
	ctl := s.control(r)
	// The turns' own runs: what their tools started goes with them.
	var ids []string
	for q := (obsdb.TurnQuery{Session: key, Limit: 500}); ; {
		page, err := s.db.Turns(r.Context(), q)
		if err != nil && !errors.Is(err, obsdb.ErrNotFound) {
			deleteError(w, r, "session", id, err)
			return
		}
		for _, t := range page.Turns {
			for _, rr := range t.Runs {
				ids = append(ids, rr.ID)
			}
		}
		if q.Offset += len(page.Turns); len(page.Turns) == 0 || q.Offset >= page.Total {
			break
		}
	}
	owned := ctl.owns(ids)
	if ctl.unavailable(w, r) {
		return
	}
	if !owned {
		notFound(w, r, "no session "+key.String())
		return
	}
	doc := deleteDoc{Deleted: "session", SessionID: id, Namespace: key.Namespace, Note: deleteSessionNote}
	audited := false
	if ctl.controlled() && key.Namespace == "" {
		all, runs, approvals, err := s.ledger.DeleteSession(r.Context(), ctl.sc, actor(r), id, ids)
		if !deleteRefused(w, r, err) {
			return
		}
		ids, doc.LedgerRuns, doc.Approvals = all, runs, approvals
		audited = len(ids) > 0
	}
	if len(ids) == 0 && ctl.controlled() && !ctl.sc.ProjectLevel() {
		// Rows of no run name no owner the ledger could check (owns).
		notFound(w, r, "no session "+key.String())
		return
	}
	doc.RunIDs = ids
	switch err := s.db.DeleteSession(r.Context(), key); {
	case errors.Is(err, obsdb.ErrNotFound):
		if len(ids) == 0 {
			notFound(w, r, "no session "+key.String())
			return
		}
	case err != nil:
		deleteError(w, r, "session", id, err)
		return
	}
	if ctl.controlled() && !audited {
		// Only the trace store knew it: another namespace's session, or
		// one with no run.
		if !deleteRefused(w, r, s.ledger.TraceSessionDeleted(r.Context(), ctl.sc, actor(r), key.Namespace, id, ids)) {
			return
		}
	}
	writeJSON(w, r, http.StatusOK, doc)
}

func deleteError(w http.ResponseWriter, r *http.Request, noun, id string, err error) {
	if errors.Is(err, obsdb.ErrNotFound) {
		notFound(w, r, "no "+noun+" "+id)
		return
	}
	writeError(w, r, http.StatusInternalServerError, "internal", "delete "+noun+" "+id+": "+err.Error())
}
