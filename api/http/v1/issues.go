package v1

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
)

// The issues of a session, a turn or a run:
//
//	GET /v1/sessions/{id}/issues
//	GET /v1/runs/{id}/issues
//
// The `issues` figure of a run, a turn and a step counts rows of these
// lists. An app's own log warnings are no issues: a run has log_warn and
// log_error for them.

// The kinds a run and a call have beside obsdb.IssueKind's.
const (
	issueRunFailed = "run_failed"
	issueUnknown   = "unknown"
)

type issuesDoc struct {
	Total      int     `json:"total"`
	NextOffset *int    `json:"next_offset"`
	Issues     []issue `json:"issues"`
}

type issue struct {
	// Kind is run_failed, unknown (a call ended and nothing says whether
	// the tool did its work) or an obsdb.IssueKind.
	Kind     string `json:"kind"`
	TurnKey  string `json:"turn_key,omitempty"`
	Position int    `json:"position,omitempty"`
	// Step is the turn's; the run's own index for a run of no turn. Null
	// for what no step did, and when the records do not say.
	Step *int `json:"step"`
	// RunID is null for a denied call no stored run is known to have
	// asked for.
	RunID  *string   `json:"run_id"`
	CallID string    `json:"call_id,omitempty"`
	Tool   string    `json:"tool,omitempty"`
	Agent  string    `json:"agent"`
	At     time.Time `json:"at"`
	// Text is the first line of the recorded error or reason.
	Text *string `json:"text"`
}

// runIssues is how many issues a run has: what its problems count, and
// its failure. A cancelled run did not fail.
func runIssues(rec obsdb.RunRow) int {
	n := rec.Problems.Issues()
	if runFailed(rec) {
		n++
	}
	return n
}

func runFailed(rec obsdb.RunRow) bool {
	return rec.Status == obsdb.StatusFailed && rec.ErrorType != obsdb.ErrorTypeCancelled
}

// turnIssues is how many issues a turn has: its own runs', and the calls
// its session denied, which no run counts.
func turnIssues(t obsdb.Turn) int {
	n := 0
	for _, r := range slices.Concat(t.Runs, t.Unseen) {
		n += runIssues(r)
	}
	for _, a := range t.Approvals {
		if a.State == obsdb.ApprovalDenied {
			n++
		}
	}
	return n
}

// lineMax cuts a one-line text.
const lineMax = 200

// firstLine is the first line of s that is not blank, cut at lineMax
// characters; nil when there is none.
func firstLine(s string) *string {
	for line := range strings.Lines(s) {
		if line = strings.TrimSpace(line); line != "" {
			line = cutRunes(line, lineMax)
			return &line
		}
	}
	return nil
}

func cutRunes(s string, most int) string {
	if utf8.RuneCountInString(s) > most {
		return string([]rune(s)[:most])
	}
	return s
}

// unknownOutcome is whether a call that ended in an error may have done
// its work all the same: it was cut off, or its answer was lost. weft
// says so of a call that a person must look at.
func unknownOutcome(errorType, text string) bool {
	switch errorType {
	case "timeout", "mcp_transport", "context.Canceled", "context.DeadlineExceeded", core.CodeOutcomeUnknown:
		return true
	}
	return strings.HasPrefix(text, core.CodeOutcomeUnknown+":")
}

// ownIssue is an issue of a run and where the run has it: step is the
// run's own, -1 for none. asked is set for a call the run before this one
// asked for, and this one ran or refused as a person said.
type ownIssue struct {
	issue
	step  int
	asked bool
}

// spanIssues are the issues the stored spans of a run say.
func spanIssues(rec obsdb.RunRow, recs obsdb.StepRecords) []ownIssue {
	var out []ownIssue
	for _, i := range obsdb.SpanIssues(recs.Spans) {
		sp := i.Span
		own := ownIssue{issue: issue{Kind: string(i.Kind), RunID: &rec.ID, Agent: rec.Agent, At: sp.End}, step: spanStep(sp)}
		if op, _ := sp.Attrs["gen_ai.operation.name"].(string); op == "execute_tool" {
			own.CallID, _ = sp.Attrs["gen_ai.tool.call.id"].(string)
			own.Tool, _ = sp.Attrs["gen_ai.tool.name"].(string)
			own.asked = rec.ResumedFrom != "" && decidedSpan(sp)
		}
		switch i.Kind {
		case obsdb.IssueToolFailed, obsdb.IssueDenied, obsdb.IssueRetried:
			text := sp.StatusMessage
			if seq, ok := attrInt64(sp.Attrs["weft.tool.seq"]); ok && text == "" {
				text = errorResult(recs.Events, own.CallID, seq)
			}
			own.Text = firstLine(text)
			if errorType, _ := sp.Attrs["error.type"].(string); i.Kind == obsdb.IssueToolFailed && unknownOutcome(errorType, text) {
				own.Kind = issueUnknown
			}
		}
		out = append(out, own)
	}
	return out
}

// errorResult is the error a call answered, by its event; "" for none.
// seq is where the call started: an earlier one may have the same id.
func errorResult(events []obsdb.PosEvent, call string, seq int64) string {
	for _, pe := range events {
		if h := headOf(pe); h.Type == "tool_finish" && h.CallID == call && h.Seq > seq && h.IsError {
			return h.Content
		}
	}
	return ""
}

// issuesOfRun are a run's issues, as many as runIssues counts: one whose
// span is not stored has only what the counters say. recs are what
// DB.IssueRecords has of the run.
func issuesOfRun(rec obsdb.RunRow, recs obsdb.StepRecords) []ownIssue {
	end := rec.LastSeen
	if rec.Finished != nil {
		end = *rec.Finished
	}
	bare := func(kind string) ownIssue {
		i := ownIssue{issue: issue{Kind: kind, RunID: &rec.ID, Agent: rec.Agent, At: end}, step: -1}
		if oneStep(rec) && kind != string(obsdb.IssueObserverFailed) {
			i.step = rec.FirstStep
		}
		return i
	}
	found := map[string][]ownIssue{}
	for _, i := range spanIssues(rec, recs) {
		kind := i.Kind
		if kind == issueUnknown {
			kind = string(obsdb.IssueToolFailed)
		}
		found[kind] = append(found[kind], i)
	}
	p := rec.Problems
	panicked := min(p.TapPanics, 1)
	var out []ownIssue
	for _, c := range []struct {
		kind obsdb.IssueKind
		n    int64
	}{{obsdb.IssueRetried, p.AttemptsRetried}, {obsdb.IssueFallback, p.Fallbacks}, {obsdb.IssueToolFailed, p.ToolErrors}, {obsdb.IssueDenied, p.Denied},
		{obsdb.IssueTruncated, p.Truncated}, {obsdb.IssueRepaired, p.Repaired}, {obsdb.IssueObserverFailed, panicked}} {
		rows := found[string(c.kind)]
		for int64(len(rows)) < c.n {
			rows = append(rows, bare(string(c.kind)))
		}
		out = append(out, rows[:c.n]...)
	}
	if runFailed(rec) {
		i := bare(issueRunFailed)
		i.step, i.Text = lastStep(rec), firstLine(rec.Err)
		out = append(out, i)
	}
	slices.SortStableFunc(out, func(a, b ownIssue) int { return a.At.Compare(b.At) })
	return out
}

// oneStep is whether the run is one step of a session of weft, which
// runs the step's calls after it: then all it has is that step's.
func oneStep(rec obsdb.RunRow) bool {
	return rec.StoppedBy == stoppedCallsReturned && rec.FirstStep >= 0
}

// lastStep is the last step the run began, by its own numbers, -1 for
// none: the one a failed run failed in.
func lastStep(rec obsdb.RunRow) int { return ownFirst(rec) + rec.Steps - 1 }

// serveSessionIssues answers GET /v1/sessions/{id}/issues: those of the
// whole session, or of ?turn=.
func (s *Server) serveSessionIssues(w http.ResponseWriter, r *http.Request, id string) {
	key := sessionOf(r, id)
	var turns []obsdb.Turn
	if turn := r.URL.Query().Get("turn"); turn != "" {
		det, err := s.db.Turn(r.Context(), key, turn)
		if err != nil {
			dbError(w, r, "turn", turn+" of session "+key.String(), err)
			return
		}
		turns = []obsdb.Turn{det.Turn}
	} else {
		if _, ok := s.sessionRow(w, r, key); !ok {
			return
		}
		page, err := s.db.Turns(r.Context(), obsdb.TurnQuery{Session: key, All: true})
		if err != nil && !errors.Is(err, obsdb.ErrNotFound) { // not found: marks and no turn (sessionRow)
			dbError(w, r, "session", id, err)
			return
		}
		turns = page.Turns
	}
	var of []issuesAt
	for i := range turns {
		of = append(of, issuesOfTurn(&turns[i])...)
	}
	s.serveIssues(w, r, of)
}

// serveRunIssues answers GET /v1/runs/{id}/issues: the run's own. A call
// that its session denied is an issue of its turn.
func (s *Server) serveRunIssues(w http.ResponseWriter, r *http.Request, id string) {
	det, err := s.db.Run(r.Context(), id)
	ctl := s.control(r)
	ctl.lookup([]string{id})
	lr, held := ctl.ledger[id]
	if errors.Is(err, obsdb.ErrNotFound) {
		lr, held = ctl.untracedRun(id)
	}
	if ctl.unavailable(w, r) {
		return
	}
	if err != nil && (!held || !errors.Is(err, obsdb.ErrNotFound)) {
		dbError(w, r, "run", id, err)
		return
	}
	rec := det.RunRow
	if err != nil { // the ledger's alone
		rec = obsdb.RunRow{ID: id, Agent: lr.Agent, FirstStep: -1, LastSeen: lr.UpdatedAt}
	}
	if held {
		heldRun(lr).Settle(&rec)
	}
	s.serveIssues(w, r, []issuesAt{{run: rec}})
}

// issuesAt is a run whose issues are listed, in turn, a row of which run
// then is (nil: the run stands alone); denied are the calls of it that
// its session denied. Of calls no stored run is known to have asked for,
// run is the zero row.
type issuesAt struct {
	turn   *obsdb.Turn
	run    obsdb.RunRow
	denied []obsdb.Approval
}

func (a issuesAt) count() int { return runIssues(a.run) + len(a.denied) }

func issuesOfTurn(t *obsdb.Turn) []issuesAt {
	denied := map[string][]obsdb.Approval{}
	for _, a := range t.Approvals {
		if a.State == obsdb.ApprovalDenied {
			denied[a.Run] = append(denied[a.Run], a)
		}
	}
	var out []issuesAt
	for _, r := range slices.Concat(t.Runs, t.Unseen) {
		if at := (issuesAt{t, r, denied[r.ID]}); at.count() > 0 {
			out = append(out, at)
		}
		delete(denied, r.ID)
	}
	var rest []obsdb.Approval
	for _, a := range t.Approvals {
		if _, ok := denied[a.Run]; ok && a.State == obsdb.ApprovalDenied {
			rest = append(rest, a)
		}
	}
	if len(rest) > 0 {
		out = append(out, issuesAt{turn: t, denied: rest})
	}
	return out
}

// rows are the run's issues; whole is its row, recs its records.
func (a issuesAt) rows(whole obsdb.RunRow, recs obsdb.StepRecords) []issue {
	rec := a.run
	rec.Err = cmp.Or(whole.Err, rec.Err)
	var out []issue
	for _, i := range issuesOfRun(rec, recs) {
		step := i.step
		if rec.ResumedFrom != "" {
			before := -1 // the step that asked, when the turn has it
			if a.turn != nil {
				before = max(rec.FirstStep, 0) - 1
			}
			switch {
			case i.asked:
				step = before
			case step >= 0:
				step += before + 1
			}
		}
		if step >= 0 {
			i.Step = &step
		}
		out = append(out, i.issue)
	}
	for _, d := range a.denied {
		i := issue{Kind: string(obsdb.IssueDenied), CallID: d.CallID, Tool: d.Tool, Agent: cmp.Or(rec.Agent, a.turn.Agent()), At: d.Closed}
		if d.Run != "" {
			i.RunID = &d.Run
		}
		if d.Step >= 0 {
			i.Step = &d.Step
		}
		for _, by := range d.Decisions {
			if text := firstLine(by.Reason); by.Applied && text != nil {
				i.Text = text
			}
		}
		out = append(out, i)
	}
	if a.turn != nil {
		for i := range out {
			out[i].TurnKey, out[i].Position = a.turn.Key, a.turn.Position
		}
	}
	slices.SortStableFunc(out, func(x, y issue) int { return x.At.Compare(y.At) })
	return out
}

// serveIssues answers with a page of the runs' issues, in their order:
// only the runs of the page are read.
func (s *Server) serveIssues(w http.ResponseWriter, r *http.Request, of []issuesAt) {
	limit, offset, ok := issuePage(w, r)
	if !ok {
		return
	}
	doc := issuesDoc{Issues: []issue{}}
	var page []issuesAt
	skip := 0 // the page's first run's rows before it
	for _, a := range of {
		n := a.count()
		if from := doc.Total; n > 0 && from < offset+limit && from+n > offset {
			if len(page) == 0 {
				skip = offset - from
			}
			page = append(page, a)
		}
		doc.Total += n
	}
	rows, err := s.issueRows(r.Context(), page)
	if err != nil {
		dbError(w, r, "issues of", r.PathValue("id"), err)
		return
	}
	if len(rows) > 0 {
		rows = rows[max(skip, 0):]
		doc.Issues = rows[:min(limit, len(rows))]
	}
	if next := offset + len(doc.Issues); len(doc.Issues) > 0 && next < doc.Total {
		doc.NextOffset = &next
	}
	writeJSON(w, r, http.StatusOK, doc)
}

func issuePage(w http.ResponseWriter, r *http.Request) (limit, offset int, ok bool) {
	limit = 100
	for name, dst := range map[string]*int{"limit": &limit, "offset": &offset} {
		if v := r.URL.Query().Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || name == "limit" && n == 0 {
				badRequest(w, r, name+" must be a positive integer")
				return 0, 0, false
			}
			*dst = n
		}
	}
	return min(limit, 500), offset, true
}

func (s *Server) issueRows(ctx context.Context, of []issuesAt) ([]issue, error) {
	var runs, failed []string
	for _, a := range of {
		if runIssues(a.run) > 0 {
			runs = append(runs, a.run.ID)
		}
		if runFailed(a.run) {
			failed = append(failed, a.run.ID)
		}
	}
	recs, err := s.db.IssueRecords(ctx, runs)
	if err != nil {
		return nil, err
	}
	whole, err := wholeRuns(ctx, s.db, failed)
	if err != nil {
		return nil, err
	}
	var out []issue
	for _, a := range of {
		out = append(out, a.rows(whole[a.run.ID], recs[a.run.ID])...)
	}
	return out, nil
}
