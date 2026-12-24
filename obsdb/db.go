package obsdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/weftbase/weft/core"
)

// DB is the observability database every backend implements (sqlite by
// default, clickhouse hosted). Implementations must be safe for
// concurrent use: writers are rare (the local sink's synchronous
// processors), readers many (the server's read paths).
type DB interface {
	// Write stores one batch, idempotent on (run, record kind, pos)
	// and (trace, span): a retried transport's duplicate is a no-op.
	// Deltas are counted, never stored; heartbeats are never stored —
	// they only move the run's last-seen (DeriveStatus's clock).
	Write(ctx context.Context, b Batch) error

	Runs(ctx context.Context, q RunQuery) (RunPage, error)
	// Outcomes are the runs q keeps (its Before, BeforeID, Limit and
	// Oldest not read) that started from since on and before until,
	// newest first, at most limit, each with what counting them asks for
	// and no more: ID, ParentRunID (as recorded), Agent, Status,
	// ErrorType, Pending, ResumedBy, Started, Finished, LastSeen and
	// WorkedBefore.
	Outcomes(ctx context.Context, q RunQuery, since, until time.Time, limit int) ([]RunRow, error)
	Run(ctx context.Context, id string) (RunDetail, error) // ErrNotFound
	// Events pages a run's durable events in position order. after is
	// exclusive — pass -1 to read from the start (0 would skip position
	// 0, the run_start) and EventPage.NextAfter to continue. limit: 0 =
	// 100, max 1000.
	Events(ctx context.Context, runID string, after int64, limit int) (EventPage, error)
	// Transcript returns the messages bodies in index order, one per
	// growth messages record (a compaction view, weft's ADR 0028 §8, is not
	// transcript: see Compactions), read through DedupTranscript — so
	// they concatenate to the transcript the run held.
	Transcript(ctx context.Context, runID string) ([]json.RawMessage, error)
	// TranscriptBatches is Transcript with what each messages record
	// stored beside its body: its index, the step it joined
	// (weft.step.index, -1 when the record carried none) and whether
	// it is the run's input (weft.messages.input). The bodies are
	// Transcript's, through DedupTranscript, one per record.
	TranscriptBatches(ctx context.Context, runID string) ([]TranscriptBatch, error)
	// Transcripts is TranscriptBatches of several runs in one read, by
	// run; a run with no batch, or unknown, is absent. The input batch is
	// left out but for the runs of inputs: it holds the whole conversation
	// so far, and a turn's runs each have one.
	Transcripts(ctx context.Context, runs, inputs []string) (map[string][]TranscriptBatch, error)
	// StepRecords are the records of some steps of several runs, by run,
	// without the rest of either: a run or a turn may have 10,000. One
	// range per run; a run with no record of its steps, or unknown, is
	// absent.
	StepRecords(ctx context.Context, steps []RunSteps) (map[string]StepRecords, error)
	// IssueRecords is what the runs' issues are read from, by run: the
	// spans SpanIssues needs, a session's calls included, and the
	// tool_finish of each call that answered an error. A run with neither,
	// or unknown, is absent.
	IssueRecords(ctx context.Context, runs []string) (map[string]StepRecords, error)
	// Steered are the steered events of several runs, by run and in
	// order: the messages a running run was given. A run with none, or
	// unknown, is absent.
	Steered(ctx context.Context, runs []string) (map[string][]PosEvent, error)
	// Compactions returns the compactions a run's records name (weft's ADR
	// 0028 §8): every run-scope view in index order, then the session
	// markers thread filed under the run's turn, in emission order — what a reader needs to draw the compaction and
	// rebuild a request's messages. Transcript and TranscriptBatches
	// never include a view: the plain transcript is growth records
	// only. A messages record with an unknown weft.messages.reason is
	// an error. ErrNotFound for an unknown run; empty, not an error,
	// for a run that never compacted.
	Compactions(ctx context.Context, runID string) ([]Compaction, error)

	// The request record (weft's ADR 0028). Requests pages a run's request
	// records in index order, one per model-call attempt
	// (RequestQuery). Prompt and Tools return the run's prompt or tools
	// record of one hash: ErrNotFound when the run holds none, as a
	// *HoleError when the reason is known (not_recorded, stripped,
	// gap — ExplainMissing). Catalogs returns every tools record of the
	// run, one per hash, in index order; a content-off run has none.
	// All four answer ErrNotFound for an unknown run.
	Requests(ctx context.Context, runID string, q RequestQuery) ([]RequestRecord, error)
	Prompt(ctx context.Context, runID, hash string) (PromptRecord, error)
	Tools(ctx context.Context, runID, hash string) (ToolsRecord, error)
	Catalogs(ctx context.Context, runID string) ([]ToolsRecord, error)
	RunSpans(ctx context.Context, runID string) ([]Span, error)
	// OtherLogs pages a run's app log records — the non-weft records
	// the writers store beside weft's (other_logs on SQLite, otel_logs
	// on ClickHouse), attributed to the run through the spans they were
	// emitted under — in time order (LogQuery, ReadOtherLogs), with
	// what the read could not show (LogPage: partial while running,
	// lines under a never-stored span, the candidate cap).
	// ErrNotFound for an unknown run; empty Logs, not nil, for a run
	// with no app logs; a *HoleError (Kind "logs", HoleNotRecorded) for
	// a finished run with no span to attribute them through.
	OtherLogs(ctx context.Context, runID string, q LogQuery) (LogPage, error)
	// CountLogs counts a run's app log records at or above minSeverity
	// (an OTLP severity number; 13 is WARN) with OtherLogs'
	// attribution, in one scan the backend narrows by severity
	// (CountOtherLogs): the run document's log_warn / log_error without
	// paging every line's body. Capped past MaxLogCandidates such lines
	// (the counts are floors). OtherLogs' errors.
	CountLogs(ctx context.Context, runID string, minSeverity int) (LogCounts, error)
	Trace(ctx context.Context, traceID string) ([]Span, error) // empty, not an error, for an unknown trace
	// Traces lists traces — weft and non-weft alike, one row per trace
	// id the spans table holds — newest first (TraceQuery, TracePage):
	// the row is computed from the trace's spans alone, so a trace
	// whose root never arrived is listed with Root nil.
	Traces(ctx context.Context, q TraceQuery) (TracePage, error)

	Sessions(ctx context.Context, q SessionQuery) (SessionPage, error)
	Session(ctx context.Context, key SessionKey) (SessionRow, error) // ErrNotFound
	// Turns pages a session's turns, oldest first (TurnQuery), each with
	// its own runs. ErrNotFound for an unknown session.
	Turns(ctx context.Context, q TurnQuery) (TurnPage, error)
	// Turn is one turn of a session by its Key, with its steps, nested
	// runs and compactions. ErrNotFound for an unknown session or turn.
	Turn(ctx context.Context, session SessionKey, turn string) (TurnDetail, error)
	// OpenWaits are the calls of every session that wait for a person.
	OpenWaits(ctx context.Context, q OpenWaitQuery) (OpenWaitPage, error)
	// Family is the agents that worked together with a session or a run.
	// ErrNotFound when neither is stored.
	Family(ctx context.Context, q FamilyQuery) (Family, error)
	ResolvePublicID(ctx context.Context, publicID string) (SessionKey, error)

	// Deletion and retention. Every one touches the
	// observability tables alone — never another module's tables
	// sharing the file (thread's sessions in one SQLite file stay
	// byte-identical).
	//
	// DeleteRun removes a run and its subagent children — every run
	// whose ParentRunID chain reaches id — with everything stored under
	// them: records (deltas kept by KeepDeltas included), the search
	// index rows, the spans named by DeletedSpans and the app log
	// records emitted under those spans.
	// The derived run of a stock agent under the run's tool goes too
	// (weft's record contract §9): it is no child of the run — the
	// derivation stops at weft spans — but its root is among the spans
	// deleted, and its row would otherwise outlive every span it was
	// derived from (StockRunsOf).
	// With the last run of a session goes the rest of it, as DeleteSession
	// does.
	// ErrNotFound for an unknown id.
	// A run still being written is deleted as it stands: a later write
	// for it starts a new run row from what that write carries.
	DeleteRun(ctx context.Context, id string) error
	// DeleteSession removes everything stored of one session: its runs
	// as DeleteRun does, children included, its thread records and
	// compaction markers, and the spans and records of it no run row
	// stands for (a call answered by a later wake, whose span names a
	// step and no run) with the app log records under them. Another
	// session is never touched: not one of the same id in another
	// namespace, not a fork that shares a turn id, not a subagent child
	// (a session of its own). Stored agent configurations (ManifestStore)
	// are shared content and stay. The app's own conversation store is
	// not obsdb's and is never touched. ErrNotFound when nothing carries
	// the key.
	// What arrives of the session after the delete is stored as it
	// comes, as after DeleteRun: a late run is a session of what that
	// batch carries, and a late call span or thread record alone lists
	// no session. A second DeleteSession removes either.
	DeleteSession(ctx context.Context, key SessionKey) error
	// Sweep deletes, as DeleteRun does, the runs whose LastSeen is
	// before the cutoff and whose status is not running (succeeded,
	// failed or interrupted — a run silent past InterruptedAfter is
	// interrupted, so it counts as not running and is swept). A run goes
	// with its whole group or not at all: a turn's steps and what their
	// calls started, a run's tree, the runs that resume one another; one
	// that is younger or running keeps the rest. What waits for a person
	// is kept however old: a parked run none resumed, and every run of a
	// session that waits (SessionRow.Waiting) or whose subagent does. A run
	// canceled while it waited leaves no record of that: over tells which of
	// the parked runs it is given wait no more (nil: as they are stored). It
	// works in passes of at most SweepBatch groups, so a large backlog
	// never holds the writer for the whole sweep; ctx is checked between
	// passes. It returns how many runs it deleted, children and the
	// derived runs DeleteRun takes beside them counted, over every pass —
	// on an error, the passes before it stay deleted. What no run row
	// stands for (DeleteSession) goes by its own time: a call's spans once
	// the newest is older than the cutoff and its turn has no run, a
	// session's thread records once their turn is and no run of it is
	// left.
	Sweep(ctx context.Context, before time.Time, over func(ctx context.Context, parked []string) ([]string, error)) (int, error)
	// KeptSince is how far back the store was cleaned: a run that was over
	// and last heard of before it is no longer here, but for one a sweep
	// kept with its group. It is the latest cutoff of a Sweep, one that was
	// broken off included, or, when later, where the backend's own time to
	// live stands; zero when nothing was cleaned.
	KeptSince(ctx context.Context) (time.Time, error)
	// Vacuum gives the space deletions freed back: SQLite runs VACUUM
	// (the whole file is rewritten, other modules' tables with their
	// contents unchanged); ClickHouse runs OPTIMIZE TABLE … FINAL on
	// the tables deletions mutate, which merges every part — an
	// operator's command, heavy on a large database.
	Vacuum(ctx context.Context) error

	Close() error
}

// TranscriptBatch is one messages record as stored (weft's ADR 0028 §8):
// readers place a batch by its Step, never by its neighbours. Step is
// -1 when the record carried no weft.step.index — a ClickHouse row
// written before migration 0004, or a producer that never stamped it;
// a reader that places such a batch anyway infers the step and says
// so (the derived badge, weft's ADR 0028 §11). Input is the record's
// weft.messages.input: the input record — on a partial resume a prefix
// of what the run was fed, ending at the last assistant message with
// tool calls; the tail (the rebuilt tool message and what follows it)
// is the next batch, at step 0, not flagged. A backend that did not
// store the flag for a row (ClickHouse rows written before
// weft_records.Input existed) infers Input on index 0 — true unless
// the body is a lone assistant message, which is step 0 of a run fed
// no messages (the core writes the input record first, and none for an
// empty input) — and sets InputDerived on that batch so readers badge
// it HoleDerived.
type TranscriptBatch struct {
	Index        int64
	Step         int
	Input        bool
	InputDerived bool // Input was inferred by the backend, not read from the record
	Messages     json.RawMessage
}

// RunSteps are the steps [From, To) of a run, numbered as the run
// numbers them; −1 is what the run did in no step (its own span).
type RunSteps struct {
	Run      string
	From, To int
}

// StepRecords is what is stored of some steps of a run.
type StepRecords struct {
	// Spans are the steps' chat, attempt and tool spans in start order, a
	// session's calls included: their spans name the call, not the run.
	Spans []Span
	// Messages are the steps' messages, without the run's input.
	Messages []TranscriptBatch
	// Events are by position, from the step_start of From to that of To,
	// it included when it is stored: a gap before it is the range's. The
	// first step's go back to the run's start (a resume has events ahead
	// of it), the last one's on to the run's end.
	Events []PosEvent
}

// TranscriptBodies returns the batches' bodies in order — Transcript's
// answer, for a backend that reads both through one query.
func TranscriptBodies(batches []TranscriptBatch) []json.RawMessage {
	if batches == nil {
		return nil
	}
	out := make([]json.RawMessage, len(batches))
	for i, b := range batches {
		out[i] = b.Messages
	}
	return out
}

// DedupBatches runs DedupTranscript over the batches' bodies; the
// number of batches and their stored fields never change.
func DedupBatches(batches []TranscriptBatch) []TranscriptBatch {
	bodies := DedupTranscript(TranscriptBodies(batches))
	for i := range batches {
		batches[i].Messages = bodies[i]
	}
	return batches
}

// RunQuery selects runs for Runs. The zero value lists top-level runs,
// newest first, 50 at a time.
type RunQuery struct {
	Agent, PublicID, ParentRunID string            // ParentRunID: "" top-level only (no parent, no caller link), "*" all
	Session                      SessionKey        // zero any; else that session's runs
	Status                       Status            // "" any; a StatusWords word (parked, cancelled read time)
	Meta                         map[string]string // subset match on metadata
	Before                       time.Time         // cursor on Started; zero = newest
	// LastSeenAfter keeps the runs last seen at or after it (zero = no
	// bound). A running run is always among them once the bound is
	// older than InterruptedAfter: running means seen that recently.
	LastSeenAfter time.Time
	// BeforeID, with Before, makes the cursor the pair (Started, ID):
	// the runs after that one in the list order — exact inside a group
	// sharing one Started. Pass RunPage.NextBeforeID.
	BeforeID string
	Limit    int // 0 = 50, max 500
	// StoppedBy keeps the runs whose RunRow.StoppedBy is exactly this
	// ("" any); a value ending in ':' is a prefix ("has_tool_call:"
	// matches every has_tool_call:<tools> value).
	StoppedBy string
	// ErrorType keeps the runs whose RunRow.ErrorType is exactly this
	// ("" any): max_steps, cancelled, model_error, …
	ErrorType string
	// Errs keeps the runs whose RunRow.Err is exactly one of these
	// texts: nil any, an empty non-nil slice none. The error_class
	// filter resolves a class to its texts (ErrorClassTexts) and reads
	// them through it.
	Errs []string
	// IDPrefix keeps the runs whose ID starts with it, byte for byte
	// ("" any; no wildcard, no case folding): a pasted short id.
	IDPrefix string
	// CallerRunID keeps the runs started from one of that run's tool
	// calls without being its Subagent children (RunRow.CallerRunID;
	// "" any): the nested Generates of its tools' handlers. Pair it with ParentRunID "*" — a caller-linked run is
	// top-level by ParentRunID.
	CallerRunID string
	// Sessions keeps the runs of any of these sessions (nil any; with
	// Session both apply): one read for a set of sessions — a reader
	// prices a level of delegated sessions with one.
	Sessions []SessionKey
	// IDs keeps the runs whose id is one of these (nil any; an empty
	// non-nil slice none): one read for a set of runs — a page resolves
	// the other runs of its park-and-resume chains with one per link.
	// Pair it with ParentRunID "*" to read children too.
	IDs []string
	// TurnBelow and TurnAbove keep the runs whose RunRow.Turn is below
	// / above them (0 = no bound): with Session, a turn's neighbours —
	// TurnBelow N, Limit 1 the newest-started turn before N, and the
	// page's Total how many there are; TurnAbove N with Oldest the
	// first after it (a turn page's stepper reads O(1) rows,
	// never the whole session).
	TurnBelow, TurnAbove int
	// Oldest turns the list around: oldest first, in start order (run
	// id breaking ties, ascending), and the (Before, BeforeID) cursor
	// then reads the runs after that one — RunPage.NextBefore pages
	// forward. A run page's caller_linked rows are its first page. Runs
	// alone: Search keeps its own sort.
	Oldest bool
}

// TraceQuery selects traces for Traces. The zero value lists every
// trace, newest first, 50 at a time. A trace's time is its Start: the
// earliest start of the spans it holds.
type TraceQuery struct {
	// Service keeps the traces holding at least one span whose resource
	// service name is exactly this ("" any).
	Service string
	// PublicID keeps the traces every span of which carries
	// weft.session.public_id = PublicID (a non-weft span or another public id's
	// run in the trace excludes it).
	PublicID string
	// Meta keeps the traces holding, for each pair, a span whose
	// attributes carry it — run metadata rides every weft span verbatim
	// (core.Metadata, core.WithMetadata). Empty: no filter.
	Meta map[string]string
	// NotRun keeps the GenAI traces that make no run
	// (weft's record contract §9): a span without
	// weft.run.id whose GenAI operation StockCandidate reads
	// (invoke_agent, chat, execute_tool, by attribute or name), no span
	// carrying weft.run.id, and no derived run row of the trace — the
	// "GenAI traces that are not runs" count.
	NotRun bool
	// IDPrefix keeps the traces whose id starts with it, byte for byte
	// (RunQuery.IDPrefix's rule: no wildcard, no case folding) — the ⌘K
	// palette's lookup of a pasted short trace id. "" any.
	IDPrefix string
	Since    time.Time // Start at or after; zero = no bound
	Until    time.Time // Start before; zero = no bound
	Before   time.Time // cursor on Start; zero = newest
	// BeforeID, with Before, makes the cursor the pair (Start, TraceID),
	// as RunQuery.BeforeID: pass TracePage.NextBeforeID. A late earlier
	// span can re-list a trace on a later page (TracePage).
	BeforeID string
	Limit    int // 0 = 50, max 500
}

// TraceRow is one trace in a list, computed from its spans: the time
// range they cover, how many there are (each (trace, span) once,
// whatever a retried batch duplicated), whether any ended with status
// error, the distinct weft.run.id values they carry and the ids of the
// runs derived from its stock GenAI spans (weft's record contract §9;
// sorted: a subagent child shares its parent's trace, so both are
// here) and the root —
// the earliest span with no parent span id, nil when none arrived (only
// child spans were stored: a hole the reader badges). Service is the
// root's, or the earliest span's when the root is missing.
type TraceRow struct {
	TraceID    string
	Root       *TraceRoot
	Service    string
	Start, End time.Time
	SpanCount  int
	Error      bool
	RunIDs     []string
}

// TraceRoot is a trace's root span: its id and name.
type TraceRoot struct {
	SpanID, Name string
}

// TracePage is one Traces result, paged as RunPage is: newest Start
// first (ties by TraceID, descending), NextBefore/NextBeforeID are the
// next TraceQuery.Before/BeforeID (nil and "" on the last page), traces
// sharing the last row's Start ride along up to MaxTies, and Total
// counts the whole match, cursor aside. A trace's Start is its earliest
// span, so a trace whose earlier span arrives between page reads can be
// listed again on a later page (never skipped); clients dedupe by
// TraceID.
type TracePage struct {
	Traces       []TraceRow
	Total        int
	NextBefore   *time.Time
	NextBeforeID string
}

// Status is a run's derived state. running, succeeded and failed are
// what the data says; interrupted is what a reader concludes from a
// stale last-seen (DeriveStatus) — never stored, so a crash leaves
// evidence and a live run in another process is not mistaken for a
// corpse (the store's rule, moved to last-seen).
type Status string

const (
	StatusRunning     Status = "running"
	StatusSucceeded   Status = "succeeded"
	StatusFailed      Status = "failed"
	StatusInterrupted Status = "interrupted"
)

// The read-time status words:
// never a row's Status, only a RunQuery filter, each mapped onto the
// stored columns by both backends (weft's record contract §6).
const (
	// StatusParked is an open park: succeeded, pending > 0, and no run
	// whose resumed_from names it (RunRow.ResumedBy empty).
	StatusParked Status = "parked"
	// StatusCancelled is failed with error_type cancelled (RunErrorType:
	// the run's context ended).
	StatusCancelled Status = "cancelled"
)

// StatusWords is every word RunQuery.Status takes, in the order an
// error names them: the four derived statuses, then the read-time words.
var StatusWords = []Status{
	StatusRunning, StatusSucceeded, StatusFailed, StatusInterrupted,
	StatusParked, StatusCancelled,
}

// ErrInvalidStatus is ParseStatus's error: the word is not one of
// StatusWords. Its message names them.
var ErrInvalidStatus = errors.New("status must be running, succeeded, failed, interrupted, parked or cancelled")

// ParseStatus reads a status filter as the read API takes it: "" is
// any, a word of StatusWords is itself, anything else wraps
// ErrInvalidStatus — never an empty answer for a typo.
func ParseStatus(s string) (Status, error) {
	if s == "" {
		return "", nil
	}
	for _, w := range StatusWords {
		if Status(s) == w {
			return w, nil
		}
	}
	return "", fmt.Errorf("%w (%q given)", ErrInvalidStatus, s)
}

// Stored is the derived status a filter word narrows: parked reads
// succeeded runs, cancelled failed ones (each with its own condition
// beside it, the backends'); the four derived statuses are themselves.
func (s Status) Stored() Status {
	switch s {
	case StatusParked:
		return StatusSucceeded
	case StatusCancelled:
		return StatusFailed
	}
	return s
}

// RunRow is one run in a list or detail: the identity chain, timing,
// derived status and the denormalised usage and counts the list view
// reads without a second query.
type RunRow struct {
	ID, ParentRunID, ParentCallID, TraceID                     string
	Agent, Provider, Model, ManifestHash, WeftVersion, Service string
	Namespace, SessionID, PublicID                             string // Session is the pair
	Turn                                                       int
	ForkedFrom                                                 string
	// ResumedFrom is the run this one resumes — its weft.resumed_from
	// (core.Resume; thread passes it, an app passes
	// the parked RunResult.ID) — and ResumedBy, on a parked run, the
	// run that resumed it: the latest run by start time whose
	// ResumedFrom names this run (a tie: the larger id), derived at read time on both backends, so a resumer
	// stored before or after the parked run links it alike (weft's record
	// contract §6). "" when none.
	ResumedFrom, ResumedBy string
	// CallerRunID / CallerCallID are the tool call this run was started
	// from when it is no core Subagent child (weft.caller.run.id /
	// weft.caller.call.id; weft's record contract §2): another
	// agent's Generate inside a handler. A link, never parenthood:
	// ParentRunID names a Subagent's parent alone, the run whose usage
	// includes this one's. "" when none, a subagent's child
	// session's runs included: they name their caller by session
	// (weft.session.parent and weft.session.parent_call).
	CallerRunID, CallerCallID string
	Meta                      map[string]string
	Started                   time.Time
	Finished                  *time.Time
	LastSeen                  time.Time
	Status                    Status
	Err                       string
	// FirstStep is the lowest weft.step.index the run's own spans and
	// records name, -1 for none: in a weft session the run's step of its
	// turn, elsewhere the run's own count (Turn.Runs places a resume).
	FirstStep int
	// Steps counts the steps that were begun, AnsweredSteps those a model
	// answered: one less when a run ended, or stopped being heard of, in a
	// step.
	Steps, AnsweredSteps int
	Pending              int
	StopReason           string
	// Usage is the run's as it reported it when it ended; before that, and
	// of a run whose end never arrived (UsagePending), what its steps that
	// ended used. Answered is what its own steps used by the model that
	// answered, as far as their records say; OwnModels has the whole.
	Usage    core.Usage
	Answered []ModelUsage
	// CalledSubagent: one of the run's calls was a Subagent's
	// (weft.tool.origin). LostUsage is what of Usage belongs to neither
	// the run's own model calls nor a stored child: the part of a
	// Subagent child whose records are gone or not whole. Zero on a run
	// that called none.
	CalledSubagent           bool
	LostUsage                core.Usage
	EventCount, MessageCount int64
	DeltaCount               int64 // deltas are counted, never stored
	// weft's ADR 0028 §10: run_start's weft.instructions.hash ("" on a run
	// written before the request record — RequestsHole reads the
	// table), request index 0's weft.catalog.hash ("" when it offered
	// no tools) and the request records' high-water mark (max
	// weft.request.index + 1). The API names them instructions_hash,
	// catalog_hash and request_count.
	InstructionsHash, CatalogHash string
	RequestCount                  int64
	// PromptPreview is the run's prompt — the turn's own, PromptText's
	// rule with TurnPrompt's resume clause (Searcher's prompt field) — cut to
	// PromptPreviewRunes runes; "" when the records carried no content
	// (a content-off run stores no messages) or no user text.
	PromptPreview string
	// Derived marks a run the reader built from stock GenAI spans
	// (DeriveStockRuns; weft's record contract §9): an invoke_agent
	// span with gen_ai.conversation.id and no weft.run.id, its id
	// otel-<trace id>-<root span id>. Such a run has no events, no
	// transcript and no request records (its counts and hashes are
	// zero, its status succeeded or failed only); RequestsHole reads
	// HoleDerived for it, and the API badges it "derived from spans ·
	// no events" (HoleNoteFor(HoleDerived, CauseStockSpans)).
	Derived bool
	// Removed marks a run frame's row that no longer exists: a derived
	// run the latest derivation folded into another (a top-level agent
	// without a conversation id whose enclosing agent arrived in a later
	// export, weft's record contract §9). Only a live frame carries it
	// (StockFoldedRuns, the writers' dropped rows) — so an open list drops
	// the row; no store returns such a row.
	Removed bool
	// RootEnded marks a run whose invoke_agent span was stored: the span
	// is exported only once it ended, so the run is over whatever records
	// are missing (weft's record contract §6). Its error status is
	// failed; any other status reads succeeded with or without a
	// run_finish (DeriveStatus's ended). LostRecordsHole reads it too.
	RootEnded bool
	// FinishRecorded marks a run whose run_finish record is stored (the
	// column both backends already keep: runs.finished_ok,
	// weft_runs.FinishedOK; a derived run's reads its succeeded status).
	// A RootEnded run without it lost its record tail on the way
	// (TailLostHole) or never had records (LostRecordsHole).
	FinishRecorded bool
	// Settling marks a RootEnded weft run (not Derived, not Failed) whose run_finish
	// is not stored and that was heard from within InterruptedAfter
	// (DeriveSettling): a destination may store the root span before the
	// records that trail it (a log exporter's retry or backlog), so for
	// that window the reader neither calls the records lost
	// (LostRecordsHole, TailLostHole) nor the event stream done
	// (EventPage.Done). Derived at read time with Status, never stored;
	// Status itself already reads succeeded or failed from the root.
	Settling bool
	// StoppedBy names what ended the run, in the manifest's stop_when
	// vocabulary (has_tool_call:<tools>, step_count_is:N,
	// output_submitted, final_answer, parked, max_steps, usage_limit,
	// loop_detected, model_retries_exceeded, canceled, a custom
	// condition's name): the invoke_agent span's weft.run.stopped_by, or
	// run_finish's stopped_by — one core value on both carriers, so a
	// failed run (no run_finish) still names it from its span. "" when
	// neither carried one: a failure no control decided (a model error),
	// a run still going, or one recorded before the field existed.
	StoppedBy string
	// CancelCause is a canceled run's weft.cancel.cause
	// (thread.interrupted, thread.closed, deadline, or a
	// caller's own core.CancelCause kind); "" on a plain cancel and on
	// every other run.
	CancelCause string
	// EventsEmitted and MessagesEmitted are what the core emitted:
	// the invoke_agent span's weft.run.events and weft.run.messages — the
	// durable event records and growth messages records the run handed
	// to its LoggerProvider. 0 when the root carried neither (not stored
	// yet, or a weft before them) and when the run emitted none (no
	// logger). Fewer stored than emitted is a loss (EventsLost,
	// TailLostHole, LostRecordsHole); emitted 0 with nothing stored is
	// no_logger. Fewer messages stored than emitted, some stored, is a
	// lost transcript batch (MessagesLostHole); none stored is not
	// called lost: a content-off destination legitimately stores no
	// messages record (weft's record contract §5), and the row cannot tell it
	// from one that lost them all (weft's record contract §7).
	EventsEmitted, MessagesEmitted int64
	// ErrorType is a failed run's kind: the invoke_agent span's
	// error.type — max_steps, usage_limit, loop_detected,
	// model_retries_exceeded, model_contract, model_error, … (the
	// core's closed table, weft's record contract §3) — with the context
	// errors read as "cancelled" (RunErrorType); "" for a run that did
	// not fail, a failure whose root carried none, or a run still
	// going. The larger when several roots differ (both backends).
	ErrorType string
	// WorkedBefore is how long the runs this one goes on with ran, start
	// to end each, whenever they started: the waits between them are not
	// in it. Outcomes' alone, 0 on every other row.
	WorkedBefore time.Duration
	// Problems are the run's problem counters (Problems): failed
	// attempts, fallbacks, tool errors, denials, truncated results —
	// derived at ingest from its spans; the log counters are filled on
	// the run document only.
	Problems Problems
}

// Session is the session the run belongs to, zero for none.
func (r RunRow) Session() SessionKey { return SessionKey{Namespace: r.Namespace, ID: r.SessionID} }

// EndedBy is whether the run had ended at the time of a session's event,
// which has milliseconds only: what a step asked for is recorded after it,
// often once the next has begun. A run without an end counts from its
// start.
func (r RunRow) EndedBy(at time.Time) bool {
	end := r.Started
	if r.Finished != nil {
		end = *r.Finished
	}
	return !end.Truncate(time.Millisecond).After(at)
}

// RunPage is one Runs result, newest Started first (ties by ID,
// descending). NextBefore and NextBeforeID are the next page's
// RunQuery.Before and BeforeID, nil and "" on the last page. A page
// does not end inside a group of runs sharing one Started: the rest of
// the group rides along, so a caller paging on Before alone skips
// nothing — up to MaxTies rows past Limit. A longer tie (a bulk import
// at one truncated timestamp) is cut there, and only the (Before,
// BeforeID) pair resumes inside it. Total counts the whole match,
// cursor aside.
type RunPage struct {
	Runs         []RunRow
	Total        int
	NextBefore   *time.Time
	NextBeforeID string
}

// MaxTies bounds how far a page may run past its Limit to finish a group
// of rows sharing the cursor's time (RunPage, SessionPage): one page
// never grows unbounded however many rows share one timestamp.
const MaxTies = 500

// RunDetail is one run with its subagent children (runs whose
// ParentRunID is this run, by Started).
type RunDetail struct {
	RunRow
	Children []RunRow
}

// PosEvent is one positioned event of a run: the body verbatim, at its
// durable position, with the two content attributes the destination's
// chain stamped on it (weft's ADR 0028 §11): Content is weft.content
// ("stripped" from a content-off chain, "" as emitted) and
// TruncatedBytes weft.content.truncated_bytes (what a content-on
// chain's cap cut, 0 for none).
type PosEvent struct {
	Pos            int64
	Time           time.Time
	Event          json.RawMessage // the body, verbatim
	Content        string
	TruncatedBytes int64
	// Model is a step_finish's: the model that answered
	// (gen_ai.response.model); "" on a ClickHouse row written before
	// migration 0003.
	Model string
}

// EventPage is one page of a run's durable events. Gaps are durable
// positions missing below the high-water mark: a lost batch, never a
// delta — deltas are on their own counter, so their absence cannot open
// a hole here. At most MaxGaps are listed, lowest first.
type EventPage struct {
	Events    []PosEvent
	NextAfter *int64
	// Done: every stored event was returned and the run is terminal —
	// its run_finish is stored, its invoke_agent span ended with Error,
	// or its invoke_agent span is stored (RunRow.RootEnded) and nothing
	// was heard from the run for over InterruptedAfter (the settling
	// window, DeriveSettling: records that trail a stored root are given
	// that long to land, so a run whose run_finish was lost still ends
	// a poll that waits for Done). An interrupted run (no root, stale)
	// is not Done here: a reader that follows it decides from the row's
	// derived Status.
	Done bool
	Gaps []int64
}

// MaxGaps bounds EventPage.Gaps: positions are the sender's numbers, and
// one stray high position must not turn a page read into a list of
// every position below it.
const MaxGaps = 1000

// SessionQuery selects sessions. The zero value lists them newest
// activity first, 50 at a time. PublicID scopes the runs a session is
// grouped over, before the grouping (RunQuery.PublicID's rule): a
// session is listed when one of its turns carries the public id, and
// its turns, usage, first/last seen, agent, status, the page's order,
// Total and the cursor are those turns' alone — a run of another app
// sharing the session id (a colliding derived run) moves none of them.
//
// Q finds sessions by text: every whitespace-separated term must be a
// case-insensitive substring of one of the session's title, its first
// turn's prompt (the whole prompt, not the preview's cut), its id, its
// public id or its agent — terms AND, fields OR, case folded over all
// of Unicode.
//
// Parents keeps the sessions delegated by any of those sessions
// (SessionRow's ParentSession; a child is in its parent's namespace),
// empty any: one read lists a whole level of a delegation tree.
//
// Meta scopes the runs a session is grouped over as PublicID does
// (RunQuery.Meta's subset match — the API's tag.<k>=<v>:
// thread.Metadata's tags, core.Metadata's pairs): a session is
// listed when one of its own turns carries every pair, and its turns,
// usage, first/last seen, agent, status, title, first prompt, turn
// facts, the page's order, Total and the cursor are those turns' alone
// (a tag filter's session lists its tagged turns, never the rest). Compacted still reads the session's compaction markers,
// which carry no metadata.
//
// Keys keeps the sessions whose key is one of them, empty any: one read
// gives a known set of sessions their rows (a timeline reads the
// sessions a session forked so) — every aggregate still over
// all of each one's turns.
//
// Awaiting, Failed, Compacted, Lineage, Status and Since filter the
// sessions by what their turns in scope say: Awaiting keeps those that
// wait for a person (SessionRow.Waiting), Failed those with a failed
// turn (SessionRow.FailedTurns: an ended or a cancelled turn is no
// failure), Cancelled those with a cancelled one, Compacted those thread compacted (a compaction marker, under
// PublicID that public id's), Lineage "child" the sessions another one
// started (ParentSession) and "fork" the forked ones (ForkedFrom) — any
// other value keeps none —, Status those whose newest turn stands so,
// and Since those last seen at or after it.
type SessionQuery struct {
	Agent, PublicID string
	Q               string
	Parents         []SessionKey
	Keys            []SessionKey
	// Namespace keeps one namespace's sessions: nil any, "" those of
	// none alone.
	Namespace *string
	// IDPrefix keeps the sessions whose id starts with it, byte for
	// byte (RunQuery.IDPrefix's rule: no wildcard, no case folding) —
	// the ⌘K palette's lookup of a pasted short session id. ""
	// any.
	IDPrefix  string
	Meta      map[string]string
	Awaiting  bool
	Failed    bool
	Cancelled bool
	Compacted bool
	Status    TurnStatus // "" any
	Lineage   string     // "", LineageChild or LineageFork
	Since     time.Time  // zero = any
	Before    time.Time  // cursor on LastSeen; zero = newest
	BeforeKey SessionKey // with Before: the (LastSeen, key) pair, as RunQuery.BeforeID
	Limit     int        // 0 = 50, max 500
}

// SessionRow is one session as its turns make it (Turn). Its own runs
// are those carrying its key that no run started (neither ParentRunID
// nor CallerRunID); a subagent's child session is a session of its own,
// its lineage on ParentSession.
type SessionRow struct {
	Namespace, ID, PublicID, Agent string // Key is the pair
	Turns, Runs                    int    // Runs are the turns' own
	FirstSeen, LastSeen            time.Time
	Status                         TurnStatus // the newest turn's
	// Waiting is what the newest turn waits for, nil when it does not.
	Waiting *Waiting
	// Usage and DelegatedUsage are the turns' (Turn.Usage): a Subagent
	// child is counted once, a subagent's child session apart, a Generate
	// inside a tool in neither. Bill and DelegatedBill are the two by
	// model, GeneratedBill the Generates.
	Usage, DelegatedUsage              core.Usage
	Bill, DelegatedBill, GeneratedBill Bill
	// SummarizerUsage is what the session's summaries cost: the summed
	// summarizer_usage of its compaction markers (weft's record contract §4).
	// A separate, labelled figure, never part of Usage (the turns' own)
	// nor of any run's usage: a reader adds it for the session's whole
	// cost. Zero when the session summarized nothing.
	SummarizerUsage core.Usage
	// SummarizerModels is SummarizerUsage split by the model that
	// summarized (each marker's summarizer_model; Provider and Model ""
	// when it named none), sorted by provider, then model: what a reader
	// prices each part at. Its parts sum to SummarizerUsage; nil when
	// the session summarized nothing.
	SummarizerModels []ModelUsage
	// Title is the newest turn's (by turn, then start) non-empty
	// SessionTitleKey — thread's Title as that turn started, a label
	// that survives content-off — "" when no turn carried one.
	Title string
	// FirstPrompt is the first turn's (lowest turn, then earliest
	// start) RunRow.PromptPreview: "" when that turn's records carried
	// no content (content-off) or no user text — never a later turn's.
	FirstPrompt string
	// ContentOff marks a session whose first turn (FirstPrompt's) was
	// recorded without content: events stored and not one messages
	// record (RunRow.EventCount > 0, MessageCount 0), and not Derived,
	// nor running or settling — its messages records may still arrive
	// (SessionContentOff). The list says "(content not captured)" for it
	// instead of the id.
	ContentOff bool
	// Derived marks a session every run of which was built from stock
	// spans.
	Derived bool
	// Service is the first run's (RunRow.Service), "" when none is stored.
	Service string
	// Held is whether the ledger holds a run of it (WithLedger).
	Held bool
	// ParentSession, ParentCall, ParentTurn and ParentTurnKey are a child
	// session's lineage: the session that started it, in the same
	// namespace (weft.session.parent), that session's step that did
	// (weft.session.parent_call) and the turn it did it in, by number and
	// by key — zero when no call of a turn is known to have. "" for a
	// session no other started.
	ParentSession, ParentCall, ParentTurnKey string
	ParentTurn                               int
	// FailedTurns, EndedTurns and CancelledTurns count the turns of
	// those statuses; Outcomes are the newest MaxOutcomes turns'
	// statuses, oldest first.
	FailedTurns, EndedTurns, CancelledTurns int
	Outcomes                                []TurnStatus
	// ForkedFrom is weft.session.forked_from (<origin>#<seq>), "" for a
	// session no Fork made.
	ForkedFrom string
}

// Key is the session's identity.
func (r SessionRow) Key() SessionKey { return SessionKey{Namespace: r.Namespace, ID: r.ID} }

// Parent is the session that delegated this one, zero for none: a child
// is in its parent's namespace.
func (r SessionRow) Parent() SessionKey {
	if r.ParentSession == "" {
		return SessionKey{}
	}
	return SessionKey{Namespace: r.Namespace, ID: r.ParentSession}
}

// SessionQuery.Lineage's values.
const (
	LineageChild = "child"
	LineageFork  = "fork"
)

// MaxOutcomes bounds SessionRow.Outcomes: a strip, not the turn list.
const MaxOutcomes = 40

// SessionForkedFromKey is the run metadata a forked thread session's
// turns carry: <origin session>#<seq> (SessionRow.ForkedFrom).
const SessionForkedFromKey = "weft.session.forked_from"

// ModelUsage is one model's part of a summed usage figure: the provider
// and model that answered ("" when nothing names one) and what they used.
type ModelUsage struct {
	Provider, Model string
	Usage           core.Usage
}

// SumModelUsage is parts' total and one part per model, sorted by
// provider, then model (nil when there are none).
func SumModelUsage(parts []ModelUsage) (core.Usage, []ModelUsage) {
	if len(parts) == 0 {
		return core.Usage{}, nil
	}
	parts = slices.Clone(parts)
	slices.SortStableFunc(parts, compareModels)
	var sum core.Usage
	var out []ModelUsage
	for _, p := range parts {
		sum = sum.Add(p.Usage)
		if n := len(out); n > 0 && out[n-1].Provider == p.Provider && out[n-1].Model == p.Model {
			out[n-1].Usage = out[n-1].Usage.Add(p.Usage)
			continue
		}
		out = append(out, p)
	}
	return sum, out
}

// SessionContentOff is SessionRow.ContentOff's rule over the session's
// first turn, a run row with its Status and Settling derived
// (DeriveStatus, DeriveSettling): events stored, not one messages
// record, not Derived, and over — not running, not settling, whose
// messages records may still arrive. Every backend and a filtered
// session row read it.
func SessionContentOff(first RunRow) bool {
	return !first.Derived && first.MessageCount == 0 && first.EventCount > 0 &&
		first.Status != StatusRunning && !first.Settling
}

// SessionTitleKey is the run metadata a thread session stamps with its
// current title (weft's record contract §2): it lands in RunRow.Meta
// and is read back as SessionRow.Title.
const SessionTitleKey = "weft.session.title"

// SessionPage is one Sessions result, paged as RunPage is: newest
// LastSeen first (ties by key, descending: SessionKey.Compare),
// NextBefore/NextBeforeKey are the next SessionQuery.Before/BeforeKey,
// sessions sharing the last
// row's LastSeen ride along up to MaxTies, and Total counts the whole
// match.
type SessionPage struct {
	Sessions      []SessionRow
	Total         int
	NextBefore    *time.Time
	NextBeforeKey SessionKey
}

// ErrNotFound is returned by Run, Session, Turns, Turn, Events, Transcript,
// RunSpans, OtherLogs, Requests, Prompt, Tools, Catalogs,
// DeleteRun, DeleteSession and ResolvePublicID for an id the database does not hold (Prompt and
// Tools also for a hash, possibly as a *HoleError). Trace answers an
// unknown trace with no spans instead: a trace is only ever the spans
// that arrived.
var ErrNotFound = errors.New("obsdb: not found")

// ErrClosed is returned by a backend used after Close.
var ErrClosed = errors.New("obsdb: closed")

// InterruptedAfter is the "last seen" age that turns a non-terminal run
// interrupted: three missed heartbeats.
const InterruptedAfter = 30 * time.Second

// SweepBatch bounds one pass of DB.Sweep: at most this many groups of
// runs (a turn, a run's tree, a chain of resumes) are deleted per
// writer transaction on SQLite, per round of DELETE mutations on
// ClickHouse. Between passes the writer is free: a sweep of a large
// backlog (the first sweep of `weftbase dev --retain` on an old
// database) interleaves with ingest instead of blocking it.
const SweepBatch = 500

// DeriveStatus applies the four-row table every backend reads through:
//
//	the invoke_agent span ended with status error          →  failed
//	a run_finish record exists, or the invoke_agent span
//	ended with any other status (Ok, Unset)                 →  succeeded
//	neither, and now - LastSeen ≤ InterruptedAfter          →  running
//	neither, and older                                      →  interrupted
//
// spanFailed is the invoke_agent span's error status; ended is the
// run_finish record's presence or the invoke_agent span's
// (RunRow.RootEnded) — a span is exported only once it ended, so a run
// whose root arrived is over even when its run_finish was lost (a
// tracer-only app's run, or one whose record tail a destination
// dropped). LastSeen is the newest record or span time for the run,
// heartbeats included. failed outranks succeeded: a run whose span
// errored failed, whatever records raced behind it. Pending > 0 on a
// succeeded run means parked at an approval, not stuck.
func DeriveStatus(spanFailed, ended bool, lastSeen, now time.Time) Status {
	switch {
	case spanFailed:
		return StatusFailed
	case ended:
		return StatusSucceeded
	case !lastSeen.IsZero() && now.Sub(lastSeen) > InterruptedAfter:
		return StatusInterrupted
	default:
		return StatusRunning
	}
}

// DeriveSettling is RunRow.Settling's rule: the invoke_agent span is
// stored (rootEnded), the run_finish record is not (finishRecorded
// false), and now - lastSeen ≤ InterruptedAfter — the window in which a
// destination that stored the root before the records behind it (a
// log exporter's retry or backlog; the server's destination batches logs
// faster than spans, but a user's Exporters pair need not) may still
// deliver them. Pass rootEnded false for a derived run — stock spans
// have no records to wait for — and for a failed one: a failed root is
// terminal, its event page done at once (EventPage.Done), so the row
// never says "settling" while the page says done. A backend derives it at read time beside
// DeriveStatus, with the same clock.
func DeriveSettling(rootEnded, finishRecorded bool, lastSeen, now time.Time) bool {
	return rootEnded && !finishRecorded && !lastSeen.IsZero() && now.Sub(lastSeen) <= InterruptedAfter
}

// LimitOf normalizes a query limit: 0 means the default 50, values
// above 500 clamp to 500, negatives read as the default.
func LimitOf(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > 500:
		return 500
	default:
		return n
	}
}
