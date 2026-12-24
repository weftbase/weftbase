package obsdb

import "time"

// An Approval is one call of a weft session that a person, a rule or a
// grant was asked about, and what came of it: one per approval.request
// record, an edit's new one included, and one per call a session grant
// decided with no request. The fold of a session's turns
// (obsdb/internal/turns) is the one place that says how it stands; a
// run the ledger holds has its approvals there instead (LedgerRun).
type Approval struct {
	// ID is weft's wait id, "" for a call a grant decided alone.
	ID     string
	CallID string
	Tool   string // "" not recorded
	// ArgsSHA256 is the hash of the arguments the decision binds. The
	// record has no arguments: the step's answer holds what the model
	// asked for, and nothing holds the ones an edit put in their place.
	ArgsSHA256 string
	Revises    string // the ID an edit closed to open this one
	// Session is the session whose call it is. In a parent's turn it is
	// the subagent session one of the turn's calls started, and Subagent
	// that call's id; "" for the turn's own.
	Session  SessionKey
	Subagent string
	// Run and Step are the turn's step that asked for the call (for a
	// subagent's, the call that started it): "" and -1 when the records do
	// not say.
	Run  string
	Step int

	State     ApprovalState
	Requested time.Time // zero for a call a grant decided alone
	Expires   time.Time // zero: not recorded
	Closed    time.Time // zero while it waits, and when no record says when
	// Needed is how many approvers must approve (0 for a call a grant
	// decided alone), Approved how many were counted.
	Needed, Approved int
	Decisions        []ApprovalDecision // oldest first, those not applied included
}

// ApprovalState is how an approval stands.
type ApprovalState string

const (
	ApprovalWaiting      ApprovalState = "waiting"
	ApprovalApproved     ApprovalState = "approved"
	ApprovalDenied       ApprovalState = "denied"
	ApprovalEdited       ApprovalState = "edited"        // the approval that Revises it goes on with the new arguments
	ApprovalResolved     ApprovalState = "resolved"      // answered with a result, the tool did not run
	ApprovalResolveError ApprovalState = "resolve_error" // answered with an error, the tool did not run
	ApprovalExpired      ApprovalState = "expired"
	ApprovalEnded        ApprovalState = "ended"        // its turn was interrupted, rolled back, canceled or passed
	ApprovalNoDecision   ApprovalState = "no_decision"  // its time is over, or its turn went on, and no decision is recorded
	ApprovalUnclear      ApprovalState = "not_recorded" // a grant decided it, and no record says which way
)

// ApprovalDecision is one answer to an approval. Outcome is weft's word
// (approve, deny, edit, resolve, resolve_error, expired, canceled) or,
// for a rule that gave no verdict, declined, timeout or panic; "" for a
// grant whose record does not say.
type ApprovalDecision struct {
	Outcome string
	Via     string // user, signed, rule, grant, deadline, cancel, tool_changed
	KeyID   string // of a signed one
	GrantID string // of a grant's
	// Applied is false for an answer that was kept as evidence alone;
	// Refused is weft's code for why, "" when it was no answer at all
	// (a rule without a verdict).
	Applied bool
	Refused string
	Always  bool // the approver also granted the calls to come
	// EditedArgsSHA256 is the hash of an edit's arguments: they are not
	// recorded.
	EditedArgsSHA256 string
	At               time.Time
	// Content is whether the record carried content: without it Who,
	// Reason and Result say nothing. Result is what a resolve gave in
	// place of the tool's answer.
	Content             bool
	Who, Reason, Result string
}

// OpenWaitQuery is what OpenWaits lists: the calls of the turns an agent
// began, and of a tool; "" is any. Limit is how many, at least 1.
type OpenWaitQuery struct {
	Agent, Tool string
	Limit       int
}

// OpenWait is a call a session waits on now that its app alone answers:
// one of the session's own, no subagent's and none of a run the ledger
// holds.
type OpenWait struct {
	Approval
	Turn     string // the turn's Key
	Position int
	Agent    string // the one that began the turn
	Service  string // of the session's first run
}

// OpenWaitPage is the first of them: what expires first, those that never
// do last, then the oldest. More is whether there are others.
type OpenWaitPage struct {
	Waits []OpenWait
	More  bool
}
