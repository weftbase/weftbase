package obsdb

import (
	"time"

	"github.com/weftbase/weft/core"
)

// A turn is one exchange of a session: what one message started. It has
// zero or more runs:
//
//   - in a weft session one run per model step, a canceled attempt of a
//     step included, all of one trace; a message that was dropped before
//     its turn began is a turn with no run;
//   - in a session that numbers its own turns (the ledger's, an app's)
//     the run that started the turn and the runs that resumed it;
//   - in a session with no turn numbers, one root run and its resumes.
//
// A turn the ledger holds (WithLedger) and nothing is stored of is a
// turn with no run too, until its first run is stored.
//
// A Subagent child and a Generate inside a tool are runs of the turn's
// tools: nested runs, never the turn's own.

// TurnStatus is how a turn stands: its last step's outcome, or what
// became of it since. A session's status is its newest turn's.
type TurnStatus string

const (
	TurnQueued      TurnStatus = "queued" // the ledger holds it, no worker has it yet
	TurnSucceeded   TurnStatus = "succeeded"
	TurnFailed      TurnStatus = "failed"
	TurnRunning     TurnStatus = "running"
	TurnInterrupted TurnStatus = "interrupted" // its run went silent (InterruptedAfter)
	TurnCancelled   TurnStatus = "cancelled"   // its context was canceled: no failure of the agent
	TurnEnded       TurnStatus = "ended"       // a later message ended it, or a later turn began
	TurnWaiting     TurnStatus = "waiting"     // a call waits for a person
	TurnUnknown     TurnStatus = "unknown"     // its last step asked for calls, and no record says what came after
	TurnDropped     TurnStatus = "dropped"     // its message was dropped: it never started
)

// Turn is one turn of a session.
type Turn struct {
	Session SessionKey
	// Key names the turn within its session, on every read: the turn's
	// trace in a weft session, else the trace or the id of the run that
	// started it. Number is weft.turn, 0 when the session numbers none;
	// a session deleted and started again has two turns of one number.
	// A turn only the ledger holds is named by its run there, and by the
	// id of any of its runs Turn finds it later too.
	Key    string
	Number int
	// Position is the turn's place in its session, from 1.
	Position int
	Status   TurnStatus
	// Runs are the turn's own runs in step order, attempts of one step
	// in the order they started. FirstStep is each one's place in the
	// turn: a resume goes on where the run it resumed stopped, -1 when
	// the run named no step. A turn may have 10,000: the first, the last
	// and those that stopped to wait (Pending) are whole; the others have
	// their identity and links, times, status, steps, what stopped them,
	// model, usage, metadata and problems.
	Runs []RunRow
	// Unseen are the turn's runs that the ledger holds and nothing is
	// stored of, oldest first: who they are and how they failed.
	Unseen []RunRow
	// LedgerRun is the turn's newest run in the ledger, "" when it holds
	// none: Status and Waiting are then that run's.
	LedgerRun string
	// Steps counts the steps that were begun: one per index, however many
	// attempts it took.
	Steps             int
	Started, LastSeen time.Time
	// Waiting is what the turn waits for, nil unless Status is
	// TurnWaiting.
	Waiting *Waiting
	// Approvals are the calls of the turn a decision was asked for, in
	// that order, and after them the open ones of the subagent sessions its
	// calls started. Empty for a turn the ledger holds.
	Approvals []Approval
	// Took is the turn's own time, from its first run's start to its
	// last's end without Waited: how long it waited for a person, as far
	// as its records and its resumes say, its subagents' waits included.
	// Took is nil until the turn is over, and when its end is not stored.
	Took   *time.Duration
	Waited time.Duration
	// Usage is what the turn's steps and their Subagent children spent,
	// a canceled attempt included; DelegatedUsage, apart, what the
	// subagent sessions the turn started spent. A Generate inside a tool
	// is in neither: GeneratedBill has it. Bill and DelegatedBill are
	// the two by model.
	Usage, DelegatedUsage              core.Usage
	Bill, DelegatedBill, GeneratedBill Bill
}

// Ends are the turn's first and last run: one when they are the same,
// none when none ran.
func (t Turn) Ends() []RunRow {
	if len(t.Runs) < 2 {
		return t.Runs
	}
	return []RunRow{t.Runs[0], t.Runs[len(t.Runs)-1]}
}

// Agent is the agent that began the turn, "" when no run is stored.
func (t Turn) Agent() string {
	if len(t.Runs) == 0 {
		return ""
	}
	return t.Runs[0].Agent
}

// Waiting is the calls of a turn that wait for a person: how many,
// since when the oldest does, and when the first of them expires (zero
// when none does).
type Waiting struct {
	Count           int
	Oldest, Expires time.Time
}

// TurnStep is one model step of a turn. Runs are the ids of the runs
// that tried it, oldest first; the last is the step's run, those before
// it were canceled and started again.
type TurnStep struct {
	Index int
	Runs  []string
}

// NestedRun is a run one of the turn's tools started: a Subagent child
// (ParentRunID) or a Generate inside a handler (CallerRunID), at any
// depth. Step is the turn's step whose call it ran under, -1 when the
// store cannot say.
type NestedRun struct {
	RunRow
	Step int
}

// TurnDetail is one turn with its steps, the runs its tools started, by
// start, and the compactions of the session filed under it, in the
// order they were made.
type TurnDetail struct {
	Turn
	Steps       []TurnStep
	Nested      []NestedRun
	Compactions []Compaction
}

// TurnQuery pages one session's turns in the order they began. Offset
// is how many turns to skip; Newest reads the last Limit turns instead,
// and At the page that holds the turn of that key (ErrNotFound when the
// session has none), whatever Offset says. Limit: 0 = 50, max 500. All
// reads every turn, whatever the others say, and none of its runs whole.
type TurnQuery struct {
	Session SessionKey
	Offset  int
	Limit   int
	Newest  bool
	At      string
	All     bool
}

// TurnPage is one Turns result: Session is the row of the session, Offset
// the first turn's place in it, Total how many turns it has.
type TurnPage struct {
	Session SessionRow
	Turns   []Turn
	Offset  int
	Total   int
}
