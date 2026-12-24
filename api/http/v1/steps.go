package v1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// The step route:
//
//	GET /v1/runs/{id}/steps/{n}
//
// One step, assembled here from obsdb so a client folds nothing: the
// request it sent (attempt 1, prompt and catalog inline), every attempt
// with its model and outcome, the messages it carried (a count — the
// bytes stay on the transcript route), its events as the events route
// serves them, its tool calls with their spans and results, the child
// runs those calls started, its usage, timing, the compaction view it
// saw, and every hole that applies to it as a badge from weft's ADR 0028 §11's
// closed table (obsdb.Hole) with a reason and a fix. n is the step
// ordinal.

// The step statuses: ok (finished), error (the run failed or stopped
// reporting inside it), waiting (finished with a call that waits for a
// person), running (started, not finished, the run alive).
// not_started is reserved for a step a run row counts but nothing
// records starting; the reader currently answers such a step with the
// run's outcome and a gap hole instead.
const (
	stepOK      = "ok"
	stepError   = "error"
	stepWaiting = "waiting"
	stepRunning = "running"
)

// maxStepCountedCalls bounds the anonymous calls a content-off
// max_tokens step lists from its chat span's weft.model.tool_calls (a
// count, not a list); a larger count is listed this far, badged derived.
const maxStepCountedCalls = maxRequestsLimit

// stepDoc is GET /v1/runs/{id}/steps/{n}. Blocks a step may lack are
// omitted; when one is missing for a reason, that reason is a badge —
// on the block (request, attempts_badge, messages_in, compaction) and
// in holes, deduplicated, in weft's ADR 0028 §11's order.
type stepDoc struct {
	// RunID and Step are the step's address by run
	// (/v1/runs/{run_id}/steps/{step}): Step is the run's own index,
	// which goes on from the run before it in a weft session and starts
	// at 0 in every other run.
	RunID string `json:"run_id"`
	Step  int    `json:"step"`
	// Turn is the step's place in its session's turn; absent for a run
	// of no session, and one whose turn is not stored.
	Turn     *stepTurn  `json:"turn,omitempty"`
	Status   string     `json:"status"`
	Reason   string     `json:"reason,omitempty"` // step_finish's stop reason
	Started  *time.Time `json:"started,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	// LatencyMS and TTFTMS are step_finish's (weft's ADR 0016):
	// absent when not measured, never 0.
	LatencyMS int64     `json:"latency_ms,omitempty"`
	TTFTMS    int64     `json:"ttft_ms,omitempty"`
	Model     stepModel `json:"model"`
	// Request is the requests route's row for the step's attempt 1,
	// prompt and catalog inline (a requestRow), or the badge that says
	// why it is not here (badgeFields: hidden, not_recorded, gap).
	// Absent only for a step that made no model call.
	Request       any            `json:"request,omitempty"`
	Attempts      []stepAttempt  `json:"attempts"`
	AttemptsBadge *badgeFields   `json:"attempts_badge,omitempty"`
	MessagesIn    stepMessagesIn `json:"messages_in"`
	// Events are the step's durable events, pos ordered, from its
	// step_start up to the next step's (a steer delivered after the
	// step included); run_start and run_finish are the run's own.
	Events    []posEvent     `json:"events"`
	ToolCalls []stepToolCall `json:"tool_calls"`
	Children  []stepChild    `json:"children"`
	Usage     core.Usage     `json:"usage"`
	// The step's cost: its own model call (usage) at the
	// model it requested, priced at read time by the step route
	// (priceStep); absent from the diff route's internal use.
	*costFields
	Compaction *stepCompaction `json:"compaction,omitempty"`
	Holes      []stepHole      `json:"holes"`

	// For the diff route, never served here: attempt 1's system hash
	// (whoever reads) and its system text when the request block
	// carries it ("" for a request with no system text; nil when the
	// block is a badge or the prompt record is missing).
	sysHash string
	sysText *string
	// eventsLost: the step's events are not all stored (its step_start
	// never arrived, or positions inside it are missing once the run
	// stopped), so its calls, results and usage may be incomplete.
	eventsLost bool
	// usageUnreported: a derived run's step whose chat span carries no
	// gen_ai.usage.* — its cost is unknown (priceStep), never a known $0.
	usageUnreported bool
}

// stepModel is the model the step asked for and the one that answered
// (gen_ai.response.model: the last successful attempt's model);
// answered is absent when the step did not finish or the run predates
// attempt reporting.
type stepTurn struct {
	Key  string `json:"key"`
	Turn int    `json:"turn"`
	Step int    `json:"step"` // of the turn: /v1/sessions/{id}/turns/{key}/steps/{step}
	// Attempts are the runs that tried the step, oldest first: the last
	// is the step's run, those before it were cut off and started again.
	Attempts []string `json:"attempts"`
}

type stepModel struct {
	Provider  string `json:"provider,omitempty"`
	Requested string `json:"requested"`
	Answered  string `json:"answered,omitempty"`
	// AnsweredProvider is there when it is another than Provider.
	AnsweredProvider string `json:"answered_provider,omitempty"`
}

// answeredBy sets who answered the step: what its chat span says, else
// its last attempt that got an answer, which alone names the provider,
// else its step_finish.
func (m *stepModel) answeredBy(sp stepSpans, finish *obsdb.PosEvent) {
	if sp.chat != nil {
		m.Answered, _ = sp.chat.Attrs["gen_ai.response.model"].(string)
	}
	last := int64(-1)
	provider, model := "", ""
	for _, a := range sp.attempts {
		got, _ := a.Attrs["gen_ai.response.model"].(string)
		if i, _ := obsdb.AttemptIndex(a.Attrs); got != "" && a.StatusCode != 2 && i > last {
			last, model = i, got
			provider, _ = a.Attrs["gen_ai.provider.name"].(string)
		}
	}
	m.Answered = cmp.Or(m.Answered, model)
	if finish != nil {
		m.Answered = cmp.Or(m.Answered, finish.Model)
	}
	if provider != m.Provider {
		m.AnsweredProvider = provider
	}
}

// stepAttempt is one model-call attempt of the step: the request record
// of that attempt number joined to its attempt span (weft's ADR 0028 §7) —
// or, when nothing reported attempts, attempt 1 joined to the step's
// chat span. Outcome is ok or error from the span's status; absent when
// no span says (attempts_badge then says why).
type stepAttempt struct {
	Attempt      int64  `json:"attempt"`
	Model        string `json:"model"`
	Provider     string `json:"provider,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	ErrorType    string `json:"error_type,omitempty"`
	RetryAfterMS int64  `json:"retry_after_ms,omitempty"`
	// Layer is the attempt span's weft.attempt.layer: "fallback" for a
	// request mw.Fallback sent to a backup (its own retries included),
	// "retry" for one mw.Retry sent again; absent on a first try.
	Layer string `json:"layer,omitempty"`
	// The attempt's cause and wait: the span's
	// http.response.status_code, its weft.attempt.wait_ms (the backoff
	// slept before it) and, on a failure, its status description — the
	// provider's error text the span already exports (never content the
	// content policy holds back: no record is read for it).
	HTTPStatus int64  `json:"http_status,omitempty"`
	WaitMS     int64  `json:"wait_ms,omitempty"`
	Error      string `json:"error,omitempty"`
	// GiveUp is the span's weft.attempt.giveup_reason: why
	// the retrying layer stopped after this failed attempt — budget,
	// not_retryable, retry_after_too_long; absent otherwise.
	GiveUp       string     `json:"giveup_reason,omitempty"`
	Started      *time.Time `json:"started,omitempty"`
	Finished     *time.Time `json:"finished,omitempty"`
	SpanID       string     `json:"span_id,omitempty"`
	RequestIndex *int64     `json:"request_index,omitempty"`
	// Badge is "derived" on a request record with no attempt number:
	// the step's only record joins the first attempt the spans time;
	// beside others it is listed by its request index (Attempt 0).

	Badge string `json:"badge,omitempty"`
}

// stepMessagesIn is the request's messages_ref: the messages record
// index the request's view ends at and the number of messages it
// carried. A badge says when the index is not usable: stripped (a
// content-off chain removed it), compacted (it names the step's
// compaction view), not_recorded (no request record).
type stepMessagesIn struct {
	Index *int64 `json:"index,omitempty"`
	Count int    `json:"count"`
	badgeFields
}

// stepToolCall is one call the step's model made: its arguments, its
// result (absent while it runs or waits), its execute_tool span, and
// the child run it started (a Subagent). Pending is a call that waits
// for a person: once decided, the result, the span and the child are
// those of the run that resumed this one; a weft session has them in the
// turn, and Approvals say what was asked and decided.
// Badge is "max_tokens" on a call of a step cut at the output token
// limit (never executed: read from the step's transcript, its result
// the "not executed" text, no span), "stripped" when content-off
// dropped the args and result — on such a max_tokens step the calls
// are unknown beyond their count (the chat span's
// weft.model.tool_calls), listed with call_id "". With neither content
// nor a tracer, the calls are not listed; the max_tokens hole says the
// step made some.
type stepToolCall struct {
	CallID     string          `json:"call_id"`
	Name       string          `json:"name"`
	Seq        int64           `json:"seq,omitempty"`
	Args       json.RawMessage `json:"args"`
	Result     *stepToolResult `json:"result,omitempty"`
	Span       *stepSpan       `json:"span,omitempty"`
	ChildRunID string          `json:"child_run_id,omitempty"`
	Pending    bool            `json:"pending,omitempty"`
	// Approvals are what was asked about the call and decided, the
	// approval an edit opened after the one it closed; of a call that
	// started a subagent session, that session's open ones.
	Approvals []heldCall `json:"approvals,omitempty"`
	Badge     string     `json:"badge,omitempty"`

	// The times of the call's own events, for a run with no spans.
	started, finished *time.Time
}

// stepToolResult is a call's result as the model saw it. Bytes is the
// length the model saw (the span's weft.tool.result_bytes when the
// content was stripped); Truncated says it is not the tool's whole
// answer: the agent's result cap cut it (Content then ends in the marker
// the model saw), or a destination's cap cut Content below Bytes.
type stepToolResult struct {
	Content   string `json:"content"`
	IsError   bool   `json:"is_error"`
	Bytes     int64  `json:"bytes"`
	Truncated bool   `json:"truncated,omitempty"`
}

type stepSpan struct {
	ID       string    `json:"id"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Status   string    `json:"status"`
}

// stepChild is a child run one of the step's calls started (weft's ADR 0014's
// weft.parent.run.id / weft.parent.call.id), with its cost as its run
// row carries it: own and delegated, never folded.
type stepChild struct {
	ID     string     `json:"id"`
	CallID string     `json:"call_id"`
	Agent  string     `json:"agent"`
	Status string     `json:"status"`
	Usage  core.Usage `json:"usage"`
	costFields
	delegatedFields
	rec obsdb.RunRow // the child's row, for priceStep
}

// stepCompaction is the run-scope compaction view the step's request
// carried (weft's ADR 0028 §8, obsdb.Compactions): the transcript range
// [from_seq, to_seq) replaced by entries messages.
type stepCompaction struct {
	Scope    string `json:"scope"`
	Index    int64  `json:"index"`
	FromSeq  int64  `json:"from_seq"`
	ToSeq    int64  `json:"to_seq"`
	Hash     string `json:"hash"`
	Replaced int    `json:"replaced"`
	Entries  int    `json:"entries"`
	badgeFields
}

// stepHole is one hole of the step: the badge, why, and the fix.
type stepHole struct {
	Hole string `json:"hole"`
	// Cause names which of a badge's causes this hole is (obsdb.Cause:
	// response_cap on a truncated hole a response's own cap cut), the
	// tree holes' field. Absent where the badge has one cause.
	Cause  string `json:"cause,omitempty"`
	Reason string `json:"reason"`
	Fix    string `json:"fix,omitempty"`
	// Count is how many items the hole stands for (marks, turns),
	// absent when it names none.
	Count int `json:"count,omitempty"`
}

// truncatedMarker is the marker core's capResult ends a cut tool
// result with.
var truncatedMarker = regexp.MustCompile(`\n…\[truncated \d+ bytes\]$`)

// holeSet collects a step's holes, first reason per badge, and lists
// them in weft's ADR 0028 §11's order.
type holeSet map[obsdb.Hole]stepHole

func (hs holeSet) add(h obsdb.Hole, reason, fix string) {
	if _, ok := hs[h]; !ok {
		hs[h] = stepHole{Hole: string(h), Reason: reason, Fix: fix}
	}
}

// also adds a second cause to a badge already named: its reason and
// fix are appended ("; ") after the first one's, never in its place.
func (hs holeSet) also(h obsdb.Hole, reason, fix string) {
	cur, ok := hs[h]
	if !ok {
		hs.add(h, reason, fix)
		return
	}
	if !strings.Contains(cur.Reason, reason) {
		cur.Reason += "; " + reason
	}
	if fix != "" && !strings.Contains(cur.Fix, fix) {
		if cur.Fix != "" {
			cur.Fix += "; "
		}
		cur.Fix += fix
	}
	hs[h] = cur
}

func (hs holeSet) note(h obsdb.Hole) {
	reason, fix := obsdb.HoleNote(h)
	hs.add(h, reason, fix)
}

// list is the holes in weft's ADR 0028 §11's order; a hole never goes out
// without a reason.
func (hs holeSet) list() []stepHole {
	out := []stepHole{}
	for _, h := range obsdb.Holes() {
		if v, ok := hs[h]; ok {
			if v.Reason == "" {
				reason, fix := obsdb.HoleNote(h)
				v.Reason = reason
				if v.Fix == "" {
					v.Fix = fix
				}
			}
			out = append(out, v)
		}
	}
	return out
}

// stepEvents is what the walk over the run's events found for step n.
type stepEvents struct {
	found        bool
	events       []obsdb.PosEvent
	start        *obsdb.PosEvent
	finish       *obsdb.PosEvent
	finishBody   core.StepFinish
	pendingCalls map[string]bool // the calls run_finish says wait for a person, when the walk reached it
	ahead        int             // how many of events precede the step_start: a resume's, on the calls it decided
	gap          bool            // positions inside it are missing
}

// eventHead is the fields of a stored event body the step reads.
type eventHead struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Step  int    `json:"step"`
	// Approvals are run_finish's calls that wait for a person; Call the
	// one a tool_approval_requested is about.
	Approvals []struct {
		Call core.ToolCallPart `json:"call"`
	} `json:"tool_approvals"`
	Call    *core.ToolCallPart `json:"call"`
	CallID  string             `json:"call_id"`
	Name    string             `json:"name"`
	Seq     int64              `json:"seq"`
	Args    json.RawMessage    `json:"args"`
	Content string             `json:"content"`
	IsError bool               `json:"is_error"`
}

// stepRun is what assembling steps of one run reads once: the run row,
// its compactions and the records of the steps asked for. The step route
// loads one step, the diff route every step of two runs.
type stepRun struct {
	ctx     context.Context
	db      obsdb.DB
	id      string
	det     obsdb.RunDetail
	comps   []obsdb.Compaction
	recs    obsdb.StepRecords
	heads   []eventHead // recs.Events decoded
	start   map[int]int // a step's step_start among them
	traced  *bool       // hasSpans
	batches []obsdb.TranscriptBatch
	batched bool
	// turn is the turn the run is one of the own runs of, nil for any
	// other run (turned: it was looked for).
	turn   *obsdb.TurnDetail
	turned bool
	turnOf func() (*obsdb.TurnDetail, error)
}

// stepReadError is a failed database read of the step assembly: noun
// names it for dbError ("run", "events of run", …).
type stepReadError struct {
	noun string
	err  error
}

func (e *stepReadError) Error() string { return "read " + e.noun + ": " + e.err.Error() }
func (e *stepReadError) Unwrap() error { return e.err }

// errNoStep is assembleStep's answer for a step nothing records.
var errNoStep = errors.New("no such step")

// allSteps is a range every step is in.
const allSteps = math.MaxInt32

// loadStepRun reads the run's row and compactions, and the records of its
// steps [from, to), the run's own indices.
func (s *Server) loadStepRun(ctx context.Context, id string, from, to int) (*stepRun, error) {
	sr := &stepRun{ctx: ctx, db: s.db, id: id}
	var recs map[string]obsdb.StepRecords
	read := func(noun string, f func() error) func() error {
		return func() error {
			if err := f(); err != nil {
				return &stepReadError{noun, err}
			}
			return nil
		}
	}
	var g errgroup.Group
	g.Go(read("run", func() (err error) { sr.det, err = s.db.Run(ctx, id); return err }))
	g.Go(read("compactions of run", func() (err error) { sr.comps, err = s.db.Compactions(ctx, id); return err }))
	g.Go(read("steps of run", func() (err error) {
		recs, err = s.db.StepRecords(ctx, []obsdb.RunSteps{{Run: id, From: from, To: to}})
		return err
	}))
	if err := g.Wait(); err != nil {
		return nil, err
	}
	sr.hold(recs[id])
	sr.turnOf = func() (*obsdb.TurnDetail, error) { return s.turnOf(ctx, sr.det.RunRow) }
	return sr, nil
}

// hold sets the records the run's steps are read from.
func (sr *stepRun) hold(recs obsdb.StepRecords) {
	sr.recs, sr.heads, sr.start = recs, make([]eventHead, len(recs.Events)), map[int]int{}
	for i, pe := range recs.Events {
		sr.heads[i] = headOf(pe)
		if h := sr.heads[i]; h.Type == "step_start" {
			if _, ok := sr.start[h.Index]; !ok {
				sr.start[h.Index] = i
			}
		}
	}
}

// hasSpans is whether any span of the run is stored.
func (sr *stepRun) hasSpans() (bool, error) {
	if sr.traced == nil {
		has := len(sr.recs.Spans) > 0
		if !has {
			spans, err := sr.db.RunSpans(sr.ctx, sr.id)
			if err != nil {
				return false, &stepReadError{"spans of run", err}
			}
			has = len(spans) > 0
		}
		sr.traced = &has
	}
	return *sr.traced, nil
}

// place is the run in its turn: the turn, and the run's first step's
// place in it. nil for a run that is none of a stored turn's own.
func (sr *stepRun) place() (*obsdb.TurnDetail, int, error) {
	if !sr.turned {
		sr.turned = true
		if sr.turn == nil {
			var err error
			if sr.turn, err = sr.turnOf(); err != nil {
				return nil, 0, &stepReadError{"turn of run", err}
			}
		}
	}
	if sr.turn != nil {
		for _, r := range sr.turn.Runs {
			if r.ID == sr.id {
				return sr.turn, max(r.FirstStep, 0), nil
			}
		}
	}
	return nil, 0, nil
}

func (sr *stepRun) first() int { return ownFirst(sr.det.RunRow) }

func headOf(pe obsdb.PosEvent) (h eventHead) {
	_ = json.Unmarshal(pe.Event, &h) // a body that does not parse names nothing
	return h
}

// transcript is the run's messages batches, read once.
func (sr *stepRun) transcript() ([]obsdb.TranscriptBatch, error) {
	if !sr.batched {
		b, err := sr.db.TranscriptBatches(sr.ctx, sr.id)
		if err != nil {
			return nil, &stepReadError{"transcript of run", err}
		}
		sr.batches, sr.batched = b, true
	}
	return sr.batches, nil
}

// stoppedCallsReturned is stopped_by of a run that handed its calls back.
const stoppedCallsReturned = "calls_returned"

func resultOf(content string, isError bool) *stepToolResult {
	return &stepToolResult{Content: content, IsError: isError, Bytes: int64(len(content)), Truncated: truncatedMarker.MatchString(content)}
}

// answers fills the results of step n's calls from what the turn's next
// step was sent, and says why when a call has none and none will come.
func (sr *stepRun) answers(n int, calls map[string]*stepToolCall) (why string, err error) {
	if len(calls) == 0 || sr.det.SessionID == "" {
		return "", nil
	}
	turn, first, err := sr.place()
	if err != nil || turn == nil {
		return "", err
	}
	next := first + n - sr.first() + 1
	i := slices.IndexFunc(turn.Runs, func(r obsdb.RunRow) bool { return r.FirstStep == next })
	if i >= 0 {
		batches, err := sr.db.TranscriptBatches(sr.ctx, turn.Runs[i].ID)
		if err != nil {
			return "", &stepReadError{"transcript of run", err}
		}
		for _, b := range batches {
			if b.Input {
				eachResult(b, func(r core.ToolResultPart) {
					// A call id may repeat: the last result is this step's.
					if c := calls[r.CallID]; c != nil {
						c.Result = resultOf(r.Content, r.IsError)
					}
				})
			}
		}
	}
	switch turn.Status {
	case obsdb.TurnQueued, obsdb.TurnRunning, obsdb.TurnWaiting:
		return "", nil
	}
	for _, c := range calls {
		if c.Result != nil {
			continue
		}
		if i >= 0 {
			return "the turn's next step has no record of the result of a call of this one", nil
		}
		return "a call's result is recorded with the step it is sent to, and the turn has no step after this one: the call's span, where there is one, says how it went", nil
	}
	return "", nil
}

// decided fills the calls the run waited on from the run that resumed
// it: their results, the spans they ran in, and the runs they started
// (kids). why says why one has no result when none will come.
func (sr *stepRun) decided(calls map[string]*stepToolCall, toolSpans map[string]obsdb.Span) (kids []stepChild, why string, err error) {
	by := sr.det.ResumedBy
	recs, err := sr.db.StepRecords(sr.ctx, []obsdb.RunSteps{decidedIn(by)})
	if err != nil {
		return nil, "", &stepReadError{"steps of run", err}
	}
	resume, err := sr.db.Run(sr.ctx, by)
	if err != nil {
		return nil, "", &stepReadError{"run", err}
	}
	takeDecided(recs[by], calls, toolSpans)
	kids = []stepChild{}
	for _, kid := range resume.Children {
		if c := calls[kid.ParentCallID]; c != nil && kid.ID == by+"/resume/"+kid.ParentCallID {
			c.ChildRunID = kid.ID
			kids = append(kids, stepChildOf(kid))
		}
	}
	for _, c := range calls {
		if c.Result == nil && resume.Status != obsdb.StatusRunning && !resume.Settling {
			why = "the run that went on after the decision ended without a record of what the call answered"
		}
	}
	return kids, why, nil
}

// decidedIn is where a resume's records hold the calls it decided: with
// what it did before its first step, and in the first one.
func decidedIn(resume string) obsdb.RunSteps { return obsdb.RunSteps{Run: resume, From: -1, To: 1} }

// takeDecided gives the calls a run waited on their results and spans,
// from the records of its resume (decidedIn).
func takeDecided(recs obsdb.StepRecords, calls map[string]*stepToolCall, toolSpans map[string]obsdb.Span) {
	// The resume's first message holds every result; its own steps, whose
	// calls may bear the same ids, come after it.
	if len(recs.Messages) > 0 {
		eachResult(recs.Messages[0], func(r core.ToolResultPart) {
			if c := calls[r.CallID]; c != nil && c.Result == nil {
				c.Result = resultOf(r.Content, r.IsError)
			}
		})
	}
	for _, sp := range recs.Spans {
		if cid, _ := sp.Attrs["gen_ai.tool.call.id"].(string); calls[cid] != nil && decidedSpan(sp) {
			toolSpans[cid] = sp
		}
	}
}

// decidedSpan is whether a call's span is of one the run before asked
// for: the resume ran or refused it as a person said.
func decidedSpan(sp obsdb.Span) bool {
	return obsdb.AttrTrue(sp.Attrs, "weft.tool.approved") && sp.Attrs["weft.tool.approved_by"] == nil ||
		sp.Attrs["weft.tool.denied_by"] == "approval"
}

// eachResult calls f with the tool results of a transcript batch.
func eachResult(b obsdb.TranscriptBatch, f func(core.ToolResultPart)) {
	var msgs []core.Message
	if json.Unmarshal(b.Messages, &msgs) != nil {
		return
	}
	for _, m := range msgs {
		for _, p := range m.Content {
			if r, ok := p.(core.ToolResultPart); ok {
				f(r)
			}
		}
	}
}

func stepChildOf(kid obsdb.RunRow) stepChild {
	return stepChild{ID: kid.ID, CallID: kid.ParentCallID, Agent: kid.Agent, Status: runWord(kid), Usage: kid.Usage, rec: kid}
}

// writeStepError answers a failed assembly: 404 for a step nothing records,
// dbError's mapping for a failed read.
func writeStepError(w http.ResponseWriter, r *http.Request, id string, n int, err error) {
	var re *stepReadError
	switch {
	case errors.Is(err, errNoStep):
		notFound(w, r, "no step "+strconv.Itoa(n)+" of run "+id)
	case errors.As(err, &re):
		dbError(w, r, re.noun, id, re.err)
	default:
		dbError(w, r, "run", id, err)
	}
}

// readStepEvents keeps step n's of the run's events: from its step_start
// to the first event that is not step n's — one naming another step
// (step_start, step_finish and steered carry the step, as does their
// record's weft.step.index), anything but a steer of step n once step n's
// step_finish passed, or run_finish. So a lost step_start never folds the
// next step's events into this one; the lost position is the gap hole.
// Step 0 also keeps what precedes its step_start after run_start — a
// resume's approved calls, which the transcript files under step 0 too.
func (sr *stepRun) readStepEvents(n int) stepEvents {
	var out stepEvents
	from, ok := sr.start[n]
	if !ok || n == 0 {
		from = 0
	}
	events, end := sr.recs.Events, -1
walk:
	for i := from; i < len(events); i++ {
		pe, h := events[i], sr.heads[i]
		switch h.Type {
		case "step_start":
			if h.Index == n && !out.found {
				out.found, out.start = true, &pe
				out.ahead = len(out.events)
			} else if out.found || h.Index > n {
				end = i
				break walk
			}
		case "run_finish":
			out.pendingCalls = map[string]bool{}
			for _, a := range h.Approvals {
				out.pendingCalls[a.Call.ID] = true
			}
			end = i
			break walk
		case "run_start":
			continue
		}
		if !out.found {
			if h.Type == "step_finish" && h.Index > n {
				break // past step n without its step_start
			}
			if n == 0 {
				out.events = append(out.events, pe)
			}
			continue
		}
		otherStep := (h.Type == "step_finish" && h.Index != n) || (h.Type == "steered" && h.Step != n)
		steerOfN := h.Type == "steered" && h.Step == n
		if otherStep || (out.finish != nil && !steerOfN) {
			end = i
			break
		}
		out.events = append(out.events, pe)
		if h.Type == "step_finish" && h.Index == n {
			out.finish = &pe
			_ = json.Unmarshal(pe.Event, &out.finishBody)
		}
	}
	if !out.found {
		out.events, out.ahead = nil, 0
		return out
	}
	// The positions missing inside the step, up to the event that ended it.
	last := out.events[0].Pos
	inside := out.events[1:]
	if end >= 0 {
		inside = append(slices.Clone(inside), events[end])
	}
	for _, pe := range inside {
		out.gap = out.gap || pe.Pos > last+1
		last = max(last, pe.Pos)
	}
	return out
}

// serveRunStep answers /v1/runs/{id}/steps/{n}.
func (s *Server) serveRunStep(w http.ResponseWriter, r *http.Request, id, item string) {
	n, ok := stepOrdinal(w, r, item)
	if !ok {
		return
	}
	sr, err := s.loadStepRun(r.Context(), id, n-1, n+1) // the request's messages_ref may name the step before
	if err != nil {
		writeStepError(w, r, id, n, err)
		return
	}
	s.writeStep(w, r, sr, n)
}

// stepOrdinal reads a step's path segment; false when it is none (400
// sent).
func stepOrdinal(w http.ResponseWriter, r *http.Request, item string) (int, bool) {
	n, err := strconv.Atoi(item)
	if err != nil || n < 0 || strconv.Itoa(n) != item {
		badRequest(w, r, "the step must be a non-negative integer ordinal")
		return 0, false
	}
	return n, true
}

// writeStep answers with step n of sr's run, in the run's own index.
func (s *Server) writeStep(w http.ResponseWriter, r *http.Request, sr *stepRun, n int) {
	doc, err := sr.assembleStep(n)
	if err == nil {
		doc.Turn, err = sr.stepTurn(n)
	}
	ctl := s.control(r)
	if err == nil {
		err = s.stepHolds(ctl, sr.det.RunRow, n, &doc)
	}
	if err != nil {
		writeStepError(w, r, sr.id, n, err)
		return
	}
	if ctl.unavailable(w, r) {
		return
	}
	s.priceStep(r.Context(), &doc, sr.det)
	writeJSON(w, r, http.StatusOK, doc)
}

// stepCost prices a step's own model call at the model that answered it,
// else the model it requested, else the run's.
func (s *Server) stepCost(m stepModel, u core.Usage, unreported bool, run obsdb.RunRow) costFields {
	if unreported {
		return cost{badge: costUnknown, reason: derivedUsageUnknown, cache: cacheOf(u)}.fields()
	}
	provider, model := cmp.Or(m.AnsweredProvider, m.Provider), cmp.Or(m.Answered, m.Requested)
	if model == "" {
		provider, model = run.Provider, run.Model
	}
	return price(s.pricing, cmp.Or(provider, run.Provider), model, u).fields()
}

// priceStep sets the step's cost (stepCost), and each child's own and
// delegated figures as its run row carries them.
func (s *Server) priceStep(ctx context.Context, doc *stepDoc, det obsdb.RunDetail) {
	f := s.stepCost(doc.Model, doc.Usage, doc.usageUnreported, det.RunRow)
	doc.costFields = &f
	c := s.coster(ctx)
	kids := make([]obsdb.RunRow, len(doc.Children))
	for i := range doc.Children {
		kids[i] = doc.Children[i].rec
	}
	c.primeTrees(kids)
	for i := range doc.Children {
		rc := c.cost(doc.Children[i].rec)
		doc.Children[i].costFields = rc.own.fields()
		doc.Children[i].delegatedFields = rc.delegated.delegatedFields()
	}
}

// stepTurn is the place of the run's step n in its turn.
func (sr *stepRun) stepTurn(n int) (*stepTurn, error) {
	turn, first, err := sr.place()
	if err != nil || turn == nil {
		return nil, err
	}
	out := &stepTurn{Key: turn.Key, Turn: turn.Number, Step: first + n - sr.first(), Attempts: []string{sr.id}}
	for _, st := range turn.Steps {
		if st.Index == out.Step {
			out.Attempts = st.Runs
		}
	}
	return out, nil
}

// stepSpans are a step's spans: its chat span, that span's attempts and
// its tool spans by call id.
type stepSpans struct {
	chat     *obsdb.Span
	attempts []obsdb.Span
	tools    map[string]obsdb.Span
}

func (sr *stepRun) spansOf(n int) stepSpans {
	out := stepSpans{tools: map[string]obsdb.Span{}}
	var asked time.Time // when the model was, in a run that went on from another
	for _, sp := range sr.recs.Spans {
		if sr.det.ResumedFrom != "" && spanStep(sp) == n && sp.Attrs["gen_ai.operation.name"] == "chat" && (asked.IsZero() || sp.Start.Before(asked)) {
			asked = sp.Start
		}
	}
	for _, sp := range sr.recs.Spans {
		if spanStep(sp) != n {
			continue
		}
		switch sp.Attrs["gen_ai.operation.name"] {
		case "chat":
			if out.chat == nil {
				out.chat = &sp
			}
		case "execute_tool":
			if sp.Start.Before(asked) {
				continue // of a call the run before asked for: its step has it
			}
			if cid, _ := sp.Attrs["gen_ai.tool.call.id"].(string); cid != "" {
				out.tools[cid] = sp
			} else if sr.det.Derived {
				// gen_ai.tool.call.id is only recommended: a stock call
				// without one is keyed by its span (derivedSpanKey) and
				// served with call_id "".
				out.tools[derivedSpanKey+sp.SpanID] = sp
			}
		}
	}
	if out.chat != nil {
		for _, sp := range sr.recs.Spans {
			if sp.ParentSpanID == out.chat.SpanID && sp.Attrs["weft.attempt.index"] != nil {
				out.attempts = append(out.attempts, sp)
			}
		}
	}
	return out
}

// stepCalls are the calls a step's model asked for, in the order its
// records name them.
type stepCalls struct {
	order []string
	of    map[string]*stepToolCall
	// stripped are the calls whose own events say that their content was
	// dropped (weft.content stripped or none).
	stripped map[string]bool
	// handedBack: the run ended with the calls, which a weft session runs
	// after it. The turn's next step was sent their results.
	handedBack bool
}

// call is the call of an id, added when it is new.
func (cs *stepCalls) call(id, name string) *stepToolCall {
	if c, ok := cs.of[id]; ok {
		return c
	}
	c := &stepToolCall{CallID: id, Name: name, Args: json.RawMessage("null")}
	cs.of[id] = c
	cs.order = append(cs.order, id)
	return c
}

// callsOf are step n's calls with what the run's own records say of them.
func (sr *stepRun) callsOf(n int, evs stepEvents, spans stepSpans, maxTokens bool) *stepCalls {
	made := &stepCalls{of: map[string]*stepToolCall{}, stripped: map[string]bool{}}
	callOf := made.call
	decidedHere := map[string]bool{} // the calls of the run it resumes: that run's step has them
	for i, pe := range evs.events {
		h := headOf(pe)
		if i < evs.ahead {
			decidedHere[h.CallID] = true
			continue
		}
		off := pe.Content == "stripped" || pe.Content == "none"
		switch h.Type {
		case "tool_start":
			c := callOf(h.CallID, h.Name)
			c.Seq, c.started = h.Seq, &pe.Time
			if len(h.Args) > 0 {
				c.Args = h.Args
			}
			made.stripped[h.CallID] = made.stripped[h.CallID] || off
		case "tool_approval_requested":
			if h.Call == nil {
				continue
			}
			c := callOf(h.Call.ID, h.Call.Name)
			c.Pending, c.Seq = true, h.Seq
			if len(h.Call.Args) > 0 {
				c.Args = h.Call.Args
			}
			made.stripped[h.Call.ID] = made.stripped[h.Call.ID] || off
		case "tool_finish":
			c := callOf(h.CallID, h.Name)
			c.Pending, c.finished = false, &pe.Time
			c.Result = resultOf(h.Content, h.IsError)
			if pe.TruncatedBytes > 0 { // the destination's cap, on the record
				c.Result.Bytes, c.Result.Truncated = c.Result.Bytes+pe.TruncatedBytes, true
			}
			made.stripped[h.CallID] = made.stripped[h.CallID] || off
		}
	}
	made.handedBack = len(made.order) == 0 && sr.det.StoppedBy == stoppedCallsReturned
	// A call a rule refused never ran: weft sends its span alone.
	var refused []obsdb.Span
	if !sr.det.Derived && !made.handedBack {
		for cid, sp := range spans.tools {
			if made.of[cid] == nil && (spans.chat != nil || !decidedHere[cid]) { // the chat span tells the two apart (spansOf)
				refused = append(refused, sp)
			}
		}
		slices.SortFunc(refused, func(a, b obsdb.Span) int {
			return cmp.Or(a.Start.Compare(b.Start), strings.Compare(a.SpanID, b.SpanID))
		})
	}
	// Neither those calls nor the ones a max_tokens step or a session's
	// has tool events: the step's messages name them.
	if maxTokens || made.handedBack || len(refused) > 0 {
		for _, m := range sr.messagesOf(n) {
			for _, part := range m.Content {
				switch part := part.(type) {
				case core.ToolCallPart:
					if c := callOf(part.ID, part.Name); len(part.Args) > 0 {
						c.Args = part.Args
					}
				case core.ToolResultPart:
					if c, ok := made.of[part.CallID]; ok && c.Result == nil {
						c.Result = resultOf(part.Content, part.IsError)
					}
				}
			}
		}
	}
	for _, sp := range refused {
		// Content off: the messages did not name it, its span does.
		cid, _ := sp.Attrs["gen_ai.tool.call.id"].(string)
		name, _ := sp.Attrs["gen_ai.tool.name"].(string)
		callOf(cid, name)
	}
	if sr.det.Derived {
		made.fromSpans(spans.tools)
	}
	return made
}

// messagesOf are the messages step n added to the transcript.
func (sr *stepRun) messagesOf(n int) (out []core.Message) {
	for _, b := range sr.recs.Messages {
		var msgs []core.Message
		if b.Step == n && json.Unmarshal(b.Messages, &msgs) == nil {
			out = append(out, msgs...)
		}
	}
	return out
}

// fromSpans adds the calls of a derived run, whose execute_tool spans
// alone name them, in the reader's seq order (weft.tool.seq, stamped by
// obsdb.StockRunSpans). Each is badged derived; its arguments and result
// are the span's gen_ai.tool.call.arguments and gen_ai.tool.call.result
// when the producer captured content (obsdb.StockToolContent, weft's
// record contract §9), else unknown (args null, no result) — never an
// empty value.
func (cs *stepCalls) fromSpans(tools map[string]obsdb.Span) {
	var spans []obsdb.Span
	for _, sp := range tools {
		spans = append(spans, sp)
	}
	slices.SortFunc(spans, func(a, b obsdb.Span) int {
		x, _ := attrInt64(a.Attrs["weft.tool.seq"])
		y, _ := attrInt64(b.Attrs["weft.tool.seq"])
		return int(x - y)
	})
	for _, sp := range spans {
		cid, _ := sp.Attrs["gen_ai.tool.call.id"].(string)
		key := cid
		if key == "" {
			key = derivedSpanKey + sp.SpanID
		}
		name, _ := sp.Attrs["gen_ai.tool.name"].(string)
		c := cs.call(key, name)
		c.CallID = cid
		c.Seq, _ = attrInt64(sp.Attrs["weft.tool.seq"])
		c.Badge = string(obsdb.HoleDerived)
		args, result, hasArgs, hasResult := obsdb.StockToolContent(sp.Attrs)
		if hasArgs {
			c.Args = args
		}
		if hasResult {
			c.Result = &stepToolResult{Content: result, IsError: sp.StatusCode == 2, Bytes: int64(len(result))}
		}
	}
}

// assembleStep is step n of sr's run as the step route serves it.
// errNoStep for a step nothing records; a *stepReadError for a failed
// read.
func (sr *stepRun) assembleStep(n int) (stepDoc, error) {
	ctx, id, det, comps := sr.ctx, sr.id, sr.det, sr.comps
	item := strconv.Itoa(n)
	evs := sr.readStepEvents(n)
	var err error
	reqHole, reqCause := det.RequestsHoleCause()
	var reqs []obsdb.RequestRecord
	if reqHole == "" {
		if reqs, err = sr.db.Requests(ctx, id, obsdb.RequestQuery{Step: &n, Limit: maxRequestsLimit}); err != nil {
			return stepDoc{}, &stepReadError{"requests of run", err}
		}
	}
	// The step exists when something records it: its step_start, a
	// request record, a span of it, or the run row's step count (a run
	// whose events were lost). A step past all of them is 404, a running
	// run's next step included.
	counted := n >= sr.first() && n < sr.first()+det.Steps
	if !evs.found && len(reqs) == 0 && !counted && !slices.ContainsFunc(sr.recs.Spans, func(sp obsdb.Span) bool { return spanStep(sp) == n }) {
		return stepDoc{}, errNoStep
	}

	holes := holeSet{}
	// A derived run (obsdb.RunRow.Derived, weft's record contract §9)
	// recorded no event, request or messages record by construction:
	// its one reason is derivedBadge's, added first so no later guess
	// (a gap, an old weft) takes the badge's words.
	derived := det.Derived
	if derived {
		b := derivedBadge()
		holes.add(obsdb.HoleDerived, b.Reason, b.Fix)
	}
	doc := stepDoc{
		RunID: id, Step: n,
		Attempts: []stepAttempt{}, Events: []posEvent{}, ToolCalls: []stepToolCall{},
		Children: []stepChild{},
	}

	doc.eventsLost = !evs.found || (evs.gap && det.Status != obsdb.StatusRunning)
	// Events, status, timing, usage.
	for _, pe := range evs.events {
		doc.Events = append(doc.Events, posEventOf(pe))
	}
	if evs.start != nil {
		t := evs.start.Time
		doc.Started = &t
	}
	if evs.finish != nil {
		t := evs.finish.Time
		doc.Finished = &t
		doc.Reason = string(evs.finishBody.Reason)
		doc.LatencyMS, doc.TTFTMS = evs.finishBody.LatencyMS, evs.finishBody.TTFTMS
		doc.Usage = evs.finishBody.Usage
	}
	// A running run's missing positions may still be in flight (runHoles'
	// rule): a gap only once it stopped.
	if evs.gap && det.Status != obsdb.StatusRunning {
		holes.add(obsdb.HoleGap, "positions are missing from this step's event stream: a destination dropped a batch", holeFix(obsdb.HoleGap))
	}
	if doc.Reason == string(core.StopMaxTokens) {
		holes.note(obsdb.HoleMaxTokens)
	}

	spans := sr.spansOf(n)
	chat, attemptSpans, toolSpans := spans.chat, spans.attempts, spans.tools
	if doc.Started == nil && chat != nil {
		t := chat.Start
		doc.Started = &t
	}
	if derived && chat != nil {
		// What the chat span says of its own call: its end and its
		// usage (gen_ai.usage.*, the call's own — the step's figure,
		// priced as any other).
		t := chat.End
		doc.Finished = &t
		doc.Usage, doc.usageUnreported = spanUsage(chat.Attrs)
	} else if derived {
		doc.usageUnreported = true // no chat span: no usage reported for the step
	}

	stripped := false
	for _, rec := range reqs {
		stripped = stripped || rec.Content == obsdb.HoleStripped
	}
	if stripped {
		holes.add(obsdb.HoleStripped, "this run's records were content-off: the step's system prompt, catalog, messages, tool arguments and results were dropped before they were stored", holeFix(obsdb.HoleStripped))
	}
	maxTokens := doc.Reason == string(core.StopMaxTokens)
	made := sr.callsOf(n, evs, spans, maxTokens)
	calls := made.of
	if made.handedBack {
		why, err := sr.answers(n, calls)
		if err != nil {
			return stepDoc{}, err
		}
		if why != "" && !stripped {
			holes.add(obsdb.HoleNotRecorded, why, "")
		}
		turn, first, err := sr.place()
		if err != nil {
			return stepDoc{}, err
		}
		if turn != nil {
			for _, a := range turn.Approvals {
				if a.Run == id && a.Step == first+n-sr.first() {
					made.call(cmp.Or(a.Subagent, a.CallID), a.Tool).hold(heldOf(a))
				}
			}
		}
	}
	resumed := det.ResumedBy != "" && slices.ContainsFunc(made.order, func(cid string) bool { return calls[cid].Pending || evs.pendingCalls[cid] })
	if resumed {
		kids, why, err := sr.decided(calls, toolSpans)
		if err != nil {
			return stepDoc{}, err
		}
		if why != "" && !stripped {
			holes.add(obsdb.HoleNotRecorded, why, "")
		}
		doc.Children = kids
	}
	if maxTokens && len(made.order) == 0 && chat != nil {
		// Content-off: no messages were stored, so the calls' ids,
		// names and arguments are unknown; the chat span counts them.
		// One entry per call, stripped, so the step never reads as one
		// that made none.
		// The count is a span attribute, not a list: bounded, so a
		// hostile value cannot size the response.
		k, _ := attrInt64(chat.Attrs["weft.model.tool_calls"])
		if k > maxStepCountedCalls {
			holes.also(obsdb.HoleDerived, "the chat span counts "+strconv.FormatInt(k, 10)+" tool calls: the step lists the first "+
				strconv.Itoa(maxStepCountedCalls), "")
			k = maxStepCountedCalls
		}
		for i := range k {
			key := "#" + strconv.FormatInt(i, 10)
			c := made.call(key, "")
			c.CallID = ""
		}
	}
	for _, cid := range made.order {
		c := calls[cid]
		capped := c.Result != nil && truncatedMarker.MatchString(c.Result.Content) // by the agent's own cap, not a destination's
		if sp, ok := toolSpans[cid]; ok {
			c.Span = &stepSpan{ID: sp.SpanID, Started: sp.Start, Finished: sp.End, Status: spanStatus(sp.StatusCode)}
			if obsdb.AttrTrue(sp.Attrs, "weft.tool.pending") {
				c.Pending = true
			}
			if c.Result != nil && (stripped || made.stripped[cid]) {
				if b, ok := attrInt64(sp.Attrs["weft.tool.result_bytes"]); ok {
					c.Result.Bytes = b
				}
			}
			if cut, _ := attrInt64(sp.Attrs["weft.tool.truncated_bytes"]); c.Result != nil && cut > 0 {
				c.Result.Truncated, capped = true, true
			}
		}
		if c.Result == nil && evs.pendingCalls[cid] {
			c.Pending = true
		}
		c.Pending = c.Pending && !resumed
		switch {
		case stripped || made.stripped[cid]:
			c.Badge = string(obsdb.HoleStripped)
			holes.note(obsdb.HoleStripped)
		case maxTokens && c.Span == nil:
			c.Badge = string(obsdb.HoleMaxTokens)
		}
		if capped {
			reason, fix := obsdb.HoleNoteFor(obsdb.HoleTruncated, obsdb.CauseResultCap)
			holes.add(obsdb.HoleTruncated, reason, fix)
		}
	}

	// Children: the run's child runs that this step's calls started. A
	// child named <run>/<step>/<call> (the core's childRunID) is this
	// step's by its id alone — a call id may repeat across steps; only a
	// child named otherwise joins on its parent call id.
	prefix := id + "/" + item + "/"
	for _, kid := range det.Children {
		var c *stepToolCall
		ok := false
		switch {
		case strings.HasPrefix(kid.ID, prefix):
			c, ok = calls[kid.ParentCallID]
		case strings.HasPrefix(kid.ID, id+"/"):
			continue // another step's
		default:
			if c, ok = calls[kid.ParentCallID]; !ok {
				continue
			}
			if sp, ran := toolSpans[kid.ParentCallID]; ran && !beganDuring(kid, det.RunRow, &sp.Start, &sp.End) {
				continue
			}
		}
		if ok && c.ChildRunID == "" {
			c.ChildRunID = kid.ID
		}
		doc.Children = append(doc.Children, stepChildOf(kid))
	}
	for _, cid := range made.order {
		doc.ToolCalls = append(doc.ToolCalls, *calls[cid])
	}

	// Status.
	switch {
	case evs.finish != nil:
		doc.Status = stepOK
		for _, c := range doc.ToolCalls {
			if c.Pending {
				doc.Status = stepWaiting
			}
		}
	case !evs.found && (det.Status == obsdb.StatusRunning || (det.Settling && det.Status != obsdb.StatusFailed)):
		// Named by a request record of a running run whose step_start
		// is not stored yet, or counted by a settling run's root span
		// (obsdb.RunRow.Settling: the records behind it may still
		// land): in flight, not lost. Not a failed root's: its steps
		// read the run's outcome, as the found-events branch does.
		doc.Status = stepRunning
	case !evs.found && derived:
		// No event of a derived run exists: the chat span's status is
		// the step's, the run's failure its last step's.
		doc.Status = stepOK
		if (chat != nil && chat.StatusCode == 2) || (det.Status == obsdb.StatusFailed && n == sr.first()+det.Steps-1) {
			doc.Status = stepError
		}
	case !evs.found:
		// Counted by the run row or named by a request, but no event
		// records the step: the run's outcome, and the gap said — or,
		// for a weft run whose spans arrived and none of its records
		// did, not_recorded (cause no_logger: the app exported spans
		// only, obsdb.LostRecordsHole), the run's own reading.
		traced, err := sr.hasSpans()
		if err != nil {
			return stepDoc{}, err
		}
		if h, cause := obsdb.LostRecordsHole(det.RunRow, traced); h != "" {
			b := badgeFor(h, cause)
			holes.add(h, b.Reason, b.Fix)
		} else if !det.Settling {
			// A settling (failed) run's events may still land: no gap
			// until the window has passed, LostRecordsHole's rule.
			holes.add(obsdb.HoleGap, "the run counts this step, but no event of it was stored: a destination dropped its records", holeFix(obsdb.HoleGap))
		}
		doc.Status = stepOK
		if det.Status == obsdb.StatusFailed && n == sr.first()+det.Steps-1 {
			doc.Status = stepError
		}

	case det.Status == obsdb.StatusRunning:
		doc.Status = stepRunning
	case det.Status == obsdb.StatusInterrupted:
		doc.Status = stepError
		holes.note(obsdb.HoleInterrupted)
	case det.Settling && det.Status != obsdb.StatusFailed:
		// The step's events arrived, its step_finish not yet, and the
		// run's root span (not an Error one: a failed run's last step
		// ends without one) was stored moments ago: the rest may still
		// land.
		doc.Status = stepRunning
	default:
		doc.Status = stepError
		if h, cause := obsdb.TailLostHole(det.RunRow); h != "" {
			// The step began, its step_finish never arrived, and the
			// run's root span says it succeeded: the step ran to its
			// end and the record tail was dropped on the way — the
			// run's own gap, not a step that failed.
			b := badgeFor(h, cause)
			holes.add(h, b.Reason, b.Fix)
			// A failed run's last step stays an error: the counted gap
			// (events_lost) reads failed runs too, and their root says
			// how it ended.
			if det.Status != obsdb.StatusFailed || n != sr.first()+det.Steps-1 {
				doc.Status = stepOK
			}
		}
	}

	// The model: asked for (the request's, else the chat span's, else
	// the run's — derived), and the one that answered.
	modelCalled := len(reqs) > 0 || chat != nil || evs.finish != nil
	var first *obsdb.RequestRecord
	for i := range reqs {
		if first == nil || reqs[i].Attempt == 1 {
			first = &reqs[i]
			if reqs[i].Attempt == 1 {
				break
			}
		}
	}
	switch {
	case first != nil && first.Body.Model.Name != "":
		doc.Model.Provider, doc.Model.Requested = first.Body.Model.Provider, first.Body.Model.Name
	case chat != nil:
		doc.Model.Provider, _ = chat.Attrs["gen_ai.provider.name"].(string)
		doc.Model.Requested, _ = chat.Attrs["gen_ai.request.model"].(string)
	default:
		doc.Model.Provider, doc.Model.Requested = det.Provider, det.Model
		if modelCalled || !evs.found {
			holes.add(obsdb.HoleDerived, "the step's requested model is the run's: no request record or chat span of the step names it", holeFix(obsdb.HoleDerived))
		}
	}
	doc.Model.answeredBy(spans, evs.finish)

	if first != nil {
		doc.sysHash = first.SystemHash
		if first.SystemHash == "" {
			// No system text: a fact whoever reads, hidden or not.
			doc.sysText = new(string)
		}
	}
	// The request block: attempt 1, as the requests route serves it.
	switch {
	case derived:
		doc.Request = derivedBadge()
	case reqHole != "":
		b := badgeFor(reqHole, reqCause)
		doc.Request = b
		holes.add(reqHole, b.Reason, b.Fix)
	case first != nil:
		res := resolver{ctx: ctx, db: sr.db, run: id, prompts: map[string]any{}, catalogs: map[string]any{}}
		row := requestRow{
			Index: first.Index, Step: first.Step, Attempt: first.Attempt, Time: first.Time,
			SystemHash: first.SystemHash, CatalogHash: first.CatalogHash,
			Content: string(first.Content), TruncatedBytes: first.TruncatedBytes, Body: first.Body,
		}
		if row.Body.Tools.Names == nil {
			row.Body.Tools.Names = []string{}
		}
		if row.Prompt, err = res.prompt(first.SystemHash, stripped); err == nil {
			row.Tools, err = res.catalog(first.CatalogHash, stripped)
		}
		if err != nil {
			return stepDoc{}, &stepReadError{"requests of run", err}
		}
		doc.Request = row
		if d, ok := row.Prompt.(promptDoc); ok {
			doc.sysText = &d.Text
		}
		if first.Content != "" {
			holes.note(first.Content)
		}
		for _, v := range []any{row.Prompt, row.Tools} {
			switch d := v.(type) {
			case holeRef:
				if d.Badge != string(obsdb.HoleStripped) {
					holes.note(obsdb.Hole(d.Badge))
				}
			case promptDoc:
				if d.Content == string(obsdb.HoleTruncated) {
					holes.add(obsdb.HoleTruncated, "the step's system prompt was cut by a destination's cap", holeFix(obsdb.HoleTruncated))
				}
			case catalogDoc:
				if d.Content == string(obsdb.HoleTruncated) {
					holes.add(obsdb.HoleTruncated, "the step's tool catalog was cut by a destination's cap", holeFix(obsdb.HoleTruncated))
				}
			}
		}
	case modelCalled && doc.Status != stepRunning && !det.Settling:
		// Not while the step runs or the run settles: the record may
		// still land (Messages in's rule below).
		gap := badgeFields{Badge: string(obsdb.HoleGap), Reason: "the step called the model, but no request record of it was stored", Fix: holeFix(obsdb.HoleGap)}
		doc.Request = gap
		holes.add(obsdb.HoleGap, gap.Reason, gap.Fix)
	}

	// Attempts: request records joined to attempt spans on the attempt
	// number (weft's ADR 0028 §7); without attempt spans, attempt 1 joins the
	// chat span.
	byAttempt := map[int64]*stepAttempt{}
	att := func(n int64) *stepAttempt {
		if a, ok := byAttempt[n]; ok {
			return a
		}
		a := &stepAttempt{Attempt: n}
		byAttempt[n] = a
		return a
	}
	// A request record without an attempt number (a body that did not
	// parse: content derived) is still an attempt — listed by its
	// request index, badged derived — so the count agrees with the
	// requests route. The step's only record, unnumbered, is the call
	// the spans time: it joins the first attempt there (attempt 1, or
	// the lowest attempt span), never a second attempt beside it.
	var unnumbered []stepAttempt
	numbered := false
	for _, rec := range reqs {
		numbered = numbered || rec.Attempt > 0
	}
	for _, rec := range reqs {
		idx := rec.Index
		if rec.Attempt <= 0 && (numbered || len(reqs) > 1) {
			unnumbered = append(unnumbered, stepAttempt{
				Model: rec.Body.Model.Name, Provider: rec.Body.Model.Provider,
				RequestIndex: &idx, Badge: string(obsdb.HoleDerived),
			})
			holes.add(obsdb.HoleDerived, "a request record of this step carried no attempt number (its body did not parse): it is listed by its request index", "")
			continue
		}
		num := rec.Attempt
		if num <= 0 {
			num = 0
			for _, sp := range attemptSpans {
				if k, ok := attrInt64(sp.Attrs["weft.attempt.index"]); ok && k > 0 && (num == 0 || k < num) {
					num = k
				}
			}
			num = max(num, 1)

			holes.add(obsdb.HoleDerived, "the step's request record carried no attempt number (its body did not parse): it is joined to attempt "+
				strconv.FormatInt(num, 10)+", the first the spans time", "")
		}
		a := att(num)
		a.RequestIndex = &idx
		a.Model, a.Provider = rec.Body.Model.Name, rec.Body.Model.Provider
		if rec.Attempt <= 0 {
			a.Badge = string(obsdb.HoleDerived)
		}
	}

	fromSpan := func(a *stepAttempt, sp obsdb.Span) {
		if m, _ := sp.Attrs["gen_ai.request.model"].(string); m != "" {
			a.Model = m
		}
		if p, _ := sp.Attrs["gen_ai.provider.name"].(string); p != "" {
			a.Provider = p
		}
		switch sp.StatusCode {
		case 1:
			a.Outcome = "ok"
		case 2:
			a.Outcome = "error"
		}
		a.ErrorType, _ = sp.Attrs["error.type"].(string)
		if ms, ok := attrInt64(sp.Attrs["weft.attempt.retry_after_ms"]); ok {
			a.RetryAfterMS = ms
		}
		a.Layer, _ = sp.Attrs["weft.attempt.layer"].(string)
		a.HTTPStatus, _ = attrInt64(sp.Attrs["http.response.status_code"])
		a.WaitMS, _ = attrInt64(sp.Attrs["weft.attempt.wait_ms"])
		if sp.StatusCode == 2 {
			a.Error = sp.StatusMessage
			a.GiveUp, _ = sp.Attrs["weft.attempt.giveup_reason"].(string)
		}
		st, en := sp.Start, sp.End
		if !st.IsZero() {
			a.Started = &st
		}
		if !en.IsZero() {
			a.Finished = &en
		}
		a.SpanID = sp.SpanID
	}
	spanWithoutRequest := false
	for _, sp := range attemptSpans {
		if k, ok := attrInt64(sp.Attrs["weft.attempt.index"]); ok && k > 0 {
			if _, known := byAttempt[k]; !known && reqHole == "" {
				spanWithoutRequest = true
			}
			fromSpan(att(k), sp)
		}
	}
	if len(attemptSpans) == 0 && chat != nil {
		fromSpan(att(1), *chat)
	}
	keys := make([]int64, 0, len(byAttempt))
	for k := range byAttempt {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		a := byAttempt[k]
		if a.Model == "" {
			a.Model = doc.Model.Requested
		}
		doc.Attempts = append(doc.Attempts, *a)
	}
	doc.Attempts = append(doc.Attempts, unnumbered...)
	// The attempts' outcomes and the answering model come from spans
	// (the chat span's gen_ai.response.model, the attempt spans): obsdb
	// serves no event record's attributes, so the step_finish record's
	// own gen_ai.response.model is not read. A run with no spans says
	// why: it ran without a tracer. A running step's chat span is not
	// exported until its call ends — nothing is missing yet.
	var attBadge obsdb.Hole
	var attReason, attFix string
	traced := true
	if chat == nil {
		if traced, err = sr.hasSpans(); err != nil {
			return stepDoc{}, err
		}
	}
	switch {
	case doc.Status == stepRunning:
	case derived:
		// Its attempts are its chat span: there is no attempt reporting
		// to miss in a producer that is not weft.
	case !traced && (evs.finish != nil || modelCalled || !evs.found):
		attBadge = obsdb.HoleNotRecorded
		attReason, attFix = obsdb.HoleNoteFor(obsdb.HoleNotRecorded, obsdb.CauseNoSpans)
	case chat == nil && modelCalled:
		attBadge, attReason = obsdb.HoleGap, "the step called the model, but its chat span was not stored: a destination dropped it"
	case chat != nil && len(attemptSpans) == 0 && chat.Attrs["weft.stream"] == nil:
		attBadge, attReason = obsdb.HoleNotRecorded, "the step's chat span has no attempt spans and no stream timing: it was recorded by a weft before attempt reporting"
	case spanWithoutRequest:
		attBadge, attReason = obsdb.HoleGap, "an attempt span of this step has no request record: a destination dropped it"
	}
	if attBadge != "" {
		if attFix == "" {
			attFix = holeFix(attBadge)
		}
		doc.AttemptsBadge = &badgeFields{Badge: string(attBadge), Reason: attReason, Fix: attFix}
		holes.add(attBadge, attReason, attFix)
	}

	// The compaction view the step's request carried.
	for _, c := range comps {
		if c.Scope != obsdb.CompactionRun || c.Step != n {
			continue
		}
		note := badgeFields{Badge: string(obsdb.HoleCompacted),
			Reason: "the model saw a compacted view: a PrepareStep replaced part of the transcript for this step's request",
			Fix:    holeFix(obsdb.HoleCompacted)}
		doc.Compaction = &stepCompaction{
			Scope: c.Scope, Index: c.Index, FromSeq: c.FromSeq, ToSeq: c.ToSeq, Hash: c.Hash,
			Replaced: c.Replaced, Entries: c.Entries, badgeFields: note,
		}
		holes.add(obsdb.HoleCompacted, note.Reason, note.Fix)
		break
	}

	// Messages in: the request's messages_ref, resolved to a count.
	switch {
	case derived:
		doc.MessagesIn.badgeFields = derivedBadge()
	case reqHole != "":
		doc.MessagesIn.badgeFields = badgeFor(reqHole, reqCause)
	case first == nil:
		// A running step, or any step of a settling run (its records
		// may trail its stored root span), is not missing its request
		// record yet: no gap until the window has passed.
		if modelCalled && doc.Status != stepRunning && !det.Settling {
			doc.MessagesIn.badgeFields = badgeFields{Badge: string(obsdb.HoleGap), Reason: "no request record of the step was stored", Fix: holeFix(obsdb.HoleGap)}
		}
	default:
		ref := first.Body.MessagesRef
		doc.MessagesIn.Count, doc.MessagesIn.Index = ref.Count, ref.Index
		switch {
		case first.Content == obsdb.HoleStripped:
			doc.MessagesIn.badgeFields = badgeFields{Badge: string(obsdb.HoleStripped),
				Reason: "a content-off chain removes messages_ref.index: the count is kept, the messages are not stored",
				Fix:    holeFix(obsdb.HoleStripped)}
		case doc.Compaction != nil && ref.Index != nil && *ref.Index == doc.Compaction.Index:
			doc.MessagesIn.badgeFields = doc.Compaction.badgeFields
		case ref.Index != nil && det.Status != obsdb.StatusRunning:
			// The index names a messages record: a growth batch or a
			// stored compaction view. Neither stored, once the run
			// stopped (a running run's may be in flight), is a dropped
			// record.

			known := false
			for _, c := range comps {
				known = known || (c.Scope == obsdb.CompactionRun && c.Index == *ref.Index)
			}
			if !known {
				known = slices.ContainsFunc(sr.recs.Messages, func(b obsdb.TranscriptBatch) bool { return b.Index == *ref.Index })
			}
			if !known {
				batches, err := sr.transcript()
				if err != nil {
					return stepDoc{}, err
				}
				for _, b := range batches {
					known = known || b.Index == *ref.Index
				}
			}
			if !known {
				doc.MessagesIn.badgeFields = badgeFields{Badge: string(obsdb.HoleGap),
					Reason: "the request's messages_ref names messages record " + strconv.FormatInt(*ref.Index, 10) +
						", which was not stored: a destination dropped it",
					Fix: holeFix(obsdb.HoleGap)}
			}
		}

	}
	// Every block's badge lands in holes — messages_in's too, whichever
	// identity reads the step (the request block may be hidden).
	if b := doc.MessagesIn.badgeFields; b.Badge != "" {
		holes.add(obsdb.Hole(b.Badge), b.Reason, b.Fix)
	}
	if first != nil && first.Content == obsdb.HoleDerived {
		holes.add(obsdb.HoleDerived, "the step's request record did not parse: its body is empty and its hashes come from the record's attributes", "")
	}
	// Last, what the recorder did to the events' content (their
	// weft.content.* attributes) — after every specific reason, so it
	// only fills what nothing else named: a content-off chain's or the
	// core's capture-off mark is stripped; a destination's cap on the
	// events is truncated, its bytes summed, beside any other cut of
	// the step (the core's result cap, a capped prompt or catalog).
	var cut int64
	for _, pe := range evs.events {
		if pe.Content == "stripped" || pe.Content == "none" {
			holes.note(obsdb.HoleStripped)
		}
		if pe.TruncatedBytes > 0 {
			cut += pe.TruncatedBytes
		}
	}
	if cut > 0 {
		holes.also(obsdb.HoleTruncated, "a destination's cap cut "+strconv.FormatInt(cut, 10)+" bytes from this step's events before they were stored", holeFix(obsdb.HoleTruncated))
	}
	doc.Holes = holes.list()
	return doc, nil
}

// derivedSpanKey prefixes the key of a derived run's tool call whose
// execute_tool span carries no gen_ai.tool.call.id: the span id keys it
// (no call id can collide: the prefix is not one a producer writes).
const derivedSpanKey = "\x00span:"

// spanUsage is a span's gen_ai.usage.* as a core.Usage (absent keys
// 0); unreported is true when it carries none of the keys or they are
// all zero — the run row's rule (usagePending), so a step never reads a
// known $0 where its run reads unknown.
func spanUsage(attrs map[string]any) (u core.Usage, unreported bool) {
	n := func(k string) int64 {
		v, _ := attrInt64(attrs[k])
		return v
	}
	u = core.Usage{
		InputTokens: n("gen_ai.usage.input_tokens"), OutputTokens: n("gen_ai.usage.output_tokens"),
		CachedInputTokens: n("gen_ai.usage.cache_read.input_tokens"),
		CacheWriteTokens:  n("gen_ai.usage.cache_creation.input_tokens"),
		ReasoningTokens:   n("gen_ai.usage.reasoning.output_tokens"),
	}
	return u, u == (core.Usage{})
}

// spanStep is a span's weft.step.index, -1 when it has none.
func spanStep(sp obsdb.Span) int {
	if n, ok := attrInt64(sp.Attrs["weft.step.index"]); ok {
		return int(n)
	}
	return -1
}

// attrInt64 reads a numeric span attribute however the backend stored
// it (int64, float64, or a numeric string).
func attrInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// The step and transcript helpers below.

// stepMessage is one of the run's own messages and the step it joined.
type stepMessage struct {
	step int
	msg  core.Message
}

// runSteps returns the run's own messages (every record but the input
// one), each with its step: the stored step when every record carries
// one, else the order walk.
func runSteps(batches []obsdb.TranscriptBatch) ([]stepMessage, error) {
	stored := true
	var out []stepMessage
	for _, b := range batches {
		if b.Input || len(b.Messages) == 0 || string(b.Messages) == "null" {
			continue
		}
		var batch []core.Message
		if err := json.Unmarshal(b.Messages, &batch); err != nil {
			return nil, fmt.Errorf("messages body: %w", err)
		}
		if b.Step < 0 {
			stored = false
		}
		for _, m := range batch {
			out = append(out, stepMessage{step: b.Step, msg: m})
		}
	}
	if !stored {
		at := -1
		for i := range out {
			if out[i].msg.Role == core.RoleAssistant {
				at++
			}
			out[i].step = max(at, 0)
		}
	}
	return out, nil
}

// allRequests reads every request record of the run, in index order.
func allRequests(ctx context.Context, db obsdb.DB, id string) ([]obsdb.RequestRecord, error) {
	q := obsdb.RequestQuery{Limit: maxRequestsLimit}
	var out []obsdb.RequestRecord
	for {
		page, err := db.Requests(ctx, id, q)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < q.PageLimit() {
			return out, nil
		}
		q.From = page[len(page)-1].Index + 1
	}
}

// allEvents reads every stored event of the run in position order,
// with the gaps the pages reported.
func allEvents(ctx context.Context, db obsdb.DB, id string) ([]obsdb.PosEvent, []int64, error) {
	var (
		out   []obsdb.PosEvent
		gaps  []int64
		after int64 = -1
	)
	seen := map[int64]bool{}
	for {
		page, err := db.Events(ctx, id, after, 1000)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, page.Events...)
		for _, g := range page.Gaps {
			if !seen[g] {
				seen[g] = true
				gaps = append(gaps, g)
			}
		}
		if page.NextAfter == nil || len(page.Events) == 0 {
			sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
			return out, gaps, nil
		}
		after = *page.NextAfter
	}
}

// compactedNote is a fixture's "compacted_at" header: the run-scope
// compaction view (weft's ADR 0028 §8) the step's request carried instead of
// the plain transcript. wefttest.Replay ignores it (it decodes the
// fields it knows); it is there for the reviewer, and it is why the
// fixture's messages differ from the transcript.
type compactedNote struct {
	Index    int64  `json:"index"`
	Step     int    `json:"step"`
	FromSeq  int64  `json:"from_seq"`
	ToSeq    int64  `json:"to_seq"`
	Hash     string `json:"hash"`
	Replaced int    `json:"replaced"`
	Entries  int    `json:"entries"`
}

// noteOf is a view's compacted_at note: counts, range and hash, never
// its body.
func noteOf(v obsdb.Compaction) *compactedNote {
	return &compactedNote{
		Index: v.Index, Step: v.Step, FromSeq: v.FromSeq, ToSeq: v.ToSeq,
		Hash: v.Hash, Replaced: v.Replaced, Entries: v.Entries,
	}
}

// parseForkedFrom reads weft.forked_from "<run id>#<from_step>": the
// source run and the step (what follows the last "#"; a run id may
// hold one), ok false when it is not that shape.
func parseForkedFrom(forkedFrom string) (source string, step int, ok bool) {
	i := strings.LastIndexByte(forkedFrom, '#')
	if i <= 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(forkedFrom[i+1:])
	if err != nil || n < 0 {
		return "", 0, false
	}
	return forkedFrom[:i], n, true
}
