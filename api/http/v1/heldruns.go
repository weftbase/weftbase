package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/tenant"
)

// errLedger marks a trace-store read that failed on the ledger: 503, as
// every control-store read that fails.
var errLedger = errors.New("the control store could not be read")

// heldRuns is the run ledger as the reads of sessions and turns take it
// (obsdb.Ledger), for one caller's scope.
type heldRuns struct {
	ledger *sessions.Ledger
	sc     tenant.Scope
	// since is where the trace retention stands: a turn that was over
	// before it is one the sweeper took, and does not come back as a turn
	// nothing is stored of. Zero without retention.
	since time.Time
}

// withLedger gives the request's reads the ledger's word.
func (s *Server) withLedger(r *http.Request) *http.Request {
	_, sc, _ := authz.From(r.Context())
	if s.ledger == nil || sc.IsZero() {
		return r
	}
	return r.WithContext(obsdb.WithLedger(r.Context(), heldRuns{ledger: s.ledger, sc: sc, since: s.keptSince()}))
}

// keptSince is where the trace retention stands; zero without one.
func (s *Server) keptSince() time.Time {
	if s.retain <= 0 {
		return time.Time{}
	}
	return s.now().Add(-s.retain)
}

func (h heldRuns) Sessions(ctx context.Context, q obsdb.LedgerQuery) ([]obsdb.SessionSeen, error) {
	m, err := h.ledger.Sessions(ctx, h.sc, sessions.SessionQuery{Agent: q.Agent, Meta: q.Meta, Since: h.since})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLedger, err)
	}
	var out []obsdb.SessionSeen
	for id, at := range m {
		out = append(out, obsdb.SessionSeen{SessionKey: obsdb.SessionKey{ID: id}, LastSeen: at})
	}
	return out, nil
}

func (h heldRuns) Runs(ctx context.Context, ids []string) ([]obsdb.LedgerRun, error) {
	runs, err := h.ledger.RunsOf(ctx, h.sc, ids)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLedger, err)
	}
	last := map[string]sessions.Run{} // by chain
	for _, r := range runs {
		last[r.ChainID] = r
	}
	var out []obsdb.LedgerRun
	for _, r := range runs {
		if end := last[r.ChainID]; sessions.Terminal(end.Status) && end.UpdatedAt.Before(h.since) {
			continue
		}
		out = append(out, heldRun(r))
	}
	return out, nil
}

func heldRun(r sessions.Run) obsdb.LedgerRun {
	n, _ := strconv.Atoi(r.Metadata[sessions.MetaTurn])
	out := obsdb.LedgerRun{ID: r.ID, Session: r.Metadata[sessions.MetaSessionID], Chain: r.ChainID, Agent: r.Agent, Turn: n,
		Meta: r.Metadata, Status: obsdb.TurnStatus(runStatus(nil, &r)), Waiting: ledgerWaiting(r), Err: r.Error, Started: r.CreatedAt, LastSeen: r.UpdatedAt}
	if r.Lost() {
		out.ErrorType = sessions.ErrWorkerLost
	}
	return out
}

func (h heldRuns) Prompts(ctx context.Context, ids []string) (map[string]string, error) {
	runs, err := h.ledger.ByID(ctx, h.sc, ids)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLedger, err)
	}
	out := map[string]string{}
	for _, id := range ids {
		if in := runs[id].Input; in != nil {
			out[id] = inputText(*in)
		}
	}
	return out, nil
}

// ledgerWaiting is what a parked run waits for, as the ledger has it.
func ledgerWaiting(lr sessions.Run) *obsdb.Waiting {
	if lr.Status != sessions.StatusParked || lr.ParkedAt == nil || lr.ResumedBy != "" {
		return nil
	}
	w := &obsdb.Waiting{Count: len(lr.Pending), Oldest: *lr.ParkedAt}
	if lr.ApprovalsExpireAt != nil {
		w.Expires = *lr.ApprovalsExpireAt
	}
	return w
}
