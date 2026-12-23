package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/version"
	"github.com/weftbase/weftbase/authz"
	"github.com/weftbase/weftbase/internal/httpx"
	"github.com/weftbase/weftbase/obsdb"
)

// The JSON API (S4.2/S4.3). Every response is application/json; errors
// are {"error": {"code", "message"}} with the codes not_found,
// bad_request, unauthorized, forbidden, conflict, unsupported,
// unavailable and internal. The DTOs below are the contract, written
// by hand (ADR 0018: obsdb's rows carry no tags of their own; events,
// usage and model info marshal through the core's own codecs).
// The OpenAPI contract (api/openapi/v1.yaml) describes these types, and testdata/v1/*.golden.json
// pins the bytes on both sides.

// Events paging (ADR 0018 §8): constants for the endpoint.
const (
	eventsDefaultLimit = 500
	eventsMaxLimit     = 5000
)

// writeJSON and writeError are internal/httpx's: the JSON body, and
// the API's error shape with the reason in the server log.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	httpx.WriteJSON(w, r, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	httpx.WriteError(w, r, status, code, msg)
}

// notFound and badRequest keep call sites to one line each.
func notFound(w http.ResponseWriter, r *http.Request, msg string) {
	writeError(w, r, http.StatusNotFound, "not_found", msg)
}

func badRequest(w http.ResponseWriter, r *http.Request, msg string) {
	writeError(w, r, http.StatusBadRequest, "bad_request", msg)
}

// dbError maps an obsdb error onto the API's error codes: unknown ids
// are 404, everything else is a 500 that names the failure (loud over
// silent, ADR 0010 §2.5's rule, carried over).
func dbError(w http.ResponseWriter, r *http.Request, noun, id string, err error) {
	switch {
	case errors.Is(err, obsdb.ErrNotFound):
		notFound(w, r, "no "+noun+" "+id)
	default:
		writeError(w, r, http.StatusInternalServerError, "internal",
			"read "+noun+" "+id+": "+err.Error())
	}
}

// ── DTOs (S4.3) ────────────────────────────────────────────────────

// runRow is every list and detail: the identity chain, timing, the
// derived status, usage and the counts (S4.3's RunRow).
type runRow struct {
	controlFields
	ID           string         `json:"id"`
	ParentRunID  string         `json:"parent_run_id"`
	ParentCallID string         `json:"parent_call_id"`
	TraceID      string         `json:"trace_id"`
	Agent        string         `json:"agent"`
	Model        core.ModelInfo `json:"model"`
	ManifestHash string         `json:"manifest_hash"`
	WeftVersion  string         `json:"weft_version"`
	Service      string         `json:"service"`
	SessionID    string         `json:"session_id"`
	Namespace    string         `json:"namespace,omitempty"` // the session's; absent for none
	PublicID     string         `json:"public_id"`
	Turn         int            `json:"turn"`
	ForkedFrom   string         `json:"forked_from"`
	// SessionCompactions is a session turn's mark on a conversation's
	// runs list (U16, UX-B-30: the ⌗ chip, read with the page so a
	// client needs no per-turn fetch): the session compaction markers
	// filed under the turn (the session_events index,
	// obsdb.SessionEventReader). Only on a /v1/runs page the request
	// narrowed by public_id or session (at most turnMarksSessions
	// sessions read: past it, the page's turn_marks_capped hole); absent
	// when 0 or not read.
	SessionCompactions int `json:"session_compactions,omitempty"`
	// EndedBy, EndedByTurn and EndedKind name what ended a turn a busy
	// policy felled (U16-fix): the weft.thread.interrupt record filed
	// under it (target run) — by_run, by_turn and its policy
	// (interrupt | rollback). Read with the marks above, on the same
	// pages; absent when no such record was read.
	EndedBy     string `json:"ended_by,omitempty"`
	EndedByTurn int    `json:"ended_by_turn,omitempty"`
	EndedKind   string `json:"ended_kind,omitempty"`
	// ResumedFrom is the parked run this run resumes (its
	// weft.resumed_from, core.ResumeOf) and ResumedBy, on a parked run,
	// the run that resumed it (obsdb.RunRow; docs/record-contract.md
	// §6, UX-E-17). Absent when none: the status word reads
	// "parked → <resumer>" from resumed_by (lib/status.ts).
	ResumedFrom string `json:"resumed_from,omitempty"`
	ResumedBy   string `json:"resumed_by,omitempty"`
	// CallerRunID / CallerCallID are the tool call this run was started
	// from when it is no core Subagent child (obsdb.RunRow.CallerRunID;
	// weft.caller.*, docs/record-contract.md §2, U14): another
	// agent's Generate inside a handler — a link, not parenthood (parent_run_id names a Subagent's parent
	// alone). Absent when none.
	CallerRunID  string            `json:"caller_run_id,omitempty"`
	CallerCallID string            `json:"caller_call_id,omitempty"`
	Meta         map[string]string `json:"meta"`
	Started      time.Time         `json:"started"`
	Finished     *time.Time        `json:"finished"`
	LastSeen     time.Time         `json:"last_seen"`
	Status       string            `json:"status,omitempty"` // the trace store's derived word (a stale running row reads "interrupted"); absent on a ledger_only row
	// Settling marks a run whose root span is stored (status already
	// succeeded or failed from it) but whose run_finish record is not,
	// heard from within 30 s by its own timestamps (obsdb.RunRow.Settling,
	// docs/record-contract.md §6): its records may still arrive, so a
	// client keeps following it as it follows a running one. Absent
	// otherwise. Derived at read time, never stored.
	Settling   bool   `json:"settling,omitempty"`
	Err        string `json:"err"`
	Steps      int    `json:"steps"`
	Pending    int    `json:"pending"`
	StopReason string `json:"stop_reason"`
	// StoppedBy names what ended the run (obsdb.RunRow.StoppedBy, U3.2):
	// the fired StopWhen condition's manifest name (has_tool_call:submit,
	// step_count_is:3, output_submitted, a custom name), final_answer,
	// parked, max_steps, usage_limit, loop_detected,
	// model_retries_exceeded or canceled — the control, where stop_reason
	// is the last model call's finish. Absent when nothing recorded one: a
	// failure no control decided (error names it), a run still going, a
	// run recorded before the field. CancelCause is a canceled run's
	// cause (thread.interrupted, thread.closed, weftbase.cancel, deadline,
	// or the caller's own), absent on a plain cancel.
	StoppedBy   string `json:"stopped_by,omitempty"`
	CancelCause string `json:"cancel_cause,omitempty"`
	// EventsEmitted / MessagesEmitted are what the core emitted (the
	// root span's weft.run.events / weft.run.messages, U5): beside
	// event_count / message_count, the denominator of a counted gap.
	// Omitted when 0 (no root yet, a weft before U5, or nothing emitted).
	EventsEmitted   int64 `json:"events_emitted,omitempty"`
	MessagesEmitted int64 `json:"messages_emitted,omitempty"`
	// ErrorType is a failed run's kind (obsdb.RunRow.ErrorType, U4): the
	// root's error.type — max_steps, usage_limit, loop_detected,
	// model_retries_exceeded, model_contract, model_error, … — with the
	// context errors read as "cancelled"; absent when the run did not
	// fail. The status stays failed: cancelled is a kind, never a status.
	ErrorType string `json:"error_type,omitempty"`
	// The problem counters (obsdb.Problems, U4), each omitted when 0:
	// what went wrong inside a run that may still have succeeded.
	problemFields
	Usage core.Usage `json:"usage"`
	// UsagePartial: the run is still running, and usage (and the cost
	// figures from it) are what its finished steps reported so far.
	UsagePartial bool `json:"usage_partial,omitempty"`
	// The run's cost (plan A5, pricing.go): its own model calls
	// (cost_usd: its usage minus its subagent children's, at its own
	// model's rates) and its descendants' (delegated_cost_usd), two
	// numbers, never folded; null with a badge and a reason when
	// unpriced, never 0. Computed at read time, never stored.
	costFields
	delegatedFields
	EventCount   int64 `json:"event_count"`
	MessageCount int64 `json:"message_count"`
	// DeltaCount is the run's streamed deltas: counted, never stored
	// (obsdb.RunRow.DeltaCount, a high-water mark over their counter).
	DeltaCount int64 `json:"delta_count"`
	// The request record's run columns (ADR 0028 §10):
	// instructions_hash "" means the run was written before the record
	// existed, and requests_badge then reads "not_recorded" (absent
	// otherwise); request_count 0 with an instructions_hash means the
	// run made no model call — no badge.
	InstructionsHash string `json:"instructions_hash"`
	CatalogHash      string `json:"catalog_hash"`
	RequestCount     int64  `json:"request_count"`
	RequestsBadge    string `json:"requests_badge,omitempty"`
	// Derived marks a run the reader built from stock OTel GenAI spans
	// (obsdb.RunRow.Derived, docs/record-contract.md §9): its id is
	// otel-<trace id>-<root span id>, it has no events, transcript or
	// request records, and requests_badge reads "derived" (the run's
	// holes carry the words, cause stock_spans). Absent on weft's runs.
	Derived bool `json:"derived,omitempty"`
	// PromptPreview is the run's prompt — the turn's own (obsdb.PromptText/TurnPrompt:
	// the input record's last user text, a resume's new prompt when it
	// carries one, else the first) — cut to 200 runes (obsdb.RunRow.PromptPreview, plan A7).
	// Absent when the records carried no content: a content-off run
	// stores no messages, and the stripped / not_recorded holes the run
	// document already reports say why — no badge of its own.
	PromptPreview string `json:"prompt_preview,omitempty"`
	// ChildrenCount is the runs whose parent_run_id names this one, one
	// level deep: its core Subagent children (a nested Generate carries
	// caller_run_id and is in the run page's caller_linked instead) and ChildrenFailed those of them whose status is
	// failed (H9, UX-A-19: the runs list's "⑂ n" chip). Read time, from
	// the children read the cost already makes (coster.primeTrees: one
	// obsdb.TreeReader.ChildRuns read per level of a page, never one per
	// row); each omitted when 0, and on a row the coster did not price.
	ChildrenCount  int `json:"children_count,omitempty"`
	ChildrenFailed int `json:"children_failed,omitempty"`
	// ChildrenUnknown says the children read failed (P8-fix-b): the
	// count above is not known — absent, it would read as "no
	// subagents". Omitted when the count is known.
	ChildrenUnknown bool `json:"children_unknown,omitempty"`
	// OwnUsage and DelegatedUsage split Usage (the core's roll-up, rule
	// 13) where the run delegated (U30.2, UX-A-19: the runs list's
	// "60/30 +60/30"): its own model calls' usage — Usage less its core
	// Subagent children's — and theirs, summed over its children. Read
	// time, from the children read the cost makes; both omitted on a run
	// with no Subagent child, a running run, or when that read failed.
	OwnUsage       *core.Usage `json:"own_usage,omitempty"`
	DelegatedUsage *core.Usage `json:"delegated_usage,omitempty"`
	// Holes is set on a run document's children[] rows only (plan
	// A10): each child's own runHoles, so the parent's page badges a
	// content-off or interrupted child before its document is read.
	// Absent on list rows; a runDoc's own Holes shadows it.
	Holes []stepHole `json:"holes,omitempty"`
}

// row maps an obsdb run row onto the DTO. The status is the
// database's derived one: a crash-orphaned running row reads
// interrupted and is shown, never hidden (A1).
func row(rec obsdb.RunRow) runRow {
	out := runRow{
		ID:            rec.ID,
		ParentRunID:   rec.ParentRunID,
		ParentCallID:  rec.ParentCallID,
		TraceID:       rec.TraceID,
		Agent:         rec.Agent,
		Model:         core.ModelInfo{Provider: rec.Provider, Name: rec.Model},
		ManifestHash:  rec.ManifestHash,
		WeftVersion:   rec.WeftVersion,
		Service:       rec.Service,
		SessionID:     rec.SessionID,
		Namespace:     rec.Namespace,
		PublicID:      rec.PublicID,
		Turn:          rec.Turn,
		ForkedFrom:    rec.ForkedFrom,
		ResumedFrom:   rec.ResumedFrom,
		ResumedBy:     rec.ResumedBy,
		CallerRunID:   rec.CallerRunID,
		CallerCallID:  rec.CallerCallID,
		Meta:          rec.Meta,
		Started:       rec.Started,
		LastSeen:      rec.LastSeen,
		Status:        string(rec.Status),
		Settling:      rec.Settling,
		Err:           rec.Err,
		Steps:         rec.Steps,
		Pending:       rec.Pending,
		StopReason:    rec.StopReason,
		StoppedBy:     rec.StoppedBy,
		CancelCause:   rec.CancelCause,
		EventsEmitted: rec.EventsEmitted, MessagesEmitted: rec.MessagesEmitted,
		ErrorType:     rec.ErrorType,
		problemFields: problemsOf(rec.Problems),
		Usage:         rec.Usage,
		EventCount:    rec.EventCount,
		MessageCount:  rec.MessageCount,
		DeltaCount:    rec.DeltaCount,

		InstructionsHash: rec.InstructionsHash,
		CatalogHash:      rec.CatalogHash,
		RequestCount:     rec.RequestCount,
		RequestsBadge:    string(rec.RequestsHole()),
		PromptPreview:    rec.PromptPreview,
		Derived:          rec.Derived,
	}
	if out.Meta == nil {
		out.Meta = map[string]string{}
	}
	if rec.Finished != nil {
		f := *rec.Finished
		out.Finished = &f
	}
	// The trace's own word; a read that has the ledger overrides it
	// (control.decorate).
	out.DisplayStatus = displayStatus(&out, nil)
	return out
}

// problemFields are a run row's problem counters on the wire
// (obsdb.Problems, docs/record-contract.md §6), each omitted when 0:
// attempts_retried (failed model attempts), fallbacks (calls another
// model answered), tool_errors, denied (policy refusals and denied
// approvals), truncated (results the cap cut), repaired (0 until the
// core reports repaired arguments) and tap_panics (observer panics the
// run contained, weft.tap.panics). log_warn / log_error count the
// app's own log records under the run's spans by severity — read time,
// on the run document only (GET /v1/runs/{id}), never a list row —
// and logs_capped says the count stopped at the reader's cap
// (obsdb.MaxLogCandidates WARN-or-above lines): both are floors, drawn
// "≥".
type problemFields struct {
	AttemptsRetried int64 `json:"attempts_retried,omitempty"`
	Fallbacks       int64 `json:"fallbacks,omitempty"`
	ToolErrors      int64 `json:"tool_errors,omitempty"`
	Denied          int64 `json:"denied,omitempty"`
	Truncated       int64 `json:"truncated,omitempty"`
	Repaired        int64 `json:"repaired,omitempty"`
	TapPanics       int64 `json:"tap_panics,omitempty"`
	LogWarn         int64 `json:"log_warn,omitempty"`
	LogError        int64 `json:"log_error,omitempty"`
	LogsCapped      bool  `json:"logs_capped,omitempty"`
}

func problemsOf(p obsdb.Problems) problemFields {
	return problemFields{
		AttemptsRetried: p.AttemptsRetried, Fallbacks: p.Fallbacks, ToolErrors: p.ToolErrors,
		Denied: p.Denied, Truncated: p.Truncated, Repaired: p.Repaired,
		TapPanics: p.TapPanics, LogWarn: p.LogWarn, LogError: p.LogError,
	}
}

type runsPage struct {
	// Total counts the trace store's match and the ledger's queued runs
	// no trace names yet. Logical runs (the default), display_status and
	// approvals fold that match: total is then an upper bound, and exact
	// only where total_exact says so (the first page held every row).
	Total      int  `json:"total"`
	TotalExact bool `json:"total_exact"`
	// Partial says the page was cut by the read's budget (fillScanPages
	// store pages, fillBudget of time) before it held limit rows: it may
	// be short, and next_before resumes where the read stopped.
	Partial    bool       `json:"partial,omitempty"`
	Runs       []runRow   `json:"runs"`
	NextBefore *time.Time `json:"next_before"`
	// NextBeforeID is the cursor's second half: with next_before, the
	// pair (started, id) resumes exactly inside a group of runs sharing
	// one started — a page rides a tie along only up to obsdb.MaxTies.
	// Null on the last page, like next_before.
	NextBeforeID *string `json:"next_before_id"`
	// TurnMarksCapped is the turn marks' hole (U16-fix): truncated,
	// cause response_cap, Count the page's session turns left without
	// their marks — sessions past turnMarksSessions, or a session whose
	// marks ran past turnMarksPages pages. Absent when every turn's
	// marks were read (or none were asked for).
	TurnMarksCapped *treeHole `json:"turn_marks_capped,omitempty"`
}

// runDoc is GET /v1/runs/{id}: the row and the subagent children
// (obsdb's RunDetail). Events are deliberately not here — they are
// paged (ADR 0018 §8); the UI loads each child's events lazily.
//
// Holes are the run's own, from ADR 0028 §11's closed table, each with
// its reason and, where one exists, its fix (runHoles) — what the run
// header badges; [] when the run has none.
type runDoc struct {
	runRow
	// Children are the run's subagent children, one level deep: a
	// child's own children are on its document (and in
	// spans?tree=1). ChildrenTotal counts every run under this one, at
	// any depth, from the children the cost read already holds;
	// ChildrenTotalTruncated says that read stopped at its bound, so
	// the count is a floor.
	Children               []runRow   `json:"children"`
	ChildrenTotal          int        `json:"children_total"`
	ChildrenTotalTruncated bool       `json:"children_total_truncated,omitempty"`
	Holes                  []stepHole `json:"holes"`
}

// runPage is what GET /v1/runs/{id} serves: the run document and the
// compactions its records name (ADR 0028 §8, obsdb.DB.Compactions) —
// [] for a run that never compacted, and for every run written before
// A9: the record is optional, so its absence is no hole. The export's
// run block is the bare runDoc; it carries the compactions (with
// their messages) in a block of its own.
type runPage struct {
	runDoc
	Compactions []runCompaction `json:"compactions"`
	// ManifestAvailable: the run's manifest_hash resolves in the
	// manifest store — GET /v1/manifests/{manifest_hash} answers the
	// configuration it ran with (U27). Absent when it does not.
	ManifestAvailable bool `json:"manifest_available,omitempty"`
	// CallerLinked is the runs started from this run's tool calls that
	// are not its Subagent children (RunQuery.CallerRunID, U14): each another
	// agent's Generate inside a handler — links, never parenthood: their usage
	// is their own, in no figure of this run. In start order, the first
	// callerLinkedCap (CallerLinkedMore: more were not listed). Absent
	// when none;
	// CallerLinkedUnknown says the read failed (absent, the list would
	// read as "none").
	CallerLinked        []runRow `json:"caller_linked,omitempty"`
	CallerLinkedMore    bool     `json:"caller_linked_more,omitempty"`
	CallerLinkedUnknown bool     `json:"caller_linked_unknown,omitempty"`
	// Decided is, on a parked run a resume names (resumed_by), each
	// parked call's decision as that resume applied it; Resumes, on the
	// resume (resumed_from), the same calls — the card drawn before its
	// step 0 (U13.2, decisions.go). Absent when the run is neither.
	Decided *decisionDoc `json:"decided,omitempty"`
	Resumes *decisionDoc `json:"resumes,omitempty"`
	// Approvals are the ledger's approval records of the calls this
	// run parked on (pending or decided, with who decided). Absent on
	// a run that never parked, and on one the ledger does not hold.
	Approvals []approvalDoc `json:"approvals,omitempty"`
	// Summarizer is what the summarizer calls filed under this run cost
	// (UX-B-13, U15.1-fix): the compaction markers and SummarizeLeft
	// branch records under it that name summarizer_usage, priced as the
	// session timeline prices its turn (markCost: the recorded
	// summarizer_model's rates, else the run's model's, an estimate).
	// Never in the run's usage or cost_usd. Absent when none, or when
	// the session events could not be read.
	Summarizer *summarizerCost `json:"summarizer,omitempty"`
}

// callerLinkedCap bounds a run page's caller_linked rows.
const callerLinkedCap = 100

// runCompaction is one compaction a run's records name, counts and
// hash only: a run-scope view (scope "run": the PrepareStep rewrite of
// one step's request — index, step and the replaced transcript range
// [from_seq, to_seq), seq being the message's position in the
// concatenated growth records) or thread's session marker (scope
// "session": reason, the counts and the token estimates; no index,
// step or range). A view's messages are not here: the page reads the
// replaced range from the transcript route it already holds, and the
// export carries the view's body (the compactions block).
type runCompaction struct {
	Scope        string `json:"scope"`
	Index        *int64 `json:"index,omitempty"`
	Step         *int   `json:"step,omitempty"`
	FromSeq      *int64 `json:"from_seq,omitempty"`
	ToSeq        *int64 `json:"to_seq,omitempty"`
	Hash         string `json:"hash"`
	Replaced     int    `json:"replaced"`
	Entries      int    `json:"entries"`
	TokensBefore int64  `json:"tokens_before,omitempty"`
	TokensAfter  int64  `json:"tokens_after,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// runCompactions maps DB.Compactions onto the run page's DTO.
func runCompactions(cs []obsdb.Compaction) []runCompaction {
	out := make([]runCompaction, 0, len(cs))
	for _, c := range cs {
		rc := runCompaction{Scope: c.Scope, Hash: c.Hash, Replaced: c.Replaced, Entries: c.Entries,
			TokensBefore: c.TokensBefore, TokensAfter: c.TokensAfter, Reason: c.Reason}
		if c.Scope != obsdb.CompactionSession {
			idx, step, from, to := c.Index, c.Step, c.FromSeq, c.ToSeq
			rc.Index, rc.Step, rc.FromSeq, rc.ToSeq = &idx, &step, &from, &to
		}
		out = append(out, rc)
	}
	return out
}

// posEvent is one event in a paged stream: its 0-based position and
// time beside the event itself (S4.3's EventsPage entry). Attrs is the
// stored record's weft.content.* attributes and nothing else — what
// the destination's chain did to the content (ADR 0028 §11: stripped,
// a cap's truncated_bytes); absent when it did nothing.
type posEvent struct {
	Pos   int64           `json:"pos"`
	Time  time.Time       `json:"time"`
	Event json.RawMessage `json:"event"`
	Attrs map[string]any  `json:"attrs,omitempty"`
}

// Content attribute keys a posEvent and a live record frame carry.
const (
	attrContent   = "weft.content"
	attrTruncated = "weft.content.truncated_bytes"
)

// contentFull is the core's weft.content mark on an event emitted with
// its content: the content as emitted, no hole — the one value the
// attrs object leaves out ("none", the core's own capture-off mark,
// and "stripped", a content-off chain's, are kept).
const contentFull = "full"

// contentAttrs is the attrs object of a stored event: nil when the
// chain left the content as emitted.
func contentAttrs(content string, truncated int64) map[string]any {
	if content == contentFull {
		content = ""
	}
	if content == "" && truncated <= 0 {
		return nil
	}
	out := map[string]any{}
	if content != "" {
		out[attrContent] = content
	}
	if truncated > 0 {
		out[attrTruncated] = truncated
	}
	return out
}

// contentAttrsOf limits an ingested record's attributes to the
// weft.content.* keys (the same object posEvent carries): a number
// arrives as int64, float64 or a numeric string and leaves as an
// integer; nil when there are none.
func contentAttrsOf(attrs map[string]any) map[string]any {
	var out map[string]any
	for k, v := range attrs {
		if k != attrContent && !strings.HasPrefix(k, attrContent+".") || k == attrContent && v == contentFull {
			continue
		}
		if k == attrTruncated {
			var n int64
			switch x := v.(type) {
			case int64:
				n = x
			case float64:
				n = int64(x)
			case string:
				n, _ = strconv.ParseInt(x, 10, 64)
			}
			if n <= 0 {
				continue
			}
			v = n
		}
		if out == nil {
			out = map[string]any{}
		}
		out[k] = v
	}
	return out
}

// posEventOf is the API's event row of a stored event.
func posEventOf(pe obsdb.PosEvent) posEvent {
	return posEvent{Pos: pe.Pos, Time: pe.Time, Event: pe.Event, Attrs: contentAttrs(pe.Content, pe.TruncatedBytes)}
}

type eventsPage struct {
	// Events is the page's slice of the run's durable stream, in pos
	// order. Empty (not null) past the end.
	Events []posEvent `json:"events"`
	// NextAfter is the first position of the next page when more
	// buffered events remain; else null.
	NextAfter *int64 `json:"next_after"`
	// Done is true whenever the run reads terminal at derivation time
	// (succeeded, failed, or interrupted — never running), even on a
	// partial page with next_after set: it says the poll cadence can
	// stop, not that every event has been returned. next_after is the
	// paging cursor — follow it (not done) until it reads null. A
	// settling run (its root span stored, its run_finish not, heard
	// from within 30 s: obsdb.RunRow.Settling) is not done yet — the
	// records behind its root may still land.
	Done bool `json:"done"`
	// Gaps are durable positions missing below the high-water mark: a
	// lost batch, never a delta (D3) — the fold's input stays
	// contiguous unless something was dropped in transit.
	Gaps []int64 `json:"gaps"`
	// The badge, on a derived run's page alone (derivedBadge): it has
	// no events by construction, and says so rather than read empty.
	badgeFields
}

// transcriptBatch is one messages record: the body at its index, the
// step it joined and whether it is the run's input — all three as
// obsdb stored them (ADR 0028 §8), never derived from the order of the
// batches. Step is -1 when the record carried no weft.step.index (a
// ClickHouse row written before migration 0004, a producer that never
// stamped it); such a batch says so with Badge "not_recorded", and a
// client that places it anyway infers the step and marks the result
// derived (ADR 0028 §11's closed table). A batch whose input flag the
// backend inferred carries Badge "derived".
type transcriptBatch struct {
	Index    int64           `json:"index"`
	Step     int             `json:"step"`
	Input    bool            `json:"input"`
	Badge    string          `json:"badge,omitempty"`
	Messages json.RawMessage `json:"messages"`
}

type transcript struct {
	Batches []transcriptBatch `json:"batches"`
}

// transcriptAsOf is /v1/runs/{id}/transcript?step=N (ADR 0029): the
// bare route's batches, then the messages step N's model call carried
// — the record's truth, assembled by obsdb.MessagesAsOf, and the replay
// prefix for from_step N > 0. (from_step 0 re-runs step 0's PrepareStep
// over the run's original input, so at N = 0 a compacted answer here is
// not the replay's prefix.) CompactedAt names the run-scope view step
// N's request carried (counts, range and hash, as the run page serves
// compactions), null when the request carried the plain transcript.
// The badge is "derived" when no request record placed the messages (a
// run written before ADR 0028: the from_step cut rule did).
type transcriptAsOf struct {
	transcript
	Step        int            `json:"step"`
	Messages    []core.Message `json:"messages"`
	CompactedAt *compactedNote `json:"compacted_at"`
	badgeFields
}

// spanStatus names an OTLP status code the way a reader expects it.
func spanStatus(code int) string {
	switch code {
	case 1:
		return "ok"
	case 2:
		return "error"
	default:
		return "unset"
	}
}

// spanKindName names an OTLP span kind the way a reader expects it
// (S4.3's example writes "kind": "client", not the wire int) — the
// same mapping spanStatus makes for the status code.
func spanKindName(kind int) string {
	switch kind {
	case 1:
		return "internal"
	case 2:
		return "server"
	case 3:
		return "client"
	case 4:
		return "producer"
	case 5:
		return "consumer"
	default:
		return "unspecified"
	}
}

type spanDTO struct {
	TraceID       string         `json:"trace_id"`
	SpanID        string         `json:"span_id"`
	ParentSpanID  string         `json:"parent_span_id"`
	Name          string         `json:"name"`
	Kind          string         `json:"kind"`
	Start         time.Time      `json:"start"`
	End           time.Time      `json:"end"`
	Status        string         `json:"status"`
	StatusMessage string         `json:"status_message"`
	Service       string         `json:"service"`
	Attrs         map[string]any `json:"attrs"`
	Events        []spanEventDTO `json:"events"`
	// RunID is the run the span belongs to: on /v1/runs/{id}/spans the
	// run's (every span), with ?tree=1 each descendant's own; absent on
	// /v1/traces/{id}, whose spans' weft.run.id is in attrs.
	// ParentRunID is that run's parent, on ?tree=1 only, absent when
	// none is known. A tree's spans are keyed by run_id + span_id.
	RunID       string `json:"run_id,omitempty"`
	ParentRunID string `json:"parent_run_id,omitempty"`
}

type spanEventDTO struct {
	Time  time.Time      `json:"time"`
	Name  string         `json:"name"`
	Attrs map[string]any `json:"attrs"`
}

type spansDoc struct {
	Spans []spanDTO `json:"spans"`
}

func spans(in []obsdb.Span) spansDoc {

	out := spansDoc{Spans: make([]spanDTO, 0, len(in))}
	for _, s := range in {
		dto := spanDTO{
			TraceID: s.TraceID, SpanID: s.SpanID, ParentSpanID: s.ParentSpanID,
			Name: s.Name, Kind: spanKindName(s.Kind), Start: s.Start, End: s.End,
			Status: spanStatus(s.StatusCode), StatusMessage: s.StatusMessage,
			Service: s.Service, Attrs: s.Attrs, Events: []spanEventDTO{},
		}
		if dto.Attrs == nil {
			dto.Attrs = map[string]any{}
		}
		for _, ev := range s.Events {
			dto.Events = append(dto.Events, spanEventDTO{Time: ev.Time, Name: ev.Name, Attrs: ev.Attrs})
		}
		out.Spans = append(out.Spans, dto)
	}
	return out
}

// sessionRow is one thread: turns, usage, first/last seen, the newest
// turn's status (S4.3) — its outcome (obsdb.OutcomeOf, the session
// page's word and SessionQuery.Status's rule, so a row and ?status=
// agree): succeeded, failed, running or interrupted, else cancelled,
// ended (thread's busy policy), parked (an open park) or resumed (a
// decided one), which no ?status= keeps.
type sessionRow struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace,omitempty"` // with id, the session's identity; absent for none
	PublicID  string `json:"public_id"`
	Agent     string `json:"agent"`
	// Turns counts the session's turns as a person counts them: a run
	// that resumes a parked one continues its turn. Runs counts every
	// run (turns plus resumes).
	Turns     int       `json:"turns"`
	Runs      int       `json:"runs"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Status is the trace store's word for the newest turn
	// (obsdb.TurnStatus); DisplayStatus the one word a list draws
	// (a run's display_status words): the ledger's where it holds a turn
	// the trace store does not show yet — queued, or waiting on a
	// person — else the outcome's (ended and dropped read cancelled,
	// unknown interrupted).
	Status        string     `json:"status"`
	DisplayStatus string     `json:"display_status"`
	Usage         core.Usage `json:"usage"`
	// SummarizerUsage is what weft/thread's summarizer model calls cost
	// the session (obsdb.SessionRow.SummarizerUsage, record contract §6):
	// apart from usage, never folded into it nor priced here (U15.1).
	// Absent when the session summarized nothing.
	SummarizerUsage *core.Usage `json:"summarizer_usage,omitempty"`
	// Title is the newest turn's weft.session.title (thread's Title, a
	// label that survives content-off; obsdb.SessionRow.Title), absent
	// when none was set. FirstPrompt is the first turn's prompt_preview,
	// absent when that turn stored no content. The UI titles the row
	// with the first present of the two, else the id (lib/title.ts).
	Title       string `json:"title,omitempty"`
	FirstPrompt string `json:"first_prompt,omitempty"`
	// ContentOff: the first turn was recorded without content
	// (obsdb.SessionRow.ContentOff) — the list says "(content not
	// captured)" for an untitled row instead of its id. Absent when
	// false.
	ContentOff bool `json:"content_off,omitempty"`
	// The turns' state over time (U16; obsdb.SessionRow): pending
	// is how many calls of the newest turn wait for a person; failed_turns the failed turns and ended_turns, apart,
	// the turns thread's busy policy ended (interrupt / rollback, never
	// a failure); cancelled_turns, apart again, the other turns whose
	// context was cancelled (thread.closed, weftbase.cancel, a deadline:
	// no failure, the strip's ⊘); outcomes the newest 40 turns' statuses,
	// oldest first; forked_from_session a forked session's
	// <origin>#<entry>. Each absent when zero / empty.
	Pending     int      `json:"pending,omitempty"`
	FailedTurns int      `json:"failed_turns,omitempty"`
	EndedTurns  int      `json:"ended_turns,omitempty"`
	Cancelled   int      `json:"cancelled_turns,omitempty"`
	Outcomes    []string `json:"outcomes,omitempty"`
	ForkedFrom  string   `json:"forked_from_session,omitempty"`
	// ParentSession and ParentCall are a child session's lineage
	// (obsdb.SessionRow, U14): the session that started it and that
	// session's step that did. Absent for a session no other started.
	ParentSession string `json:"parent_session,omitempty"`
	ParentCall    string `json:"parent_call,omitempty"`
	// ParentTurn is the turn of ParentSession that call was made in.
	ParentTurn int `json:"parent_turn,omitempty"`
	// Derived marks a session every turn of which the reader built from
	// stock OTel GenAI spans (a gen_ai.conversation.id's derived runs,
	// docs/record-contract.md §9; UX-H-35): the list and the session
	// page say "derived (stock OTel)". Read off the runs the cost walk
	// read (sessionCost), absent when false or when that walk failed.
	Derived bool `json:"derived,omitempty"`
	// The session's cost (plan A5): its turns' own + delegated — the
	// session's usage already includes their subagents. A helper's
	// child is another session, with its own row: its cost is on the
	// parent's session document (delegated_sessions_*), never folded in
	// here.
	costFields
}

func sessRow(r obsdb.SessionRow) sessionRow {
	var sum *core.Usage
	if r.SummarizerUsage != (core.Usage{}) {
		u := r.SummarizerUsage
		sum = &u
	}
	pending := 0
	if r.Waiting != nil {
		pending = r.Waiting.Count
	}
	return sessionRow{
		SummarizerUsage: sum,
		ID:              r.ID, Namespace: r.Namespace, PublicID: r.PublicID, Agent: r.Agent, Turns: r.Turns, Runs: r.Runs,
		FirstSeen: r.FirstSeen, LastSeen: r.LastSeen,
		Status: string(r.Status), DisplayStatus: turnDisplay(r.Status), Usage: r.Usage,
		Title: r.Title, FirstPrompt: r.FirstPrompt, ContentOff: r.ContentOff,
		ParentSession: r.ParentSession, ParentCall: r.ParentCall, ParentTurn: r.ParentTurn,
		Pending: pending, FailedTurns: r.FailedTurns, EndedTurns: r.EndedTurns,
		Cancelled: r.CancelledTurns, Outcomes: outcomeWords(r.Outcomes), ForkedFrom: r.ForkedFrom,
	}
}

// turnDisplay is a turn status's display status.
func turnDisplay(st obsdb.TurnStatus) string {
	switch {
	case st == obsdb.TurnEnded || st == obsdb.TurnDropped:
		return displayCancelled
	case slices.Contains(displayStatuses, string(st)):
		return string(st)
	}
	return displayInterrupted
}

// storedSession is a session read whole: its row, its turns in order,
// and their runs, turn after turn.
type storedSession struct {
	obsdb.SessionRow
	turns []obsdb.Turn
	runs  []obsdb.RunRow
}

func (s *Server) storedSession(ctx context.Context, key obsdb.SessionKey) (storedSession, error) {
	row, err := s.db.Session(ctx, key)
	if err != nil {
		return storedSession{}, err
	}
	out := storedSession{SessionRow: row}
	for {
		page, err := s.db.Turns(ctx, obsdb.TurnQuery{Session: key, Offset: len(out.turns), Limit: 500})
		if err != nil {
			return storedSession{}, err
		}
		for _, t := range page.Turns {
			out.runs = append(out.runs, t.Runs...)
		}
		out.turns = append(out.turns, page.Turns...)
		if len(page.Turns) == 0 || len(out.turns) >= page.Total {
			return out, nil
		}
	}
}

// sessionDisplays sets the display_status of session rows from the
// ledger's newest run of each (one read): the ledger's word wins for a
// turn it holds in hand, for one newer than anything the trace store
// has of the session (cancelled or failed while queued), and for one it
// ended after the trace store last heard of the session (a waiting turn
// cancelled, its approval expired into a failure): the trace's own last
// word for that turn — parked, running — is stale. The ledger's sessions
// are the empty namespace's: another namespace's row of the same id is
// not its to word.
func (c *control) sessionDisplays(rows []sessionRow) {
	if !c.controlled() || len(rows) == 0 || c.err != nil {
		return
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Namespace == "" {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	last, err := c.s.ledger.SessionsLast(c.ctx, c.sc, ids)
	if err != nil {
		c.fail(err)
		return
	}
	for i := range rows {
		lr, ok := last[rows[i].ID]
		if !ok || rows[i].Namespace != "" {
			continue
		}
		word := displayStatus(&runRow{}, &lr)
		endedSince := lr.FinishedAt != nil && lr.FinishedAt.After(rows[i].LastSeen)
		if word == displayQueued || word == displayRunning || word == displayWaiting || lr.CreatedAt.After(rows[i].LastSeen) || endedSince {
			rows[i].DisplayStatus = word
		}
	}
}

// outcomeWords is a session row's strip as JSON strings.
func outcomeWords(os []obsdb.TurnStatus) []string {
	out := make([]string, len(os))
	for i, o := range os {
		out[i] = string(o)
	}
	return out
}

type sessionsPage struct {
	Total      int          `json:"total"`
	Sessions   []sessionRow `json:"sessions"`
	NextBefore *time.Time   `json:"next_before"`
	// NextBeforeID pairs with next_before as in runsPage: (last_seen, id).
	// NextBeforeNamespace is the cursor session's, the next page's
	// before_namespace; absent for none.
	NextBeforeNamespace string  `json:"next_before_namespace,omitempty"`
	NextBeforeID        *string `json:"next_before_id"`
}

// sessionDoc is GET /v1/sessions/{id}: the row and its own turns in
// order. Delegated is the
// sessions it delegated (helpers' child sessions, SessionQuery.Parents,
// U14): each a row with its lineage and its own cost, newest first, at
// most delegatedCap (DelegatedMore past it), [] when none;
// DelegatedUnknown says the read failed. DelegatedUsage and the
// delegated_sessions_cost_* figures are their whole tree's — every
// session delegated under this one, at any depth, own + their
// subagents — beside the session's own usage and cost, never folded
// into them (thread's Usage().Delegated, docs/thread-operations.md).
type sessionDoc struct {
	sessionRow
	Runs             []runRow     `json:"runs"`
	Delegated        []sessionRow `json:"delegated"`
	DelegatedMore    bool         `json:"delegated_more,omitempty"`
	DelegatedUnknown bool         `json:"delegated_unknown,omitempty"`
	DelegatedUsage   core.Usage   `json:"delegated_usage"`
	delegatedSessionsFields
}

// delegatedSessionsFields is a session's delegated sessions' bill.
type delegatedSessionsFields struct {
	CostUSD    *float64 `json:"delegated_sessions_cost_usd"`
	CostKnown  bool     `json:"delegated_sessions_cost_known"`
	CostReason string   `json:"delegated_sessions_cost_reason,omitempty"`
	// Cache is cost_fields' cache over the delegated sessions, kept
	// from each visited session's own cost: exact only when every one
	// is exact, not_reported when any one is not (a sum's split would
	// read exact over a session that reported none); absent when
	// nothing was delegated.
	Cache string `json:"delegated_sessions_cache,omitempty"`
}

// delegatedCap bounds a session document's delegated rows, and
// delegatedTreeCap the sessions its delegated figures walk.
const (
	delegatedCap     = 100
	delegatedTreeCap = 500
)

// publicResolution is GET /v1/public/{public_id}: the public id is
// the browser-safe handle; this is where it becomes a session.
type publicResolution struct {
	SessionID string `json:"session_id"`
	Namespace string `json:"namespace,omitempty"`
}

// sessionParam is the session a list's ?session= names, in ?namespace=
// (absent: none); zero without one.
func sessionParam(q url.Values) obsdb.SessionKey {
	if q.Get("session") == "" {
		return obsdb.SessionKey{}
	}
	return obsdb.SessionKey{Namespace: q.Get("namespace"), ID: q.Get("session")}
}

// sessionOf is the session a /v1/sessions/{id} request names: the path's
// id in ?namespace= (absent: none).
func sessionOf(r *http.Request, id string) obsdb.SessionKey {
	return obsdb.SessionKey{Namespace: r.URL.Query().Get("namespace"), ID: id}
}

// session is the row's session.
func (r runRow) session() obsdb.SessionKey {
	return obsdb.SessionKey{Namespace: r.Namespace, ID: r.SessionID}
}

func (r runRow) turnKey() string {
	return obsdb.RunRow{ID: r.ID, TraceID: r.TraceID, Namespace: r.Namespace, SessionID: r.SessionID, Turn: r.Turn}.TurnKey()
}

// ── Handlers ───────────────────────────────────────────────────────

// serveRuns answers /v1/runs (S4.2): agent, status, session,
// public_id, parent ("" top-level only, "*" all, or a run
// id for its children), all (a boolean: true is parent=*, every run,
// subagent children included — a parent id given beside it wins),
// stopped_by (what ended the run, exact — has_tool_call:submit — or, a
// value ending in ':', a prefix: has_tool_call: is every tool-call
// stop), error_type (a failed run's kind, exact: max_steps, cancelled,
// model_error, …), id_prefix (the runs whose id starts with it, byte
// for byte: a pasted short id — the ⌘K palette's lookup, children
// included under all=1), turn_below / turn_above (the runs whose turn
// is below / above it: with session and limit=1, a turn's neighbour and
// total how many lie that side — the run page's turn stepper, O(1)
// rows), oldest (true: oldest first, the cursor paging forward),
// tag.<k>=<v> metadata matches and flow= (the run's weft.flow, U22),
// before (the RFC 3339 paging cursor on started) with before_id (the cursor's run
// id: exact inside a tie) and limit. next_before / next_before_id are
// the next page's before / before_id, null on the last page.
func (s *Server) serveRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := obsdb.RunQuery{
		Agent:       q.Get("agent"),
		Session:     sessionParam(q),
		PublicID:    q.Get("public_id"),
		StoppedBy:   q.Get("stopped_by"),
		ErrorType:   q.Get("error_type"),
		IDPrefix:    q.Get("id_prefix"),
		ParentRunID: parentParam(q),
		Meta:        tagParams(q),
	}
	st, ok := statusParam(w, r, q)
	if !ok {
		return
	}
	query.Status = st
	// A lookup by id prefix and a run's children read every run as it
	// is unless chains says otherwise; every other list is one row per
	// logical run.
	raw := query.IDPrefix != "" || (query.ParentRunID != "" && query.ParentRunID != "*")
	v, ok := viewParams(w, r, q, &query.Status, raw)
	if !ok {
		return
	}
	v.mapped = v.mapped || query.Status != ""
	if v := q.Get("all"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badRequest(w, r, "all must be true or false (1 or 0)")
			return
		}
		if b && query.ParentRunID == "" {
			query.ParentRunID = "*"
		}
	}
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, r, "before must be RFC 3339: "+err.Error())
			return
		}
		query.Before = t
		query.BeforeID = q.Get("before_id")
	}
	for name, dst := range map[string]*int{"turn_below": &query.TurnBelow, "turn_above": &query.TurnAbove} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				badRequest(w, r, name+" must be a positive turn number")
				return
			}
			*dst = n
		}
	}
	if v := q.Get("oldest"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badRequest(w, r, "oldest must be true or false (1 or 0)")
			return
		}
		query.Oldest = b
	}
	limit, ok := limitParam(w, r, q)
	if !ok {
		return
	}
	query.Limit = limit
	if class := q.Get("error_class"); class != "" {
		// A failure class (/v1/runs?q= (search)'s facet value): its texts among
		// the runs the other filters keep (capability stats).
		sq := obsdb.SearchQuery{RunQuery: query}
		if _, ok := s.errorClasses(w, r, &sq, class, false); !ok {
			return
		}
		query.Errs = sq.Errs
	}

	// With a view that folds, the store is read until limit rows are
	// kept (or it ends): the cursor then names the last store row read,
	// whether or not it was kept.
	want := obsdb.LimitOf(query.Limit)
	ctl := s.control(r)
	qq, withQueued := s.queuedQuery(ctl, query, v)
	if v.display == displayQueued {
		if !withQueued {
			writeJSON(w, r, http.StatusOK, runsPage{Runs: []runRow{}, TotalExact: true})
			return
		}
		s.serveQueuedRuns(w, r, ctl, qq, v, want)
		return
	}
	if v.folds() {
		query.Limit = max(want, fillStorePage) // fewer, larger reads behind a fold
	}
	out := runsPage{Runs: make([]runRow, 0, want), TotalExact: true}
	c := s.coster(r.Context())
	first := query.Before.IsZero()
	exhausted := false
	deadline := s.now().Add(fillBudget)
	for scans := 0; ; scans++ {
		page, err := s.db.Runs(r.Context(), query)
		if err != nil {
			dbError(w, r, "runs", "", err)
			return
		}
		if scans == 0 {
			out.Total = page.Total
		}
		c.primeTrees(page.Runs)
		rows := make([]runRow, 0, len(page.Runs))
		for _, rec := range page.Runs {
			rows = append(rows, c.row(rec))
		}
		ctl.decorate(rows)
		v.prepare(ctl, c, rows)
		if ctl.unavailable(w, r) {
			return
		}
		cut := -1
		for i, row := range rows {
			if kept, ok := v.keep(ctl, c, row); ok {
				out.Runs = append(out.Runs, kept)
			}
			if v.folds() && len(out.Runs) >= want && i < len(rows)-1 {
				cut = i
				break
			}
		}
		switch {
		case cut >= 0:
			// The page was cut inside a store page: resume after the
			// last row read.
			at, id := page.Runs[cut].Started, page.Runs[cut].ID
			out.NextBefore, out.NextBeforeID = &at, &id
		case page.NextBefore != nil:
			// The cursor is the database's own: it knows whether the
			// page was cut at its limit (a page may exceed the limit by
			// the runs tied on the cursor time).
			next := *page.NextBefore
			out.NextBefore = &next
			if page.NextBeforeID != "" {
				id := page.NextBeforeID
				out.NextBeforeID = &id
			}
		default:
			out.NextBefore, out.NextBeforeID = nil, nil
			exhausted = true
		}
		if !v.folds() || cut >= 0 || exhausted || len(out.Runs) >= want {
			break
		}
		if scans+1 >= fillScanPages || !s.now().Before(deadline) {
			out.Partial = true // the page ends short, its cursor where the read stopped
			break
		}
		query.Before, query.BeforeID = *out.NextBefore, ""
		if out.NextBeforeID != nil {
			query.BeforeID = *out.NextBeforeID
		}
	}
	queuedAll := true
	if withQueued {
		// The queued runs no trace names yet, merged by start: read from
		// the request's own cursor, kept where they fall before the
		// trace store's, counted exactly.
		qq.Limit = want
		queued, qTotal, err := s.ledger.Queued(r.Context(), ctl.sc, qq)
		if err != nil {
			ctl.fail(err)
		}
		rows := make([]runRow, 0, len(queued))
		seen := map[string]bool{}
		for _, row := range out.Runs {
			seen[row.ID] = true
		}
		for _, lr := range queued {
			if !seen[lr.ID] {
				rows = append(rows, ctl.ledgerRow(lr))
			}
		}
		if ctl.unavailable(w, r) {
			return
		}
		before := len(out.Runs) + len(rows)
		mergeQueued(&out, rows, want, query.Oldest, len(queued) == want)
		queuedAll = len(queued) < want && len(out.Runs) == before
		out.Total += qTotal
	}
	if v.folds() {
		// The store counted its own match, before the fold: an upper
		// bound, exact only when this answer holds every row there is.
		// (Without a fold both counts are exact as they stand.)
		out.TotalExact = first && exhausted && queuedAll && out.NextBefore == nil
		if out.TotalExact {
			out.Total = len(out.Runs)
		}
	}
	// The marks only on a page the request narrowed to a conversation.
	if q.Get("public_id") != "" || q.Get("session") != "" {
		out.TurnMarksCapped = s.turnMarks(r.Context(), out.Runs)
	}
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, out)
}

// turnMarksSessions bounds the sessions one runs page reads turn marks
// for: a conversation's page holds one or a few; turnMarksPages the
// pages of SessionEvents' MaxSessionEventLimit one read follows before
// it stops and says so.
const (
	turnMarksSessions = 50
	turnMarksPages    = 10
)

// turnMarkKinds are the session events a turn mark reads: the
// compaction markers (⌗) and the interrupt records (ended_by).
var turnMarkKinds = []string{obsdb.RecordCompaction, "interrupt"}

// turnMarks fills a conversation page's session turns' marks
// (runRow.SessionCompactions, EndedBy / EndedByTurn / EndedKind; U16,
// U16-fix): per session on the page (the first
// turnMarksSessions), its compaction markers and interrupt records
// under the page's turns — one SessionEvents read with those kinds,
// paged by offset while Total says more. What it could not read is the returned hole (nil when
// none): a turn left unmarked is said, never a chip drawn wrong — past
// a bound, or when a read fails (its turns' marks absent and counted in
// the hole, the failure logged at Debug), on its first page or a later
// one.
func (s *Server) turnMarks(ctx context.Context, rows []runRow) *treeHole {
	bySession := map[obsdb.SessionKey][]int{}
	var order []obsdb.SessionKey
	skipped := 0
	for i, r := range rows {
		if r.SessionID == "" {
			continue
		}
		idx, ok := bySession[r.session()]
		if !ok {
			if len(order) == turnMarksSessions {
				skipped++ // a session past the bound: its turns unmarked
				continue
			}
			order = append(order, r.session())
		}
		bySession[r.session()] = append(idx, i)
	}
	if len(order) == 0 {
		return capHole(skipped)
	}
	if er, ok := s.db.(obsdb.SessionEventReader); ok {
		for _, sid := range order {
			// A turn's marks are its last run's on the page.
			byTurn := map[string]int{}
			for _, i := range bySession[sid] {
				k := rows[i].turnKey()
				if j, ok := byTurn[k]; !ok || rows[i].Started.After(rows[j].Started) {
					byTurn[k] = i
				}
			}
			read, total, failed := 0, 0, false
			for range turnMarksPages {
				page, err := er.SessionEvents(ctx, obsdb.SessionEventQuery{Session: sid, TurnKeys: slices.Collect(maps.Keys(byTurn)),
					Kinds: turnMarkKinds, Offset: read, Limit: obsdb.MaxSessionEventLimit})
				if err != nil {
					slog.DebugContext(ctx, "weftbase: a page's turn marks could not be read", "session", sid.String(), "err", err)
					failed = true
					break
				}
				total = page.Total
				for _, ev := range page.Events {
					if i, ok := byTurn[ev.TurnKey]; ok {
						markTurn(&rows[i], ev)
					}
				}
				read += len(page.Events)
				if len(page.Events) == 0 || read >= total {
					break
				}
			}
			if failed || read < total {
				skipped += len(bySession[sid])
			}
		}
	}
	return capHole(min(skipped, len(rows)))
}

// markTurn adds one session event to its turn's marks: a compaction
// marker counts, an interrupt record that felled the turn (target run)
// names what ended it — its first, should two arrive.
func markTurn(r *runRow, ev obsdb.SessionEvent) {
	switch obsdb.SessionEventKind(ev) {
	case obsdb.RecordCompaction:
		r.SessionCompactions++
	case "interrupt":
		var f struct {
			Policy string `json:"policy"`
			Target string `json:"target"`
			ByRun  string `json:"by_run"`
			ByTurn int    `json:"by_turn"`
		}
		if r.EndedKind != "" || json.Unmarshal(ev.Body, &f) != nil || (f.Target != "" && f.Target != "run") {
			return
		}
		r.EndedBy, r.EndedByTurn, r.EndedKind = f.ByRun, f.ByTurn, f.Policy
	}
}

// capHole is the turn marks' hole for n turns left without their
// marks, nil for none.
func capHole(n int) *treeHole {
	if n == 0 {
		return nil
	}
	return &treeHole{
		Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap), Count: n,
		Reason: fmt.Sprintf("this page's turn marks (compacted, ended by, delegated) were not all read: %d %s may lack theirs, nothing was lost", n, map[bool]string{true: "turn", false: "turns"}[n == 1]),
		Fix:    "open the session's timeline (sessions/{id}/timeline), or narrow the page by session",
	}
}

// statusParam is the one status parser of /v1/runs and /v1/runs?q= (search)
// (I3, issue 003): "" any; a word of obsdb.StatusWords — the derived
// four and the read-time parked and cancelled, which the backends map
// onto stored columns (docs/record-contract.md §6); anything else a 400
// naming the allowed words, never an empty list for a typo.
func statusParam(w http.ResponseWriter, r *http.Request, q map[string][]string) (obsdb.Status, bool) {
	var v string
	if vs := q["status"]; len(vs) > 0 {
		v = vs[0]
	}
	st, err := obsdb.ParseStatus(v)
	if err != nil {
		badRequest(w, r, err.Error())
		return "", false
	}
	return st, true
}

// parentParam resolves the parent query param onto RunQuery.ParentRunID,
// whose zero value already means "top-level only" (obsdb.RunQuery):
// absent → top-level; "*" → every run; a concrete id → that run's
// children.
func parentParam(q map[string][]string) string {
	vs, ok := q["parent"]
	if !ok || len(vs) == 0 || vs[0] == "" {
		return ""
	}
	if vs[0] == "*" {
		return "*"
	}
	return vs[0]
}

// tagParams collects the tag.<k>=<v> metadata matches (the row's
// metadata — what the store era called tags; core.Metadata and
// thread's session keys land here) and flow=<f>, the run's weft.flow
// (scope.FlowKey: a scope's flow is run metadata, U22). An empty value
// is no filter.
func tagParams(q map[string][]string) map[string]string {
	var meta map[string]string
	add := func(k, v string) {
		if v == "" {
			return
		}
		if meta == nil {
			meta = map[string]string{}
		}
		meta[k] = v
	}
	for k, vs := range q {
		if name, ok := strings.CutPrefix(k, "tag."); ok && name != "" && len(vs) > 0 {
			add(name, vs[0])
		}
	}
	if vs := q["flow"]; len(vs) > 0 {
		add(flowKey, vs[0])
	}
	return meta
}

// flowKey is scope.FlowKey, the metadata key a scope's flow is
// stamped under (TestFlowKeyIsScopes pins the two together).
const flowKey = "weft.flow"

// limitParam parses the shared limit parameter: a non-negative
// integer, 0 for the default.
func limitParam(w http.ResponseWriter, r *http.Request, q map[string][]string) (int, bool) {
	vs, ok := q["limit"]
	if !ok || len(vs) == 0 || vs[0] == "" {
		return 0, true
	}
	n, err := strconv.Atoi(vs[0])
	if err != nil || n < 0 {
		badRequest(w, r, "limit must be a non-negative integer")
		return 0, false
	}
	return n, true
}

// serveRun answers /v1/runs/{id}: the row, the child runs (obsdb's
// Run detail carries both) and the run's compactions (runPage). Events are deliberately not here — they
// are paged (ADR 0018 §8).
func (s *Server) serveRun(w http.ResponseWriter, r *http.Request, id string) {
	det, err := s.db.Run(r.Context(), id)
	if err != nil {
		if errors.Is(err, obsdb.ErrNotFound) {
			// A run the ledger admitted and no trace names yet (queued).
			ctl := s.control(r)
			if s.serveLedgerRun(w, r, ctl, id) || ctl.unavailable(w, r) {
				return
			}
		}
		dbError(w, r, "run", id, err)
		return
	}
	c := s.coster(r.Context())
	c.prime(det.ID, det.Children)
	c.primeTrees(c.kids[det.ID])
	doc := runDoc{runRow: c.row(det.RunRow), Children: s.childRows(r.Context(), c, c.kids[det.ID])}
	doc.ChildrenTotal, doc.ChildrenTotalTruncated = c.under(det.ID, 0)
	ctl := s.control(r)
	ctl.decorate(doc.Children)
	one := []runRow{doc.runRow}
	ctl.decorate(one)
	doc.runRow = one[0]
	if doc.Chain = ctl.chain(c, doc.runRow); doc.Chain != nil {
		doc.ApprovalsOutcome = doc.Chain.ApprovalsOutcome
	}
	doc.LogWarn, doc.LogError, doc.LogsCapped = s.logCounts(r.Context(), id)
	holes, err := s.runHoles(r.Context(), det.RunRow)
	if err != nil {
		dbError(w, r, "run", id, err)
		return
	}
	doc.Holes = holes
	comps, err := s.db.Compactions(r.Context(), id)
	if err != nil {
		dbError(w, r, "compactions of run", id, err)
		return
	}
	page := runPage{runDoc: doc, Compactions: runCompactions(comps),
		ManifestAvailable: s.manifestAvailable(r.Context(), det.ManifestHash)}
	s.callerLinked(r.Context(), c, id, &page)
	s.runDecisions(r, det.RunRow, &page)
	ctl.approvals(&page)
	page.Summarizer = s.runSummarizer(r, det.RunRow)
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, page)
}

// runSummarizer is a session run's summarizer figure (runPage's
// Summarizer): the session events filed under its turn — one bounded
// read — that name a summarizer call, each priced by
// markCost at the run's model as the stand-in. nil for a run of no
// session, a database without session events, a failed read (logged:
// reporting never fails the run document) or no summarizer call.
func (s *Server) runSummarizer(r *http.Request, rr obsdb.RunRow) *summarizerCost {
	er, ok := s.db.(obsdb.SessionEventReader)
	if !ok || rr.SessionID == "" {
		return nil
	}
	page, err := er.SessionEvents(r.Context(), obsdb.SessionEventQuery{Session: rr.Session(),
		TurnKeys: []string{rr.TurnKey()}, Limit: obsdb.MaxSessionEventLimit})
	if err != nil {
		slog.Default().DebugContext(r.Context(), "weftbase: a run's summarizer marks could not be read", "run", rr.ID, "err", err)
		return nil
	}
	mb := &markBuilder{session: rr.Session()}
	at := core.ModelInfo{Provider: rr.Provider, Name: rr.Model}
	var sum summarizerSum
	for _, e := range page.Events {
		m, ok := mb.mark(e)
		if !ok {
			continue
		}
		if u, mi, ok := markSummarizer(m); ok {
			sum.add(u, s.markCost(u, mi, at))
		}
	}
	if sum.n == 0 {
		return nil
	}
	return sum.figure()
}

// callerLinked fills a run page's caller_linked rows (U14): the runs
// whose weft.caller.run.id names the run, oldest first, at most
// callerLinkedCap. The rows' subagent trees are primed before they are
// priced: one children read per tree level, not one per row.
func (s *Server) callerLinked(ctx context.Context, c *coster, id string, out *runPage) {
	q := obsdb.RunQuery{CallerRunID: id, ParentRunID: "*", Oldest: true, Limit: callerLinkedCap}
	page, err := s.db.Runs(ctx, q)
	if err != nil {
		slog.DebugContext(ctx, "weftbase: a run's caller-linked runs could not be read", "run", id, "err", err)
		out.CallerLinkedUnknown = true
		return
	}
	recs := page.Runs
	if len(recs) > callerLinkedCap { // the ties a page carries past its limit
		recs = recs[:callerLinkedCap]
	}
	out.CallerLinkedMore = page.Total > len(recs)
	c.primeTrees(recs)
	for _, rec := range recs {
		out.CallerLinked = append(out.CallerLinked, c.row(rec))
	}
}

// childRows is a run document's children[] rows, each with its own
// runHoles (plan A10) — the run page's and the export's; kids are the
// coster's primed ones, never det.Children. A child whose
// holes cannot be read goes out without them: one unreadable child
// never fails its parent's page.
func (s *Server) childRows(ctx context.Context, c *coster, kids []obsdb.RunRow) []runRow {
	out := make([]runRow, 0, len(kids))
	for _, kid := range kids {
		kr := c.row(kid)
		if kh, err := s.runHoles(ctx, kid); err == nil {
			kr.Holes = kh
		}
		out = append(out, kr)
	}
	return out
}

// lostEvents is the one rule for a run none of whose events was stored
// (EventCount 0) — the run document's holes and the export's events
// block (its first) alike, in the table's order:
//
//   - gap, cause events_lost: the root span says the core emitted M
//     events (weft.run.events, U5) — "M of M events were lost — every
//     one", the counted words in place of the two guesses below;
//   - gap: the row counts request records (the records arrived, the
//     events beside them did not), or counts steps with no span to
//     have counted them (a row whose events were dropped);
//   - not_recorded, cause no_logger: spans hold the run and no record of
//     it was stored — the app exported spans only
//     (obsdb.LostRecordsHole, docs/record-contract.md §7).
//
// Nothing for a run with events, a running one (in flight) or a
// settling one (obsdb.RunRow.Settling: its records may trail its stored
// root span — decided once the window has passed). A derived run (obsdb.RunRow.Derived) has none by construction: its one
// badge is derivedBadge's — derived is a stock-span run's alone, never
// a weft run's whose records are missing.
func lostEvents(rec obsdb.RunRow, hasSpans bool) []badgeFields {
	if rec.EventCount > 0 || rec.Status == obsdb.StatusRunning || rec.Settling {
		return nil
	}
	if rec.Derived {
		return []badgeFields{derivedBadge()}
	}
	var out []badgeFields
	if h, cause := obsdb.EventsLostHole(rec); h != "" {
		// The root counts what was emitted (U5): every one was lost, in
		// numbers — the counted words replace the guesses below.
		b := badgeFor(h, cause)
		return []badgeFields{{Badge: string(h), Reason: obsdb.EventsLostReason(rec, 0), Fix: b.Fix}}
	}
	if rec.RequestCount > 0 || (rec.Steps > 0 && !hasSpans) {
		out = append(out, badgeFields{Badge: string(obsdb.HoleGap),
			Reason: "the run counts steps or model calls, but none of its events was stored: a destination dropped them",
			Fix:    holeFix(obsdb.HoleGap)})
	}
	if h, cause := obsdb.LostRecordsHole(rec, hasSpans); h != "" {
		out = append(out, badgeFor(h, cause))
	}
	return out
}

// runHoles is the run's own holes, from what obsdb can tell about the
// whole run (ADR 0028 §11; plan A3):
//
//   - derived: a run built from stock spans (obsdb.RunRow.Derived,
//     docs/record-contract.md §9) — derivedBadge's words, first, so
//     every later reason for the badge yields to it;
//   - not_recorded: no stored record beside its spans (lostEvents,
//     cause no_logger: the app exported spans only) — read first, so
//     its words win over RequestsHole's for the same badge; else
//     RequestsHole — written before the request record;
//   - interrupted: the derived status (obsdb.InterruptedAfter);
//   - gap: no stored event (lostEvents) — counted steps or requests
//     whose events were dropped;
//   - gap, cause events_lost: the root span says the core emitted M
//     events (weft.run.events, U5) and fewer are stored — "N of M events
//     were lost", split into positions missing below the last stored
//     one and the run's tail ("the last K events were lost"), the
//     counter-hole words below folded in (obsdb.EventsLostHole through
//     TailLostHole, obsdb.EventsLostReason; raised once the run stopped
//     settling);
//   - gap, cause tail_lost: a root without the count (a weft before U5)
//     ended (succeeded) with events stored and no run_finish — a
//     destination dropped the record tail (obsdb.TailLostHole's
//     fallback; raised once the run stopped settling);
//   - gap, cause messages_lost: the root span says the core emitted N
//     growth messages records (weft.run.messages) and the store holds
//     some but fewer — "K of N transcript batches were lost"
//     (obsdb.MessagesLostHole, obsdb.MessagesLostReason; none stored is
//     never called lost: a content-off destination stores none);
//   - stripped: its events came through a content-off chain, or the
//     core captured none (the run_start's weft.content: stripped or
//     none);
//   - gap: event positions missing below the run's high-water mark
//     (EventPage.Gaps) once the run is no longer running or settling —
//     a live run's missing positions may still be in flight — and only
//     where the root carries no count (the counted gap says them);
//   - derived: a replay whose prefix no request record
//     placed — its weft.replay.view metadata (ADR 0029 §2) is derived
//     or unknown (replayViewHole); never a child run, which inherits
//     the mark but not the prefix.
//
// One one-event read answers the last two; truncated, redacted,
// max_tokens and compacted are facts of an event or a step, badged
// there.
func (s *Server) runHoles(ctx context.Context, rec obsdb.RunRow) ([]stepHole, error) {
	holes := holeSet{}
	if rec.Derived {
		b := derivedBadge()
		holes.add(obsdb.HoleDerived, b.Reason, b.Fix)
	}
	if rec.EventCount == 0 && rec.Status != obsdb.StatusRunning {
		sp, err := s.db.RunSpans(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range lostEvents(rec, len(sp) > 0) {
			holes.add(obsdb.Hole(b.Badge), b.Reason, b.Fix)
		}
	}
	// The counted gap (U5, cause events_lost) is worded below, where the
	// event walk gives the positions missing under the high-water mark.
	tailHole, tailCause := obsdb.TailLostHole(rec)
	if tailHole != "" && tailCause != obsdb.CauseEventsLost {
		b := badgeFor(tailHole, tailCause)
		holes.add(tailHole, b.Reason, b.Fix)
	}
	if h := rec.RequestsHole(); h != "" {
		holes.note(h)
	}
	if rec.Status == obsdb.StatusInterrupted {
		holes.note(obsdb.HoleInterrupted)
	}
	if reason, fix := replayViewHole(rec); reason != "" {
		holes.also(obsdb.HoleDerived, reason, fix)
	}
	if n := rec.Problems.MetadataDropped; n > 0 {
		// The core's metadata limits dropped pairs (UX-E-42): the
		// table's truncated hole, cause metadata_cap, counted.
		b := badgeFor(obsdb.HoleTruncated, obsdb.CauseMetadataCap)
		holes.also(obsdb.HoleTruncated, obsdb.MetadataCapReason(n), b.Fix)
	}

	if rec.EventCount > 0 {
		page, err := s.db.Events(ctx, rec.ID, -1, 1)
		if err != nil {
			return nil, err
		}
		if len(page.Events) > 0 && (page.Events[0].Content == "stripped" || page.Events[0].Content == "none") {
			holes.note(obsdb.HoleStripped)
		}
		if tailCause == obsdb.CauseEventsLost {
			// "N of M events were lost", split into the positions missing
			// below the last stored one and the run's tail above it — one
			// badge, the counter-hole words folded in.
			below := len(page.Gaps)
			if below >= obsdb.MaxGaps {
				below = -1 // the walk was cut: the split is not known
			}
			b := badgeFor(tailHole, tailCause)
			holes.add(tailHole, obsdb.EventsLostReason(rec, below), b.Fix)
		} else if len(page.Gaps) > 0 && rec.Status != obsdb.StatusRunning && !rec.Settling {
			n := strconv.Itoa(len(page.Gaps))
			if len(page.Gaps) >= obsdb.MaxGaps {
				n += "+"
			}
			// also: a run that lost its record tail (TailLostHole's gap,
			// added above) and a mid-run batch says both reasons.
			holes.also(obsdb.HoleGap, n+" of the run's event positions are missing: a destination dropped a batch", holeFix(obsdb.HoleGap))
		}
	}
	if h, cause := obsdb.MessagesLostHole(rec); h != "" {
		// Transcript batches the root counts and the store lacks (R7-prep):
		// "K of N transcript batches were lost" — last, so an events gap
		// keeps its words first and this one joins it, never in its place.
		b := badgeFor(h, cause)
		holes.also(h, obsdb.MessagesLostReason(rec), b.Fix)
	}
	return holes.list(), nil
}

// attrReplayView is the runtime's mark on a replay from a
// step > 0 (ADR 0029 §2): transcript | compacted:<index> | derived |
// unknown — how its prefix knows what the source's model saw there.
const attrReplayView = "weft.replay.view"

// replayViewHole is a replay's derived hole when its prefix is not the
// request record's (weft.replay.view derived or unknown): the reason
// and fix the run's holes carry, "" for any other run. A truncation the
// user cannot see is a hole with a reason: the replay ran, but on a
// prefix that may not be what the source's model saw.
//
// A child run is never one: core's metadata is inherited, so a
// Subagent child of a replay — or a run its tool call started (a
// nested Generate: caller_run_id) — carries the
// parent's weft.replay.view and weft.forked_from, but its input is its
// tool call's arguments, not a cut prefix — the hole is the parent's
// alone.
func replayViewHole(rec obsdb.RunRow) (reason, fix string) {
	if rec.ParentRunID != "" || rec.CallerRunID != "" {
		return "", ""
	}
	at := "its source step"
	if _, step, ok := strings.Cut(rec.ForkedFrom, "#"); ok && step != "" {
		at = "step " + step + " of " + strings.TrimSuffix(rec.ForkedFrom, "#"+step)
	}
	switch rec.Meta[attrReplayView] {
	case "derived":
		return "this replay's prefix was cut from the transcript at " + at + " (weft.replay.view = derived): no request record placed that step's messages, so a compaction view its model saw is not known",
			"record the source with a current weft and content on, so a request record places every step (ADR 0028)"
	case "unknown":
		return "this replay's prefix is the transcript before " + at + " (weft.replay.view = unknown): the runtime could not read that step's records (weftbase unreachable, content off, or a weftbase without ?step=), so a compaction view its model saw may be missing",
			"replay again with the runtime able to read the source's records: weftbase reachable, content on, weftbase upgraded"
	}
	return "", ""
}

// serveRunEvents answers /v1/runs/{id}/events?after=&limit=: one page
// of the run's durable event stream, 0-based positions. `after` is the
// first position returned (next_after feeds straight back in); -1 and
// 0 both read from the start (-1 is the documented default for "the
// whole stream"). The database pages natively; done is its Done flag
// OR the row reading terminal through derivation (a crash orphan —
// running in the table, interrupted at read time — is finished in
// effect, exactly as the store era served it).
func (s *Server) serveRunEvents(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	after := int64(0)
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < -1 {
			badRequest(w, r, "after must be -1 (from the start) or a non-negative position")
			return
		}
		after = max(n, 0)
	}
	limit := eventsDefaultLimit
	if n, ok := limitParam(w, r, q); !ok {
		return
	} else if n > 0 {
		limit = min(n, eventsMaxLimit)
	}

	// The API's cursor is inclusive (the first position to return);
	// obsdb's is exclusive (positions strictly after). One page is the
	// limit events from after: events at pos >= after.
	page, err := s.db.Events(r.Context(), id, after-1, limit)
	if err != nil {
		dbError(w, r, "events of run", id, err)
		return
	}
	done := page.Done
	if !done {
		// A row that reads interrupted at derivation time is terminal
		// in effect: its tail must report done, or a polling client
		// never stops. Queried only when the database itself did not
		// answer done (a running, settling or interrupted row). A
		// settling row (obsdb.RunRow.Settling: its root span stored,
		// its run_finish not yet, heard from within
		// obsdb.InterruptedAfter) reads succeeded or failed already,
		// but the records behind its root may still land: done stays
		// false, and the run row's settling (served on the run doc and
		// every row) is what the UI's isLive reads to keep tailing.
		det, err := s.db.Run(r.Context(), id)
		if err != nil {
			dbError(w, r, "events of run", id, err)
			return
		}
		if det.Status != obsdb.StatusRunning && !det.Settling {
			done = true
		}
	}
	out := eventsPage{
		Events: make([]posEvent, 0, len(page.Events)),
		Done:   done,
		Gaps:   page.Gaps,
	}
	if out.Gaps == nil {
		out.Gaps = []int64{}
	}
	for _, pe := range page.Events {
		out.Events = append(out.Events, posEventOf(pe))
	}
	if page.NextAfter != nil {
		next := *page.NextAfter + 1
		out.NextAfter = &next
	}
	if len(out.Events) == 0 && isDerivedID(id) {
		out.badgeFields = derivedBadge()
	}
	writeJSON(w, r, http.StatusOK, out)
}

// isDerivedID says an id is a derived run's (obsdb.ParseStockRunID: a
// run built from stock spans, docs/record-contract.md §9). The routes
// that do not read the run row badge an empty answer by it; the shape
// is reserved, so a weft run never carries it (§2).
func isDerivedID(id string) bool {
	_, _, ok := obsdb.ParseStockRunID(id)
	return ok
}

// derivedBadge is the badge every pane of a derived run carries in
// place of the records it cannot have — events, the transcript, the
// request records: derived, cause stock_spans ("derived from spans ·
// no events"), its fix naming the record contract.
func derivedBadge() badgeFields { return badgeFor(obsdb.HoleDerived, obsdb.CauseStockSpans) }

// serveRunTranscript answers /v1/runs/{id}/transcript (S4.3): the
// messages bodies, in order, one batch per messages record — the
// replay-grade record of what the run saw and said (what replaces
// the store's result document; the fold takes finished text from
// here, because deltas are not stored). With ?step=N it also answers
// the messages step N's model call carried (transcriptAsOf, ADR 0029);
// a step the run never reached is 404, as steps/{n} answers it.
func (s *Server) serveRunTranscript(w http.ResponseWriter, r *http.Request, id string) {
	step := -1
	if q := r.URL.Query(); q.Has("step") {
		n, err := strconv.Atoi(q.Get("step"))
		if err != nil || n < 0 || strconv.Itoa(n) != q.Get("step") {
			badRequest(w, r, "step must be a non-negative integer ordinal")
			return
		}
		step = n
	}
	batches, err := s.db.TranscriptBatches(r.Context(), id)
	if err != nil {
		dbError(w, r, "transcript of run", id, err)
		return
	}
	out := transcript{Batches: make([]transcriptBatch, 0, len(batches))}
	for _, b := range batches {
		tb := transcriptBatch{
			Index: b.Index, Step: b.Step, Input: b.Input, Messages: rawOrNull(string(b.Messages)),
		}
		switch {
		case b.Step < 0:
			tb.Step, tb.Badge = -1, string(obsdb.HoleNotRecorded)
		case b.InputDerived:
			tb.Badge = string(obsdb.HoleDerived)
		}
		out.Batches = append(out.Batches, tb)
	}
	if len(out.Batches) == 0 && isDerivedID(id) {
		// A derived run has no messages records by construction: the
		// bare route says so; a step's messages are refused with the
		// badge, as a step whose records are missing is (409).
		if step >= 0 {
			conflict(w, r, fmt.Sprintf("run %s was derived from stock spans: no messages record holds step %d's", id, step), derivedBadge())
			return
		}
		writeJSON(w, r, http.StatusOK, struct {
			transcript
			badgeFields
		}{out, derivedBadge()})
		return
	}
	if step < 0 {
		writeJSON(w, r, http.StatusOK, out)
		return
	}
	sm, err := obsdb.MessagesAsOf(r.Context(), s.db, id, step)
	var se *obsdb.StepMessagesError
	switch {
	case errors.As(err, &se):
		// The hole by cause: gap (a record the request names is missing
		// or does not fit), stripped (no messages were captured).
		conflict(w, r, err.Error(), badgeOf(se.Hole))
		return
	case errors.Is(err, obsdb.ErrNotFound):
		notFound(w, r, fmt.Sprintf("no step %d of run %s", step, id))
		return
	case err != nil:
		dbError(w, r, "transcript of run", id, err)
		return
	}
	doc := transcriptAsOf{transcript: out, Step: step, Messages: sm.Messages}
	if doc.Messages == nil {
		doc.Messages = []core.Message{}
	}
	if sm.Derived {
		doc.badgeFields = badgeOf(obsdb.HoleDerived)
	}
	if sm.View != nil {
		doc.CompactedAt = noteOf(*sm.View)
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// serveRunSpans answers /v1/runs/{id}/spans (S4.3): the run's timed
// spans — the chat calls, tool executions and the invoke_agent span
// itself, with times — each with run_id the run's. With tree=1 (U9.1,
// capability spans_tree: obsdb.TreeReader) the spans of every
// descendant run come beside them — the subagent tree, by the
// weft.parent.run.id chain and core's id rule, found from the run rows
// and read by run id (obsdb.TreeReader.RunTreeSpans) — each keyed by
// run_id + span_id with its run's parent_run_id, in start order, at
// most obsdb.TreeSpanCap, with the tree's holes (treeSpansDoc).
func (s *Server) serveRunSpans(w http.ResponseWriter, r *http.Request, id string) {
	tree := false
	if v := r.URL.Query().Get("tree"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badRequest(w, r, "tree must be true or false (1 or 0)")
			return
		}
		tree = b
	}
	tr, canTree := s.db.(obsdb.TreeReader)
	if tree && !canTree {
		writeError(w, r, http.StatusNotImplemented, "not_implemented", offSpansTree)
		return
	}
	if !tree {
		list, err := s.db.RunSpans(r.Context(), id)
		if err != nil {
			dbError(w, r, "spans of run", id, err)
			return
		}
		doc := spans(list)
		for i := range doc.Spans {
			doc.Spans[i].RunID = id
		}
		redactSpans(r, doc.Spans)
		writeJSON(w, r, http.StatusOK, doc)
		return
	}
	if v := r.URL.Query().Get("chain"); v != "" {
		if b, err := strconv.ParseBool(v); err != nil {
			badRequest(w, r, "chain must be true or false (1 or 0)")
			return
		} else if b {
			s.serveChainSpans(w, r, tr, id)
			return
		}
	}
	doc, err := s.treeSpans(r.Context(), tr, id)
	if err != nil {
		dbError(w, r, "span tree of run", id, err)
		return
	}
	redactSpans(r, doc.Spans)
	writeJSON(w, r, http.StatusOK, doc)
}

// contentAttr reports whether a span attribute carries run content —
// prompts, messages, tool arguments and results — which the spans
// route (runs.read) serves only to a caller that may read content
// (runs.content).
func contentAttr(k string) bool {
	if strings.HasPrefix(k, "weft.content.") || strings.HasPrefix(k, "gen_ai.prompt") || strings.HasPrefix(k, "gen_ai.completion") {
		return true
	}
	switch k {
	case "gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions",
		"gen_ai.tool.call.arguments", "gen_ai.tool.call.result":
		return true
	}
	return false
}

// redactSpans drops the content attributes of spans (contentAttr) when
// the caller lacks runs.content. Every credential that reads runs today
// reads content too (authz.Can), so this changes nothing on the wire
// until restricted keys land.
func redactSpans(r *http.Request, list []spanDTO) {
	p, _, _ := authz.From(r.Context())
	if authz.Can(p, authz.RunsContent).Allow {
		return
	}
	strip := func(attrs map[string]any) map[string]any {
		out := make(map[string]any, len(attrs))
		for k, v := range attrs {
			if !contentAttr(k) {
				out[k] = v
			}
		}
		return out
	}
	for i := range list {
		list[i].Attrs = strip(list[i].Attrs)
		for j := range list[i].Events {
			list[i].Events[j].Attrs = strip(list[i].Events[j].Attrs)
		}
	}
}

// treeSpans reads one run's tree: its spans and its descendants', and
// the tree's holes.
func (s *Server) treeSpans(ctx context.Context, tr obsdb.TreeReader, id string) (treeSpansDoc, error) {
	rt, err := tr.RunTreeSpans(ctx, obsdb.TreeQuery{RunID: id})
	if err != nil {
		return treeSpansDoc{}, err
	}
	list := rt.Spans
	plain := make([]obsdb.Span, len(list))
	for i, sp := range list {
		plain[i] = sp.Span
	}
	doc := treeSpansDoc{Spans: spans(plain).Spans, Holes: []treeHole{}}
	for i := range doc.Spans {
		doc.Spans[i].RunID, doc.Spans[i].ParentRunID = list[i].RunID, list[i].ParentRunID
	}
	if rt.Truncated {
		doc.Holes = append(doc.Holes, treeHole{
			Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
			Reason: fmt.Sprintf("this response reads at most %d spans of the run tree and the tree holds more: the later spans were not read, nothing was lost", obsdb.TreeSpanCap),
			Fix:    "open a child run's own tree (runs/{id}/spans?tree=1 on the child), or its spans (runs/{id}/spans)",
		})
	}
	if rt.TraceTruncated {
		doc.Holes = append(doc.Holes, treeHole{
			Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
			Reason: fmt.Sprintf("this run's spans carry no run id, so its tree is cut from its trace, and this response reads at most the trace's first %d spans: a span of the tree after them was not read, nothing was lost", obsdb.TreeTraceCap),
			Fix:    "open the trace (traces/{trace_id}), or a child run's own tree",
		})
	}
	if rt.MissingCount > 0 {
		_, fix := obsdb.HoleNoteFor(obsdb.HoleNotRecorded, obsdb.CauseNoSpans)
		runs := make([]string, len(rt.Missing))
		for i, m := range rt.Missing {
			runs[i] = m.ID
		}
		doc.Holes = append(doc.Holes, treeHole{
			Hole: string(obsdb.HoleNotRecorded), Cause: string(obsdb.CauseNoSpans),
			Reason: missingRunsReason(rt.MissingCount, len(runs)), Fix: fix, Runs: runs, Count: rt.MissingCount,
		})
	}
	return doc, nil
}

// treeSpansDoc is /v1/runs/{id}/spans?tree=1: the tree's spans and its
// holes (U9.1-fix) — truncated (cause response_cap) past
// obsdb.TreeSpanCap spans, and again, for a derived run, past the
// trace's first obsdb.TreeTraceCap; not_recorded (cause no_spans, runs
// naming the first obsdb.TreeMissingCap, count all of them) for
// descendant runs with a row, no span and no longer running. Always a
// list, empty when the tree is whole.
type treeSpansDoc struct {
	Spans []spanDTO  `json:"spans"`
	Holes []treeHole `json:"holes"`
	// Chain and Waits are set with chain=1: the runs whose trees the
	// spans are (a parked run, its resume, …: each span's run_id says
	// which), and the waits on a person between them. A client draws
	// one timeline: the spans, and a waiting bar from each wait's from
	// to its to (now while to is null).
	Chain []string  `json:"chain,omitempty"`
	Waits []waitDoc `json:"waits,omitempty"`
}

// treeHole is one hole of a run tree: the A3 table's badge and cause,
// the reader's reason with the tree's numbers in it, the table's fix
// where it has one, and the runs it names with their count (no_spans
// only: runs at most obsdb.TreeMissingCap, count every one).
type treeHole struct {
	Hole   string   `json:"hole"`
	Cause  string   `json:"cause,omitempty"`
	Reason string   `json:"reason"`
	Fix    string   `json:"fix,omitempty"`
	Runs   []string `json:"runs,omitempty"`
	Count  int      `json:"count,omitempty"`
}

// missingRunsReason is the no_spans hole's reason with the count, and
// how many of them runs names when the cap cut the list.
func missingRunsReason(n, named int) string {
	runs := "runs have"
	if n == 1 {
		runs = "run has"
	}
	out := fmt.Sprintf("%d finished descendant %s a row and no span in this tree: it ran without a tracer, or a destination dropped its spans", n, runs)
	if named < n {
		out += fmt.Sprintf(" (the first %d by start are named)", named)
	}
	return out
}

// traceDoc is /v1/traces/{trace_id}'s body: the trace's spans, the runs
// they make — run_ids, the weft runs their weft.run.id names and the
// runs derived from stock GenAI spans (docs/record-contract.md §9,
// obsdb.DeriveStockRuns: otel-<trace>-<root span>), sorted; [] for
// none — and, when they make none, not_run: why (obsdb.StockNotRun),
// with the fix a stock producer applies.
type traceDoc struct {
	spansDoc
	RunIDs []string `json:"run_ids"`
	NotRun *notRun  `json:"not_run,omitempty"`
}

// notRun is why a trace is not a run, and what to set on its spans.
type notRun struct {
	Reason string `json:"reason"`
	Fix    string `json:"fix"`
}

// traceRunIDs is the runs a trace's spans make: the weft run ids they
// carry and the ids of the derived runs whose rows are stored (as
// DB.Traces names them: the spans' derivation checked against the rows,
// so a link never points at a run with no row), sorted, each once.
func (s *Server) traceRunIDs(ctx context.Context, list []obsdb.Span) ([]string, error) {
	set := map[string]bool{}
	for _, sp := range list {
		if id, _ := sp.Attrs["weft.run.id"].(string); id != "" && !obsdb.CallSpan(sp) {
			set[id] = true
		}
	}
	for _, d := range obsdb.DeriveStockRuns(list) {
		_, err := s.db.Run(ctx, d.Row.ID)
		switch {
		case errors.Is(err, obsdb.ErrNotFound):
			continue
		case err != nil:
			return nil, err
		}
		set[d.Row.ID] = true
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// serveTrace answers /v1/traces/{trace_id} (S4.3): any trace, weft or
// not — a stock OTel application's spans pass through obsdb whole,
// which is the polyglot promise — with the runs they make and, when
// none, why (traceDoc).
func (s *Server) serveTrace(w http.ResponseWriter, r *http.Request, id string) {
	list, err := s.db.Trace(r.Context(), id)
	if err != nil {
		dbError(w, r, "trace", id, err)
		return
	}
	// A trace nobody wrote reads the same as one the database never
	// held: obsdb answers empty, the API says 404.
	if len(list) == 0 {
		notFound(w, r, "no trace "+id)
		return
	}
	sd := spans(list)
	ids, err := s.traceRunIDs(r.Context(), list)
	if err != nil {
		dbError(w, r, "trace", id, err)
		return
	}
	doc := traceDoc{spansDoc: sd, RunIDs: ids}
	if reason, fix := obsdb.StockNotRun(list); reason != "" && len(ids) == 0 {
		doc.NotRun = &notRun{Reason: reason, Fix: fix}
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// serveSessions answers /v1/sessions (S4.2): public_id and agent
// filters, awaiting / failed / compacted / status / lineage / since
// (obsdb.SessionQuery's turn-state filters, U16), q (obsdb.SessionQuery.Q: every term in the title, the first
// turn's prompt, the id, the public id or the agent), tag.<k>=<v>
// (obsdb.SessionQuery.Meta: the turns carrying every pair, grouped —
// thread.WithRunMetadata's tags; U12.2, D6, I4), before (RFC
// 3339, on last-seen) with before_id and before_namespace (the
// cursor's session), namespace (one namespace's sessions; present and
// empty: those of none) and limit.
func (s *Server) serveSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := obsdb.SessionQuery{Agent: q.Get("agent"), PublicID: q.Get("public_id"), Q: strings.TrimSpace(q.Get("q")), Meta: tagParams(q),
		IDPrefix: q.Get("id_prefix")} // U30.2: the ⌘K palette's lookup
	if v := q.Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, r, "before must be RFC 3339: "+err.Error())
			return
		}
		query.Before = t
		query.BeforeKey = obsdb.SessionKey{Namespace: q.Get("before_namespace"), ID: q.Get("before_id")}
	}
	if q.Has("namespace") {
		ns := q.Get("namespace")
		query.Namespace = &ns
	}
	// The turn-state filters (U16, UX-B-28): awaiting / failed /
	// compacted booleans, lineage child|fork, since (RFC 3339, on
	// last-seen). cancelled keeps the sessions with a cancelled turn;
	// it is held after the store pages (a page can be short, total is
	// the store's).
	cancelled := false
	for _, f := range []struct {
		key string
		dst *bool
	}{{"awaiting", &query.Awaiting}, {"failed", &query.Failed}, {"compacted", &query.Compacted}, {"cancelled", &cancelled}} {
		if v := q.Get(f.key); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				badRequest(w, r, f.key+" must be true or false (1 or 0)")
				return
			}
			*f.dst = b
		}
	}
	switch st := obsdb.Status(q.Get("status")); st {
	case "", obsdb.StatusRunning, obsdb.StatusSucceeded, obsdb.StatusFailed, obsdb.StatusInterrupted:
		query.Status = obsdb.TurnStatus(st)
	default:
		badRequest(w, r, "status must be running, succeeded, failed or interrupted (a session's newest turn; awaiting=1 is the ones that wait for a person)")
		return
	}
	switch v := q.Get("lineage"); v {
	case "", obsdb.LineageChild, obsdb.LineageFork:
		query.Lineage = v
	default:
		badRequest(w, r, "lineage must be child or fork")
		return
	}
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			badRequest(w, r, "since must be RFC 3339: "+err.Error())
			return
		}
		query.Since = t
	}
	if n, ok := limitParam(w, r, q); !ok {
		return
	} else {
		query.Limit = n
	}
	page, err := s.db.Sessions(r.Context(), query)
	if err != nil {
		dbError(w, r, "sessions", "", err)
		return
	}
	out := sessionsPage{Total: page.Total, Sessions: make([]sessionRow, 0, len(page.Sessions))}
	for _, sr := range page.Sessions {
		sc, _, runs := s.sessionCost(r.Context(), sr.Key())
		srow := sessRow(sr)
		srow.costFields = sc.fields()
		srow.Derived = allDerived(runs)
		if cancelled && srow.Cancelled == 0 {
			continue
		}
		out.Sessions = append(out.Sessions, srow)
	}
	ctl := s.control(r)
	ctl.sessionDisplays(out.Sessions)
	if ctl.unavailable(w, r) {
		return
	}
	if page.NextBefore != nil { // the database's own cursor, as in serveRuns
		next := *page.NextBefore
		out.NextBefore = &next
		if k := page.NextBeforeKey; !k.IsZero() {
			out.NextBeforeID, out.NextBeforeNamespace = &k.ID, k.Namespace
		}
	}
	writeJSON(w, r, http.StatusOK, out)
}

// allDerived says every run of a session's cost walk is a derived run
// (sessionRow.Derived); false for none read or a failed walk (nil).
func allDerived(runs []obsdb.RunRow) bool {
	for _, r := range runs {
		if !r.Derived {
			return false
		}
	}
	return len(runs) > 0
}

// numberDerivedTurns numbers a session document's derived top-level
// turns 1..n by start order (a tie by id; UX-H-35): a derived run has
// no thread turn (its row reads 0, docs/record-contract.md §9), so the
// session page would list every one as turn 0. Presentation only:
// the run's own row (/v1/runs/{id}) keeps 0, nothing is stored, and a
// turn a thread numbered keeps its number. In a mixed session (a
// thread's turns beside derived ones sharing its id) the derived turns
// are numbered after the thread's highest (U33.2-fix), never on top of
// its t1..tn.
func numberDerivedTurns(rows []runRow) {
	var idx []int
	base := 0
	for i, r := range rows {
		base = max(base, r.Turn)
		if r.Derived && r.Turn == 0 && r.ParentRunID == "" {
			idx = append(idx, i)
		}
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		if c := rows[a].Started.Compare(rows[b].Started); c != 0 {
			return c
		}
		return strings.Compare(rows[a].ID, rows[b].ID)
	})
	for n, i := range idx {
		rows[i].Turn = base + n + 1
	}
}

// serveSession answers GET /v1/sessions/{id}: the thread's turns in
// order. Its sub-resources are public_id (the
// reverse of /v1/public/{id}), timeline and entries (the session's
// state log, timeline.go) and export (session_export.go).
func (s *Server) serveSession(w http.ResponseWriter, r *http.Request, id string) {
	key := sessionOf(r, id)
	var det storedSession
	if er, ok := s.db.(obsdb.SessionEventReader); ok {
		// The timeline's read (sessionFor): a session no turn of which
		// is stored still answers when its state log has marks —
		// session-level records alone, every one held at Close — so the
		// plain route agrees with its /timeline.
		if det, ok = s.sessionFor(w, r, er, key); !ok {
			return
		}
	} else {
		var err error
		if det, err = s.storedSession(r.Context(), key); err != nil {
			dbError(w, r, "session", id, err)
			return
		}
	}
	doc := sessionDoc{sessionRow: sessRow(det.SessionRow), Runs: make([]runRow, 0, len(det.runs))}
	sc, c, runs := s.sessionCost(r.Context(), key)
	doc.costFields = sc.fields()
	doc.Derived = allDerived(runs)
	// The turn rows' children counts: every parent-linked run, as on
	// the runs list — the session walk primed its own runs only.
	c.primeChildren(det.runs)
	for _, rr := range det.runs {
		doc.Runs = append(doc.Runs, c.row(rr))
	}
	ctl := s.control(r)
	ctl.decorate(doc.Runs)
	one := []sessionRow{doc.sessionRow}
	ctl.sessionDisplays(one)
	doc.sessionRow = one[0]
	numberDerivedTurns(doc.Runs)
	s.delegatedSessions(r.Context(), key, &doc)
	if ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// delegatedSessions fills a session document's delegated block (U14):
// its direct delegated sessions as rows (SessionQuery.Parents), newest first,
// the first delegatedCap of them, and the usage and cost of every
// session delegated under it, walked breadth first — one paged
// Sessions read per tree level (Parents IN the level), never one per
// session, and one paged Runs read per level for the level's costs
// (RunQuery.Sessions, sessionCosts) — up to delegatedTreeCap
// sessions: past it, or when a read fails, the delegated cost is not
// known and the reason says why (the usage then a floor, said in the
// same reason). The direct level is paged whole, so a session
// delegating more than delegatedCap still has every one of them in its
// figures.
func (s *Server) delegatedSessions(ctx context.Context, key obsdb.SessionKey, doc *sessionDoc) {
	doc.Delegated = []sessionRow{}
	seen := map[obsdb.SessionKey]bool{key: true}
	level := []obsdb.SessionKey{key}
	var parts []runCost
	var why string
	walked := 0
	allExact := true // every visited session's own cost reported its cache split exact
	// price costs one level's sessions in one batched read and folds
	// them into the figures, in the order the level listed them.
	price := func(depth int, rows []obsdb.SessionRow) {
		if len(rows) == 0 {
			return
		}
		keys := make([]obsdb.SessionKey, len(rows))
		for i, sr := range rows {
			keys[i] = sr.Key()
		}
		costs := s.sessionCosts(ctx, keys)
		for _, sr := range rows {
			sc := costs[sr.Key()]
			doc.DelegatedUsage = doc.DelegatedUsage.Add(sr.Usage)
			allExact = allExact && sc.cache == cacheExact
			parts = append(parts, runCost{id: sr.ID, own: sc, delegated: cost{known: true}})
			if depth == 0 && len(doc.Delegated) < delegatedCap {
				row := sessRow(sr)
				row.costFields = sc.fields()
				doc.Delegated = append(doc.Delegated, row)
			}
		}
	}
walk:
	for depth := 0; len(level) > 0; depth++ {
		var next []obsdb.SessionKey
		var rows []obsdb.SessionRow
		q := obsdb.SessionQuery{Parents: level, Limit: 500}
		for {
			page, err := s.db.Sessions(ctx, q)
			if err != nil {
				slog.DebugContext(ctx, "weftbase: a session's delegated sessions could not be read", "session", key.String(), "depth", depth, "err", err)
				if depth == 0 {
					doc.DelegatedUnknown = true
				}
				why = fmt.Sprintf("the sessions delegated %d level(s) under this one could not be read; delegated_usage stops at the levels read", depth+1)
				price(depth, rows)
				break walk
			}
			if depth == 0 {
				doc.DelegatedMore = page.Total > delegatedCap
			}
			for _, sr := range page.Sessions {
				if seen[sr.Key()] {
					continue
				}
				seen[sr.Key()] = true
				if walked == delegatedTreeCap {
					why = fmt.Sprintf("more than %d sessions are delegated under this one: too many to price at read time; delegated_usage counts the first %d sessions", delegatedTreeCap, delegatedTreeCap)
					price(depth, rows)
					break walk
				}
				walked++
				rows = append(rows, sr)
				next = append(next, sr.Key())
			}
			if page.NextBefore == nil || len(page.Sessions) == 0 {
				break
			}
			q.Before, q.BeforeKey = *page.NextBefore, page.NextBeforeKey
		}
		price(depth, rows)
		level = next
	}
	if len(parts) == 0 && why == "" {
		zero := 0.0
		doc.delegatedSessionsFields = delegatedSessionsFields{CostUSD: &zero, CostKnown: true}
		return
	}
	total := tally(parts, "delegated session", false)
	if why != "" {
		total.known, total.usd = false, 0
		if total.reason != "" {
			why += "; " + total.reason
		}
		total.reason = why
	}
	out := delegatedSessionsFields{CostKnown: total.known, CostReason: total.reason, Cache: cacheNotReported}
	if allExact {
		out.Cache = cacheExact
	}
	if out.CostKnown && out.Cache == cacheNotReported && out.CostReason == "" {
		out.CostReason = cacheNote // fields()' rule
	}
	if total.known {
		v := round6(total.usd)
		out.CostUSD = &v
	}
	doc.delegatedSessionsFields = out
}

// sessionPublicID is /v1/sessions/{id}/public_id's answer: the public
// id the session was created with, or "" with the not_recorded badge
// when no turn of it carries one.
type sessionPublicID struct {
	SessionID string `json:"session_id"`
	PublicID  string `json:"public_id"`
	badgeFields
}

// serveSessionPublicID answers /v1/sessions/{id}/public_id (plan C4):
// the reverse of /v1/public — the weft.session.public_id the session's
// runs carry (thread.PublicID at Start stamps one value on every run).
// The public id is MAX(weft.session.public_id) over the session's top-level
// turns (obsdb's SessionRow.PublicID, the sessions?public_id= filter's
// value): one value per thread session; a session whose turns carry
// several (core.Metadata, a non-Go OTLP app) answers the greatest,
// unbadged — and may then disagree with /v1/public, which resolves a
// public id to its newest session.
func (s *Server) serveSessionPublicID(w http.ResponseWriter, r *http.Request, id string) {
	det, err := s.db.Session(r.Context(), sessionOf(r, id))
	if err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	out := sessionPublicID{SessionID: id, PublicID: det.PublicID}
	if out.PublicID == "" {
		out.badgeFields = badgeFor(obsdb.HoleNotRecorded, obsdb.CauseNoPublicID)
	}
	writeJSON(w, r, http.StatusOK, out)
}

// servePublic answers /v1/public/{public_id} (S4.3): the public id
// resolves to its session — the app's handle, never the internal
// session id, is what a browser carries.
func (s *Server) servePublic(w http.ResponseWriter, r *http.Request, id string) {
	key, err := s.db.ResolvePublicID(r.Context(), id)
	if err != nil {
		dbError(w, r, "public id", id, err)
		return
	}
	writeJSON(w, r, http.StatusOK, publicResolution{SessionID: key.ID, Namespace: key.Namespace})
}

// dbKind names the database's backend for /v1/meta, best effort: the
// dynamic type's full name ("*sqlite.DB" → "sqlite", anything else
// carrying "mem" → "memory", the hosted backend → "clickhouse"), else
// its bare type name.
func dbKind(db obsdb.DB) string {
	full := fmt.Sprintf("%T", db)
	lower := strings.ToLower(full)
	switch {
	case strings.Contains(lower, "mem"):
		return "memory"
	case strings.Contains(lower, "sqlite"):
		return "sqlite"
	case strings.Contains(lower, "clickhouse"):
		return "clickhouse"
	}
	name := strings.TrimPrefix(full, "*")
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		return "unknown"
	}
	return name
}

// weftVersion reports the framework module version this process built
// against ([version.Runtime]): the tag in a consumer's build, the
// source's own tag inside the workspace. Provenance, not a gate.
func weftVersion() string { return version.Runtime() }
