package obsdb

import "time"

// FamilyQuery names one of the agents that worked together: a session or
// a run.
type FamilyQuery struct {
	Session SessionKey
	Run     string
}

// MaxFamily is how many nodes Family answers with.
const MaxFamily = 200

// Family is the agents that worked together: from the topmost stored one
// that led to the one asked for, depth first, siblings by start. Of more
// than MaxFamily (More) it has the way down to the one asked for, then
// those nearest the first.
type Family struct {
	Nodes []FamilyNode
	More  bool
}

// FamilyNode is a session, or a run that is no turn of one: a nested run,
// or one of no session.
type FamilyNode struct {
	Parent int // the node whose call started it, -1 for the first
	// Session is set for a session, and Turns, whole in nothing but their
	// folded parts and their problems. Runs are a run's: the run, and
	// those that went on from it after it waited, each whole.
	Session SessionKey
	Turns   []Turn
	Runs    []RunRow
	Agent   string
	Status  TurnStatus // of a session
	Started time.Time
	// Finished is nil for a session that is not over, or of which nothing
	// says so. A run has its own.
	Finished *time.Time
	// Bill is what the node spent itself, without the nodes under it.
	Bill Bill
	// Prompt is what it was first asked, "" not recorded.
	Prompt string
	From   *FamilyCall // nil for the first node
}

// FamilyCall is the call that started a node.
type FamilyCall struct {
	// Turn is set when a turn of a session made the call.
	Turn string
	// Run is the run whose step it is, zero when the records do not say.
	Run RunRow
	// Step is the turn's when there is one, else the run's own; -1 when
	// the records do not say.
	Step int
	Call string // "" not recorded
	// Next is the run of a session's next step, whose input holds what
	// the call answered. "" for none.
	Next string
}
