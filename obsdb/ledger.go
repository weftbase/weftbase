package obsdb

import (
	"cmp"
	"context"
	"time"
)

// A server that starts runs itself keeps a ledger of them. A run it
// started is in both places: here is what it did, there what became of
// it — also when nothing of it was ever stored (queued, canceled before
// it began, lost with its worker). Under WithLedger the reads of
// sessions and turns take the ledger's word per turn before anything is
// counted, filtered or paged, so that no reader joins the two itself.

// Ledger is the runs a server started, as the reads of sessions need
// them. Its sessions are those of no namespace.
type Ledger interface {
	// Sessions are the sessions holding a run q keeps, each with when
	// the ledger last changed one of those runs, in any order.
	Sessions(ctx context.Context, q LedgerQuery) ([]SessionSeen, error)
	// Runs are every run of the sessions, in the order they were
	// started.
	Runs(ctx context.Context, sessions []string) ([]LedgerRun, error)
	// Prompts are the prompts of the runs that have one.
	Prompts(ctx context.Context, runs []string) (map[string]string, error)
}

// LedgerQuery keeps the runs of one agent ("" any) that carry every
// pair.
type LedgerQuery struct {
	Agent string
	Meta  map[string]string
}

// SessionSeen is a session and when it was last heard of.
type SessionSeen struct {
	SessionKey
	LastSeen time.Time
}

// LedgerRun is one run as the ledger has it.
type LedgerRun struct {
	ID, Session string
	// Chain is the run that started the turn: ID itself unless the run
	// resumes another.
	Chain   string
	Agent   string
	Turn    int
	Meta    map[string]string
	Status  TurnStatus
	Waiting *Waiting // set with TurnWaiting
	// Err and ErrorType are a failed run's, as a RunRow has them.
	Err, ErrorType string
	// Started is when the ledger took the run in, LastSeen when it last
	// changed it.
	Started, LastSeen time.Time
	// Swept is a run whose chain was over before what the store still has:
	// it makes no turn that nothing is stored of.
	Swept bool
}

// Settle gives r, the stored row of the run or as much as the ledger
// alone can say, the failure or the cancel that its trace stops short of,
// and the reason of a cancel, of which a trace says only that it came. Its
// usage stays what its steps recorded.
func (l LedgerRun) Settle(r *RunRow) {
	open := r.Status != StatusSucceeded && r.Status != StatusFailed
	switch {
	case l.Status == TurnFailed && open:
		r.Status, r.ErrorType, r.Err = StatusFailed, cmp.Or(r.ErrorType, l.ErrorType), cmp.Or(r.Err, l.Err)
	case l.Status == TurnCancelled && (open || r.ErrorType == ErrorTypeCancelled):
		r.Status, r.ErrorType, r.Err = StatusFailed, ErrorTypeCancelled, cmp.Or(l.Err, r.Err)
	}
}

type ledgerKey struct{}

// WithLedger is ctx for reads that take l's word; nil takes it off.
func WithLedger(ctx context.Context, l Ledger) context.Context {
	return context.WithValue(ctx, ledgerKey{}, l)
}

// LedgerOf is ctx's ledger, nil without one.
func LedgerOf(ctx context.Context) Ledger {
	l, _ := ctx.Value(ledgerKey{}).(Ledger)
	return l
}
