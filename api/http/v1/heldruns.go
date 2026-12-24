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
	s  *Server
	sc tenant.Scope
}

// withLedger gives the request's reads the ledger's word.
func (s *Server) withLedger(r *http.Request) *http.Request {
	_, sc, _ := authz.From(r.Context())
	if s.ledger == nil || sc.IsZero() {
		return r
	}
	return r.WithContext(obsdb.WithLedger(r.Context(), heldRuns{s, sc}))
}

// ledgerLag is how much later than a run's trace the ledger may hear that
// it ended: a worker that is silent for longer is lost (worker/hub).
const ledgerLag = 10 * time.Minute

// keptSince is how far back the traces go, in the ledger's time: a run
// that was over before is one whose trace was deleted, not one that left
// none. Zero when nothing was.
func (s *Server) keptSince(ctx context.Context) (time.Time, error) {
	since, err := s.db.KeptSince(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if own := s.now().Add(-s.retain); s.retain > 0 && own.After(since) {
		since = own
	}
	if since.IsZero() {
		return since, nil
	}
	return since.Add(ledgerLag), nil
}

// swept is whether the chain that ends with end was over before since.
func swept(end sessions.Run, since time.Time) bool {
	return sessions.Terminal(end.Status) && end.LastHeard().Before(since)
}

func (h heldRuns) Sessions(ctx context.Context, q obsdb.LedgerQuery) ([]obsdb.SessionSeen, error) {
	since, err := h.s.keptSince(ctx)
	if err != nil {
		return nil, err
	}
	m, err := h.s.ledger.Sessions(ctx, h.sc, sessions.SessionQuery{Agent: q.Agent, Meta: q.Meta, Since: since})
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
	runs, err := h.s.ledger.RunsOf(ctx, h.sc, ids)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLedger, err)
	}
	if len(runs) == 0 {
		return nil, nil
	}
	since, err := h.s.keptSince(ctx)
	if err != nil {
		return nil, err
	}
	last := map[string]sessions.Run{} // by chain
	for _, r := range runs {
		last[r.ChainID] = r
	}
	out := make([]obsdb.LedgerRun, len(runs))
	for i, r := range runs {
		out[i] = heldRun(r)
		out[i].Swept = swept(last[r.ChainID], since)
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
	runs, err := h.s.ledger.ByID(ctx, h.sc, ids)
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
