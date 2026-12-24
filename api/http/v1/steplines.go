package v1

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/weftbase/weft/core"
	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// The steps of a turn or of a run, one line each, a page at a time:
//
//	GET /v1/sessions/{id}/turns/{turn}/steps
//	GET /v1/runs/{id}/steps
//
// Either may have 10,000, so a page reads its own steps only
// (obsdb.StepRecords), and the messages of one run after it for the
// results of a session's calls.

type stepLines struct {
	SessionID string `json:"session_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	TurnKey   string `json:"turn_key,omitempty"`
	RunID     string `json:"run_id,omitempty"` // at the run's address only
	Total     int    `json:"total"`            // the stored steps that match
	// PrevFrom and NextFrom are the `from` of the pages beside this one.
	PrevFrom *int       `json:"prev_from"`
	NextFrom *int       `json:"next_from"`
	Steps    []stepLine `json:"steps"`
	// Spans, with include=spans, are the steps' and those of the runs
	// their calls started.
	Spans     []spanDTO `json:"spans,omitempty"`
	SpansMore bool      `json:"spans_more,omitempty"`
}

// stepUnknown and the call words beside a step's: unknown is said where
// the records do not tell, never guessed from a missing one.
const (
	stepUnknown = "unknown"
	callDenied  = "denied"
)

// stepLine is a step at a glance. Step is the turn's at the turn's
// address, the run's own at the run's.
type stepLine struct {
	Step  int    `json:"step"`
	RunID string `json:"run_id"`
	// Restarts are the other runs that tried the step, oldest first.
	Restarts  []string   `json:"restarts"`
	Status    string     `json:"status"`
	Error     *string    `json:"error,omitempty"`
	ErrorType string     `json:"error_type,omitempty"`
	Started   *time.Time `json:"started"`
	Finished  *time.Time `json:"finished"`
	LatencyMS *int64     `json:"latency_ms"` // null: not measured
	Model     stepModel  `json:"model"`
	Usage     core.Usage `json:"usage"`
	costFields
	Tries  int `json:"tries"`  // of the model call, at least 1
	Issues int `json:"issues"` // rows of the issues list
	// Text is the start of what the agent wrote, null when that is not
	// recorded; TextBytes is all of it.
	Text             *string     `json:"text"`
	TextBytes        int         `json:"text_bytes"`
	ManifestHash     string      `json:"manifest_hash,omitempty"`
	InstructionsHash string      `json:"instructions_hash,omitempty"`
	AgentVersion     *versionRef `json:"agent_version,omitempty"`
	Calls            []callLine  `json:"calls"`
}

// callLine is a call at a glance.
type callLine struct {
	CallID string `json:"call_id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Args is the start of the recorded arguments, null when they are not
	// recorded; ArgsBytes is all of them.
	Args      *string `json:"args"`
	ArgsBytes int     `json:"args_bytes"`
	// ResultLine is the result's first line that is not blank, null when
	// no result is recorded.
	ResultLine  *string    `json:"result_line"`
	ResultBytes *int64     `json:"result_bytes"`
	ErrorType   string     `json:"error_type,omitempty"`
	Started     *time.Time `json:"started"`
	Finished    *time.Time `json:"finished"`
	Child       *callChild `json:"child"`
	Waits       []heldCall `json:"waits"`
}

// callChild is what a call started: a run, or a subagent session.
type callChild struct {
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Agent     string `json:"agent,omitempty"`
}

const (
	stepTextMax = 4 << 10
	callArgsMax = 2 << 10
	// lineSpansMax cuts the spans of a page.
	lineSpansMax = 5000
	// resultReads is how many inputs a page reads for results the first
	// one lacks: a compaction in between may have dropped them.
	resultReads = 4
)

// linesOf is the steps to page: those of a turn, or of one run.
type linesOf struct {
	turn  *obsdb.TurnDetail // nil for a run of no turn
	runs  map[string]obsdb.RunRow
	alone *obsdb.RunDetail // the run at whose address the steps are
	steps []lineAt
}

// lineAt is one step: the run whose it is, the others that tried it, and
// its number as the run itself has it (own) and in the turn (-1: none).
type lineAt struct {
	run      string
	restarts []string
	own      int
	inTurn   int
}

// serveTurnSteps answers GET /v1/sessions/{id}/turns/{turn}/steps.
func (s *Server) serveTurnSteps(w http.ResponseWriter, r *http.Request) {
	key, turnKey := sessionOf(r, r.PathValue("id")), r.PathValue("turn")
	q, ok := linesQuery(w, r)
	if !ok {
		return
	}
	det, err := s.db.Turn(r.Context(), key, turnKey)
	if err != nil {
		dbError(w, r, "turn", turnKey+" of session "+key.String(), err)
		return
	}
	s.serveLines(w, r, q, ofTurn(&det), stepLines{SessionID: key.ID, Namespace: key.Namespace, TurnKey: det.Key})
}

// ofTurn are the steps of a turn, each as the run that answered it.
func ofTurn(det *obsdb.TurnDetail) linesOf {
	of := linesOf{turn: det, runs: turnRuns(det.Turn)}
	for _, st := range det.Steps {
		of.steps = append(of.steps, of.stepAt(st, st.Runs[len(st.Runs)-1]))
	}
	return of
}

// serveRunSteps answers GET /v1/runs/{id}/steps.
func (s *Server) serveRunSteps(w http.ResponseWriter, r *http.Request, id string) {
	q, ok := linesQuery(w, r)
	if !ok {
		return
	}
	det, turn, err := s.runInTurn(r.Context(), id)
	var of linesOf
	if err == nil {
		of, err = s.ofRun(r.Context(), det, turn)
	}
	if err != nil {
		dbError(w, r, "run", id, err)
		return
	}
	doc := stepLines{RunID: id, SessionID: det.SessionID, Namespace: det.Namespace}
	if turn != nil {
		doc.TurnKey = turn.Key
	}
	s.serveLines(w, r, q, of, doc)
}

// runInTurn is a run with the turn it is of, nil for none (turnOf).
func (s *Server) runInTurn(ctx context.Context, id string) (det obsdb.RunDetail, turn *obsdb.TurnDetail, err error) {
	if det, err = s.db.Run(ctx, id); err != nil {
		return det, nil, err
	}
	turn, err = s.turnOf(ctx, det.RunRow)
	return det, turn, err
}

// ofRun are the steps of one run, by its own numbers.
func (s *Server) ofRun(ctx context.Context, det obsdb.RunDetail, turn *obsdb.TurnDetail) (linesOf, error) {
	of := linesOf{turn: turn, alone: &det, runs: map[string]obsdb.RunRow{det.ID: det.RunRow}}
	if turn != nil {
		if rows := turnRuns(turn.Turn); rows[det.ID].ID != "" {
			of.runs = rows
			for _, st := range turn.Steps {
				if slices.Contains(st.Runs, det.ID) {
					of.steps = append(of.steps, of.stepAt(st, det.ID))
				}
			}
			return of, nil
		}
	}
	// A run no turn has as its own.
	first := ownFirst(det.RunRow)
	for i := range min(det.Steps, obsdb.MaxSteps) {
		of.steps = append(of.steps, lineAt{run: det.ID, restarts: []string{}, own: first + i, inTurn: -1})
	}
	return of, nil
}

// turnRuns are the turn's own runs by id, each with the one that resumed
// it.
func turnRuns(t obsdb.Turn) map[string]obsdb.RunRow {
	out := make(map[string]obsdb.RunRow, len(t.Runs))
	for _, r := range t.Runs {
		out[r.ID] = r
	}
	for _, r := range t.Runs {
		if from, ok := out[r.ResumedFrom]; ok {
			from.ResumedBy = r.ID
			out[from.ID] = from
		}
	}
	return out
}

func (of *linesOf) stepAt(st obsdb.TurnStep, run string) lineAt {
	others := slices.DeleteFunc(slices.Clone(st.Runs), func(id string) bool { return id == run })
	return lineAt{run: run, restarts: append([]string{}, others...), own: ownStep(of.runs[run], st.Index), inTurn: st.Index}
}

// shown is the number the step is listed under.
func (of *linesOf) shown(at lineAt) int {
	if of.alone != nil {
		return at.own
	}
	return at.inTurn
}

// kidStep is the number a started run has the step under.
func (of *linesOf) kidStep(at lineAt) int {
	if at.inTurn >= 0 {
		return at.inTurn
	}
	return at.own
}

type linesPage struct {
	from, limit int
	tail, spans bool
	tool        string // in lower case
}

func linesQuery(w http.ResponseWriter, r *http.Request) (q linesPage, ok bool) {
	v := r.URL.Query()
	q.limit = 100
	for name, dst := range map[string]*int{"from": &q.from, "limit": &q.limit} {
		if s := v.Get(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 || name == "limit" && n == 0 {
				badRequest(w, r, name+" must be a positive integer")
				return q, false
			}
			*dst = n
		}
	}
	q.limit = min(q.limit, 200)
	if s := v.Get("tail"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			badRequest(w, r, "tail must be true or false (1 or 0)")
			return q, false
		}
		q.tail = b
	}
	if q.tail && v.Has("from") {
		badRequest(w, r, "tail is the newest page: no from beside it")
		return q, false
	}
	switch v.Get("include") {
	case "":
	case "spans":
		q.spans = true
	default:
		badRequest(w, r, "include must be spans")
		return q, false
	}
	q.tool = strings.ToLower(v.Get("tool"))
	return q, true
}

// serveLines answers with a page of the steps.
func (s *Server) serveLines(w http.ResponseWriter, r *http.Request, q linesPage, of linesOf, doc stepLines) {
	b := &lineBuilder{s: s, ctx: r.Context(), of: of, ctl: s.control(r)}
	if err := b.page(q, &doc); err != nil {
		id := cmp.Or(doc.RunID, doc.TurnKey)
		dbError(w, r, "steps of", id, err)
		return
	}
	if b.ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// lineBuilder makes the lines of one page.
type lineBuilder struct {
	s   *Server
	ctx context.Context
	of  linesOf
	ctl *control

	recs      map[string]obsdb.StepRecords // of the page's steps
	resumed   map[string]obsdb.StepRecords // of the runs that went on from one of them (decidedIn)
	waits     []heldCall
	kids      []startedRun
	subagents map[stepCall]callChild
}

// stepCall is a call of a turn's step: a call id may repeat in the next.
type stepCall struct {
	step int
	call string
}

// startedRun is a run a call started, at any depth: call is the call's
// id under the run by, step the step it was made in: the turn's number
// where the page is of steps of a turn (inTurn), else that of by. -1 when
// the records do not say.
type startedRun struct {
	obsdb.RunRow
	by, call string
	step     int
}

func (b *lineBuilder) page(q linesPage, doc *stepLines) error {
	steps := b.of.steps
	if q.tool != "" {
		var err error
		if steps, err = b.calling(steps, q.tool); err != nil {
			return err
		}
	}
	doc.Total, doc.Steps = len(steps), []stepLine{}
	i := slices.IndexFunc(steps, func(at lineAt) bool { return b.of.shown(at) >= q.from })
	if i < 0 {
		i = len(steps)
	}
	if q.tail {
		i = max(len(steps)-q.limit, 0)
	}
	end := min(i+q.limit, len(steps))
	if i > 0 {
		from := b.of.shown(steps[max(i-q.limit, 0)])
		doc.PrevFrom = &from
	}
	if end < len(steps) {
		from := b.of.shown(steps[end])
		doc.NextFrom = &from
	}
	if steps = steps[i:end]; len(steps) == 0 {
		return nil
	}
	if err := b.read(steps); err != nil {
		return err
	}
	made := make([]*madeStep, len(steps))
	for i, at := range steps {
		made[i] = b.made(at)
	}
	if err := b.results(made); err != nil {
		return err
	}
	for _, m := range made {
		doc.Steps = append(doc.Steps, b.line(m))
	}
	if q.spans {
		return b.spans(steps, doc)
	}
	return nil
}

// calling keeps the steps that called a tool whose name has part in it.
// The names are in the messages; without them (content off) in the spans.
func (b *lineBuilder) calling(steps []lineAt, part string) ([]lineAt, error) {
	var ids []string
	for _, at := range steps {
		if len(ids) == 0 || ids[len(ids)-1] != at.run {
			ids = append(ids, at.run)
		}
	}
	type step struct {
		run string
		own int
	}
	called, named := map[step]bool{}, map[string]bool{}
	name := func(run string, own int, tool string) {
		named[run] = true
		if strings.Contains(strings.ToLower(tool), part) {
			called[step{run, own}] = true
		}
	}
	said, err := b.s.db.Transcripts(b.ctx, ids, nil)
	if err != nil {
		return nil, err
	}
	for run, batches := range said {
		for _, batch := range batches {
			for _, m := range messagesIn(batch) {
				for _, p := range m.Content {
					if c, ok := p.(core.ToolCallPart); ok {
						name(run, batch.Step, c.Name)
					}
				}
			}
		}
	}
	var unnamed []obsdb.RunSteps
	for _, id := range ids {
		if !named[id] && (len(said[id]) == 0 || b.of.runs[id].StoppedBy == stoppedCallsReturned) {
			unnamed = append(unnamed, obsdb.RunSteps{Run: id, From: 0, To: allSteps})
		}
	}
	recs, err := b.s.db.StepRecords(b.ctx, unnamed)
	if err != nil {
		return nil, err
	}
	for run, r := range recs {
		for _, sp := range r.Spans {
			if tool, _ := sp.Attrs["gen_ai.tool.name"].(string); tool != "" {
				name(run, spanStep(sp), tool)
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(steps), func(at lineAt) bool { return !called[step{at.run, at.own}] }), nil
}

func messagesIn(b obsdb.TranscriptBatch) (out []core.Message) {
	_ = json.Unmarshal(b.Messages, &out) // a body that does not parse says nothing
	return out
}

// read reads what the lines of the steps are made of.
func (b *lineBuilder) read(steps []lineAt) error {
	ranges := map[string]obsdb.RunSteps{}
	var ids []string
	for _, at := range steps {
		tried := append([]string{at.run}, at.restarts...)
		for _, id := range tried {
			own := at.own
			if at.inTurn >= 0 {
				own = ownStep(b.of.runs[id], at.inTurn)
			}
			s, ok := ranges[id]
			if !ok {
				ids, s = append(ids, id), obsdb.RunSteps{Run: id, From: own, To: own + 1}
			}
			s.From, s.To = min(s.From, own), max(s.To, own+1)
			ranges[id] = s
		}
	}
	list := make([]obsdb.RunSteps, len(ids))
	var resumes []obsdb.RunSteps
	for i, id := range ids {
		list[i] = ranges[id]
	}
	var failed []string // a turn's rows have no error text but at its ends
	for _, id := range ids {
		if r := b.of.runs[id]; runFailed(r) && r.Err == "" {
			failed = append(failed, id)
		}
	}
	var whole map[string]obsdb.RunRow
	var g errgroup.Group
	g.Go(func() (err error) { b.recs, err = b.s.db.StepRecords(b.ctx, list); return })
	g.Go(func() (err error) { whole, err = wholeRuns(b.ctx, b.s.db, failed); return })
	g.Go(b.readSubagents)
	err := g.Wait()
	if err != nil {
		return err
	}
	for id, r := range whole {
		rec := b.of.runs[id]
		rec.Err = r.Err
		b.of.runs[id] = rec
	}
	for _, at := range steps {
		if by := b.of.runs[at.run].ResumedBy; by != "" && b.lastOf(at) {
			resumes = append(resumes, decidedIn(by))
		}
	}
	if b.resumed, err = b.s.db.StepRecords(b.ctx, resumes); err != nil {
		return err
	}
	b.ctl.lookup(ids)
	for _, id := range ids {
		if lr, ok := b.ctl.ledger[id]; ok {
			rec := b.of.runs[id]
			heldRun(lr).Settle(&rec)
			b.of.runs[id] = rec
		}
	}
	if err = b.readWaits(); err != nil {
		return err
	}
	return b.readKids()
}

// inTurn is whether the steps are of a turn's own runs.
func (b *lineBuilder) inTurn() bool { return b.of.steps[0].inTurn >= 0 }

// lastOf is whether the step is the last its run has: the one it failed
// in, or stopped after.
func (b *lineBuilder) lastOf(at lineAt) bool {
	for _, st := range slices.Backward(b.of.steps) {
		if st.run == at.run {
			return st.own == at.own
		}
	}
	return false
}

// readWaits reads the calls a decision was asked for.
func (b *lineBuilder) readWaits() (err error) {
	if t := b.of.turn; t != nil && b.inTurn() {
		ends := make([]runRow, 0, 2)
		for _, rec := range t.Ends() {
			ends = append(ends, row(rec))
		}
		if t.LedgerRun != "" {
			b.ctl.lookup([]string{t.LedgerRun})
		}
		b.ctl.decorate(ends)
		b.waits, err = b.s.turnWaits(b.ctl, b.s.coster(b.ctx), t.Turn, ends)
		return err
	}
	b.waits, err = b.s.heldIn(b.ctl, b.of.alone.RunRow)
	return err
}

// readSubagents finds the subagent sessions the turn's calls started.
func (b *lineBuilder) readSubagents() error {
	b.subagents = map[stepCall]callChild{}
	er, ok := b.s.db.(obsdb.SessionEventReader)
	if t := b.of.turn; !ok || t == nil || len(t.Runs) == 0 {
		return nil
	}
	key := b.of.turn.Runs[0].Session()
	q := obsdb.SessionEventQuery{Session: key, TurnKeys: []string{b.of.turn.Key}, Kinds: []string{"subagent.call"}}
	_, err := eachEvent(b.ctx, er, q, turnMarksPages*obsdb.MaxSessionEventLimit, func(e obsdb.SessionEvent) {
		var h struct {
			CallID string `json:"call_id"`
			Child  string `json:"child_session"`
		}
		if json.Unmarshal(e.Body, &h) == nil && h.CallID != "" && h.Child != "" {
			step := -1 // the last that had asked for calls by then
			for _, r := range b.of.turn.Runs {
				if r.StoppedBy == stoppedCallsReturned && r.EndedBy(e.Time) {
					step = r.FirstStep
				}
			}
			b.subagents[stepCall{step, h.CallID}] = callChild{SessionID: h.Child, Namespace: key.Namespace}
		}
	})
	return err
}

// readKids finds the runs the calls started: a turn has them, a run of no
// turn is asked for its own.
func (b *lineBuilder) readKids() error {
	if t := b.of.turn; t != nil {
		for _, n := range t.Nested {
			k := started(n.RunRow)
			if b.inTurn() {
				k.step = n.Step
			}
			b.kids = append(b.kids, k)
		}
		return nil
	}
	run := b.of.alone
	for _, kid := range run.Children {
		b.kids = append(b.kids, started(kid))
	}
	page, err := b.s.db.Runs(b.ctx, obsdb.RunQuery{CallerRunID: run.ID, ParentRunID: "*", Oldest: true, Limit: callerLinkedCap})
	if err != nil {
		return err
	}
	for _, kid := range page.Runs {
		b.kids = append(b.kids, started(kid))
	}
	return nil
}

func started(r obsdb.RunRow) startedRun {
	k := startedRun{RunRow: r, by: cmp.Or(r.ParentRunID, r.CallerRunID), call: cmp.Or(r.ParentCallID, r.CallerCallID), step: -1}
	// <run>/<step>/<call> names the step; a call id may repeat.
	if rest, ok := strings.CutPrefix(r.ID, k.by+"/"); ok {
		n, _, _ := strings.Cut(rest, "/")
		if own, err := strconv.Atoi(n); err == nil {
			k.step = own
		}
	}
	return k
}

// childOf is what the call of the step started.
func (b *lineBuilder) childOf(at lineAt, c callLine) *callChild {
	if h, ok := b.subagents[stepCall{at.inTurn, c.CallID}]; ok && at.inTurn >= 0 {
		return &h
	}
	for _, k := range b.kids {
		if b.startedBy(k, at, c) {
			return &callChild{RunID: k.ID, Agent: k.Agent}
		}
	}
	return nil
}

// startedBy is whether the call of the step started the run.
func (b *lineBuilder) startedBy(k startedRun, at lineAt, c callLine) bool {
	rec := b.of.runs[at.run]
	switch {
	case k.call == "" || k.call != c.CallID:
		return false
	case strings.HasPrefix(k.ID, k.by+"/resume/"): // the run before asked for it, in its last step
		return k.by == rec.ResumedBy && b.lastOf(at)
	case k.by != at.run:
		return false
	case k.step >= 0:
		return k.step == b.of.kidStep(at)
	}
	return beganDuring(k.RunRow, rec, c.Started, c.Finished)
}

// beganDuring is whether a run that names the call of by that started it,
// and not the step, began while that call ran (from and to, nil where not
// known): a call id may repeat. The clock of another service may differ.
func beganDuring(kid, by obsdb.RunRow, from, to *time.Time) bool {
	return kid.Service != by.Service || (from == nil || !kid.Started.Before(*from)) && (to == nil || !kid.Started.After(*to))
}

// madeStep is a step put together from its records, before its line.
type madeStep struct {
	at    lineAt
	sr    *stepRun
	evs   stepEvents
	spans stepSpans
	calls *stepCalls
}

func (b *lineBuilder) made(at lineAt) *madeStep {
	rec := b.of.runs[at.run]
	sr := &stepRun{ctx: b.ctx, db: b.s.db, id: at.run, det: obsdb.RunDetail{RunRow: rec}}
	sr.hold(b.recs[at.run])
	m := &madeStep{at: at, sr: sr, evs: sr.readStepEvents(at.own), spans: sr.spansOf(at.own)}
	m.calls = sr.callsOf(at.own, m.evs, m.spans, m.evs.finishBody.Reason == core.StopMaxTokens)
	for _, h := range b.waits {
		asked := h.RunID == at.run && h.Step != nil && (*h.Step == at.inTurn || at.inTurn < 0 && *h.Step == at.own)
		if id := cmp.Or(h.SubagentCallID, h.CallID); asked && id != "" {
			m.calls.call(id, h.Tool).hold(h)
		}
	}
	if by := rec.ResumedBy; by != "" {
		if recs, ok := b.resumed[by]; ok && b.lastOf(at) {
			waited := map[string]*stepToolCall{}
			for id, c := range m.calls.of {
				if c.Result == nil {
					waited[id] = c
				}
			}
			takeDecided(recs, waited, m.spans.tools)
		}
	}
	return m
}

// results gives a session's calls their results, which the next step was
// sent: the input after the page's last step holds those of every step
// before it, but for what a compaction dropped.
func (b *lineBuilder) results(made []*madeStep) error {
	if b.of.turn == nil {
		return nil
	}
	next := map[int]string{} // the run whose input the step's results are in
	for _, r := range b.of.turn.Runs {
		if _, ok := next[r.FirstStep]; !ok && r.ResumedFrom == "" {
			next[r.FirstStep] = r.ID
		}
	}
	lacking := slices.DeleteFunc(slices.Clone(made), func(m *madeStep) bool { return !m.calls.handedBack || !m.lacks() })
	for reads := 0; len(lacking) > 0 && reads <= resultReads; reads++ {
		last := lacking[len(lacking)-1]
		run, ok := next[last.at.inTurn+1]
		if !ok {
			reads-- // nothing to read
			lacking = lacking[:len(lacking)-1]
			continue
		}
		said, err := b.s.db.Transcripts(b.ctx, []string{run}, []string{run})
		if err != nil {
			return err
		}
		takeResults(said[run], lacking)
		lacking = slices.DeleteFunc(lacking[:len(lacking)-1], func(m *madeStep) bool { return !m.lacks() })
	}
	return nil
}

// lacks is whether a call of the step has no result yet.
func (m *madeStep) lacks() bool {
	for _, c := range m.calls.of {
		if c.Result == nil {
			return true
		}
	}
	return false
}

// takeResults gives the steps' calls the results an input holds, the
// newest step first, each from what comes before the step after it: a
// call id may repeat.
func takeResults(batches []obsdb.TranscriptBatch, steps []*madeStep) {
	var said []core.Message
	for _, b := range batches {
		if b.Input {
			said = append(said, messagesIn(b)...)
		}
	}
	end := len(said)
	for _, m := range slices.Backward(steps) {
		// The message that made the step's calls.
		i := end - 1
		for ; i >= 0 && !m.asked(said[i]); i-- {
		}
		if i < 0 {
			continue // a compaction dropped it
		}
		for _, msg := range said[i+1 : end] {
			for _, p := range msg.Content {
				if r, ok := p.(core.ToolResultPart); ok {
					if c := m.calls.of[r.CallID]; c != nil && c.Result == nil {
						c.Result = resultOf(r.Content, r.IsError)
					}
				}
			}
		}
		end = i
	}
}

// asked is whether the message made the step's calls.
func (m *madeStep) asked(msg core.Message) bool {
	n := 0
	for _, p := range msg.Content {
		if c, ok := p.(core.ToolCallPart); ok {
			if of := m.calls.of[c.ID]; of == nil || of.Name != c.Name {
				return false
			}
			n++
		}
	}
	return n > 0 && n == len(m.calls.of)
}

// line is the step's line.
func (b *lineBuilder) line(m *madeStep) stepLine {
	rec, chat := m.sr.det.RunRow, m.spans.chat
	out := stepLine{Step: b.of.shown(m.at), RunID: m.at.run, Restarts: m.at.restarts, Tries: max(len(m.spans.attempts), 1),
		ManifestHash: rec.ManifestHash, InstructionsHash: rec.InstructionsHash, Calls: []callLine{}}
	if lr, ok := b.ctl.ledger[rec.ID]; ok {
		out.AgentVersion = b.ctl.versionRef(lr.Agent, lr.AgentVersion)
	}
	if s := m.evs.start; s != nil {
		out.Started = &s.Time
	} else if chat != nil {
		out.Started = &chat.Start
	}
	unreported := rec.Derived
	if f := m.evs.finish; f != nil {
		out.Finished, out.Usage = &f.Time, m.evs.finishBody.Usage
		if ms := m.evs.finishBody.LatencyMS; ms > 0 {
			out.LatencyMS = &ms
		}
	} else if chat != nil {
		out.Finished = &chat.End
		out.Usage, unreported = spanUsage(chat.Attrs)
	}
	if chat != nil {
		out.Model.Provider, _ = chat.Attrs["gen_ai.provider.name"].(string)
		out.Model.Requested, _ = chat.Attrs["gen_ai.request.model"].(string)
	}
	if out.Model.Requested == "" {
		out.Model.Provider, out.Model.Requested = rec.Provider, rec.Model
	}
	out.Model.answeredBy(m.spans, m.evs.finish)
	out.costFields = b.s.stepCost(out.Model, out.Usage, unreported, rec)
	for _, msg := range m.sr.messagesOf(m.at.own) {
		if msg.Role == core.RoleAssistant {
			text := msg.Text()
			out.Text, out.TextBytes = cutText(text, stepTextMax), len(text)
		}
	}
	open := b.goesOn(m)
	for _, id := range m.calls.order {
		out.Calls = append(out.Calls, b.call(m, id, open))
	}
	out.Status = b.status(m, out)
	if lr, lost := b.lost(m); lost && out.Status == stepUnknown {
		out.ErrorType, out.Error = sessions.ErrWorkerLost, firstLine(lr.Error)
	}
	if out.Status == stepError {
		if out.ErrorType = rec.ErrorType; chat != nil && chat.StatusCode == 2 {
			t, _ := chat.Attrs["error.type"].(string)
			if t != "" {
				out.ErrorType = t
			}
			// The model call a cancel cut off says only that it was: the
			// reason is the run's.
			lr := b.ctl.ledger[rec.ID]
			reason := lr.Status == sessions.StatusCancelled && lr.Error != "" && rec.ErrorType == obsdb.ErrorTypeCancelled && b.lastOf(m.at)
			if !reason || obsdb.RunErrorType(t) != obsdb.ErrorTypeCancelled {
				out.Error = firstLine(chat.StatusMessage)
			}
		}
		if out.Error == nil {
			out.Error = firstLine(rec.Err)
		}
	}
	out.Issues = b.issues(m.at)
	return out
}

// cutText is the first most bytes of s, whole characters.
func cutText(s string, most int) *string {
	if len(s) > most {
		for most > 0 && !utf8.RuneStart(s[most]) {
			most--
		}
		s = s[:most]
	}
	return &s
}

// goesOn is whether a call of the step may still run: the step is the
// newest one, and its turn, or its run, has not ended.
func (b *lineBuilder) goesOn(m *madeStep) bool {
	if t := b.of.turn; t != nil && m.at.inTurn >= 0 {
		if m.at.inTurn != t.Steps[len(t.Steps)-1].Index {
			return false
		}
		switch t.Status {
		case obsdb.TurnQueued, obsdb.TurnRunning, obsdb.TurnWaiting:
			return true
		}
		return false
	}
	if _, lost := b.lost(m); lost || !b.lastOf(m.at) {
		return false
	}
	// The run that goes on from it runs the calls that were approved.
	next, held := b.ctl.ledger[b.ctl.ledger[m.at.run].ResumedBy]
	return m.sr.det.Status == obsdb.StatusRunning || held && !sessions.Terminal(next.Status)
}

// lost is the ledger's word for the step's run when its worker was lost
// in or after the step, the last the run has.
func (b *lineBuilder) lost(m *madeStep) (sessions.Run, bool) {
	lr := b.ctl.ledger[m.at.run]
	return lr, lr.Lost() && b.lastOf(m.at)
}

func (b *lineBuilder) status(m *madeStep, line stepLine) string {
	rec, chat := m.sr.det.RunRow, m.spans.chat
	waits := slices.ContainsFunc(line.Calls, func(c callLine) bool { return c.Status == stepWaiting })
	last := b.lastOf(m.at)
	_, lost := b.lost(m)
	switch {
	case waits:
		return stepWaiting
	case m.evs.finish != nil:
		return stepOK
	case lost && rec.Finished == nil:
		return stepUnknown
	case chat != nil && chat.StatusCode == 2:
		return stepError
	case last && rec.Status == obsdb.StatusFailed:
		return stepError
	case last && (rec.Status == obsdb.StatusRunning || rec.Settling):
		return stepRunning
	case chat != nil:
		return stepOK
	}
	return stepUnknown
}

// issues is how many rows of the issues list are of the step.
func (b *lineBuilder) issues(at lineAt) int {
	n := 0
	for _, id := range append([]string{at.run}, at.restarts...) {
		rec, own := b.of.runs[id], at.own
		if at.inTurn >= 0 {
			own = ownStep(rec, at.inTurn)
		}
		recs := b.recs[id]
		if oneStep(rec) {
			p := rec.Problems
			p.TapPanics = 0
			n += p.Issues()
		} else {
			for _, i := range spanIssues(rec, recs) {
				if i.step == own && !i.asked && i.Kind != string(obsdb.IssueObserverFailed) {
					n++
				}
			}
		}
		if runFailed(rec) && own == lastStep(rec) {
			n++
		}
		if by := b.of.runs[id].ResumedBy; by != "" && at.inTurn >= 0 {
			if recs, ok := b.resumed[by]; ok && b.lastOf(lineAt{run: id, own: own}) {
				for _, i := range spanIssues(obsdb.RunRow{ID: by, ResumedFrom: id}, recs) {
					if i.asked {
						n++
					}
				}
			}
		}
	}
	if at.inTurn >= 0 {
		for _, a := range b.of.turn.Approvals {
			if a.State == obsdb.ApprovalDenied && a.Step == at.inTurn {
				n++
			}
		}
	}
	return n
}

// call is the line of a call of the step; open says that it may still
// run.
func (b *lineBuilder) call(m *madeStep, id string, open bool) callLine {
	c := m.calls.of[id]
	out := callLine{CallID: c.CallID, Name: c.Name, Started: c.started, Finished: c.finished, Waits: append([]heldCall{}, c.Approvals...)}
	off := m.calls.stripped[id]
	if args := string(c.Args); !off && args != "" && args != "null" {
		out.Args, out.ArgsBytes = cutText(args, callArgsMax), len(args)
	}
	sp, ran := m.spans.tools[id]
	if out.Name == "" {
		out.Name, _ = sp.Attrs["gen_ai.tool.name"].(string)
	}
	// The span of a call the run stopped to wait for is of the wait: the
	// tool has not run.
	if ran = ran && !obsdb.AttrTrue(sp.Attrs, "weft.tool.pending"); ran {
		out.Started, out.Finished = &sp.Start, &sp.End
		out.ErrorType, _ = sp.Attrs["error.type"].(string)
		if n, ok := attrInt64(sp.Attrs["weft.tool.result_bytes"]); ok {
			out.ResultBytes = &n
		}
	}
	if c.Result != nil && !off {
		out.ResultLine, out.ResultBytes = resultLine(c.Result), &c.Result.Bytes
	}
	out.Child = b.childOf(m.at, out)
	out.Status = callStatus(c, sp, ran, open)
	return out
}

func resultLine(r *stepToolResult) *string {
	if line := firstLine(r.Content); line != nil {
		return line
	}
	return new(string) // recorded, and blank
}

// callStatus is what became of a call; ran says that it has a span, sp,
// open that it may still run.
func callStatus(c *stepToolCall, sp obsdb.Span, ran, open bool) string {
	errorType, _ := sp.Attrs["error.type"].(string)
	state := ""
	for _, h := range c.Approvals {
		if state = h.State; state == string(obsdb.ApprovalWaiting) {
			return stepWaiting
		}
	}
	switch {
	case c.Pending && c.Result == nil && state == "":
		return stepWaiting
	case state == string(obsdb.ApprovalDenied), errorType == "DENIED", obsdb.AttrTrue(sp.Attrs, "weft.tool.denied"):
		return callDenied
	case c.Result != nil && c.Result.IsError && strings.HasPrefix(c.Result.Content, core.CodeOutcomeUnknown+":"):
		return stepUnknown
	case c.Result != nil && c.Result.IsError:
		return stepError
	case c.Result != nil:
		return stepOK
	case ran && !sp.End.IsZero() && unknownOutcome(errorType, sp.StatusMessage):
		return stepUnknown
	case ran && !sp.End.IsZero() && sp.StatusCode == 2:
		return stepError
	case ran && !sp.End.IsZero():
		return stepOK
	case open:
		return stepRunning
	}
	return stepUnknown
}

// spans adds the spans of the page's steps and of the runs their calls
// started, at any depth, in start order.
func (b *lineBuilder) spans(steps []lineAt, doc *stepLines) error {
	out := map[string][]obsdb.Span{}
	for id, recs := range b.recs {
		out[id] = recs.Spans
	}
	for id, recs := range b.resumed {
		out[id] = append(out[id], slices.DeleteFunc(slices.Clone(recs.Spans), func(sp obsdb.Span) bool { return !decidedSpan(sp) })...)
	}
	on := map[string]bool{} // the runs on the page or under it
	for _, at := range steps {
		on[at.run] = true
		if by := b.of.runs[at.run].ResumedBy; by != "" {
			on[by] = on[by] || len(b.resumed[by].Spans) > 0
		}
	}
	var below []string
	for _, k := range b.kids {
		if b.under(k, steps, doc.Steps) {
			below = append(below, k.ID)
		}
	}
	if tr, ok := b.s.db.(obsdb.TreeReader); ok && b.of.turn == nil { // a turn has them at any depth
		for level := below; len(level) > 0 && len(below) < lineSpansMax; {
			kids, err := tr.ChildRuns(b.ctx, level)
			if err != nil {
				return err
			}
			level = nil
			for _, rows := range kids {
				for _, k := range rows {
					level = append(level, k.ID)
				}
			}
			below = append(below, level...)
		}
	}
	if len(below) > lineSpansMax { // each has a span of its own
		below, doc.SpansMore = below[:lineSpansMax], true
	}
	ranges := make([]obsdb.RunSteps, len(below))
	for i, id := range below {
		ranges[i] = obsdb.RunSteps{Run: id, From: -1, To: allSteps}
	}
	recs, err := b.s.db.StepRecords(b.ctx, ranges)
	if err != nil {
		return err
	}
	for id, r := range recs {
		out[id] = r.Spans
	}
	var all []spanDTO
	seen := map[[2]string]bool{}
	for id, list := range out {
		for _, dto := range spans(list).Spans {
			if key := [2]string{dto.TraceID, dto.SpanID}; !seen[key] {
				seen[key], dto.RunID = true, id
				all = append(all, dto)
			}
		}
	}
	slices.SortFunc(all, func(x, y spanDTO) int {
		return cmp.Or(x.Start.Compare(y.Start), strings.Compare(x.SpanID, y.SpanID))
	})
	if len(all) > lineSpansMax {
		all, doc.SpansMore = all[:lineSpansMax], true
	}
	doc.Spans = all
	return nil
}

// under is whether the run was started by a call of one of the steps, at
// any depth; lines are the steps' own.
func (b *lineBuilder) under(k startedRun, steps []lineAt, lines []stepLine) bool {
	for i, at := range steps {
		if k.step >= 0 && k.step == b.of.kidStep(at) && (at.inTurn >= 0 || k.by == at.run) ||
			slices.ContainsFunc(lines[i].Calls, func(c callLine) bool { return b.startedBy(k, at, c) }) {
			return true
		}
	}
	return false
}
