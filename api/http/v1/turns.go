package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/sessions"
)

// A session is read turn by turn (obsdb.Turn): /turns, /conversation and
// /timeline are pages of one list, each with its own detail per turn.
// A turn is named by its key: its number can repeat (a session deleted
// and started again) and may be missing (a session that numbers none).

// sessionHead says which session a page of turns is of. The session's
// totals and cost are GET /v1/sessions/{id}'s: a page never sums what it
// does not show.
type sessionHead struct {
	SessionID string `json:"session_id"`
	Namespace string `json:"namespace,omitempty"`
	PublicID  string `json:"public_id,omitempty"`
	Agent     string `json:"agent"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status"`
}

// turnCursor is a page's place in the session: the offset of its first
// turn, how many turns there are, and the next page's offset.
type turnCursor struct {
	TotalTurns int  `json:"total_turns"`
	Offset     int  `json:"offset"`
	NextOffset *int `json:"next_offset"`
}

// turnRow is a turn wherever one is listed.
type turnRow struct {
	Key      string `json:"key"`
	Turn     int    `json:"turn"`     // 0: the session numbers none
	Position int    `json:"position"` // in the session, from 1
	// Status is one of obsdb.TurnStatus.
	Status string `json:"status"`
	Agent  string `json:"agent,omitempty"`
	// RunCount counts the turn's own runs, attempts of a step that was
	// started again included: 0, and no first and last, for a dropped
	// message and for a turn nothing is stored of yet.
	RunCount   int     `json:"run_count"`
	FirstRunID *string `json:"first_run_id"`
	LastRunID  *string `json:"last_run_id"`
	Steps      int     `json:"steps"`
	Issues     int     `json:"issues"` // rows of the issues list
	// Started is when the turn began (a dropped message's: when it was
	// dropped); Finished is null until it is over, and for a turn that
	// never ran.
	Started  time.Time   `json:"started"`
	Finished *time.Time  `json:"finished"`
	LastSeen time.Time   `json:"last_seen"`
	Waiting  *waitingDoc `json:"waiting,omitempty"`
	// Waits are the turn's calls a decision was asked for, decided or
	// not, in the order they were asked about, and after them the open
	// ones of the helper sessions its calls started.
	Waits         []heldCall `json:"waits"`
	PromptPreview string     `json:"prompt_preview,omitempty"`
	// Model is the last run's, absent for a turn that never ran.
	Model core.ModelInfo `json:"model,omitzero"`
	// StoppedBy, ErrorType, CancelCause and Err are the last run's.
	StoppedBy   string `json:"stopped_by,omitempty"`
	ErrorType   string `json:"error_type,omitempty"`
	CancelCause string `json:"cancel_cause,omitempty"`
	Err         string `json:"err,omitempty"`
	turnMarks
	problemFields
	// DurationMS is the turn's own time, start to end without WaitedMS:
	// how long it waited for a person. Null until it is over.
	DurationMS *int64     `json:"duration_ms"`
	WaitedMS   int64      `json:"waited_ms"`
	Usage      core.Usage `json:"usage"`
	// The turn's own runs and their Subagent children, priced: what
	// usage is the tokens of.
	costFields
	apartFields
	AgentVersion *versionRef `json:"agent_version,omitempty"`
}

// apartFields is what a turn's or a session's calls started and usage
// leaves out, each priced as cost_usd is: the helper sessions' runs
// (their own rows have the same calls) and the runs of a Generate inside
// a handler, each with its Subagent children. Absent when none ran.
type apartFields struct {
	DelegatedUsage *core.Usage `json:"delegated_usage,omitempty"`
	DelegatedCost  *costFields `json:"delegated_cost,omitempty"`
	GeneratedUsage *core.Usage `json:"generated_usage,omitempty"`
	GeneratedCost  *costFields `json:"generated_cost,omitempty"`
}

func (s *Server) apart(delegated, generated obsdb.Bill) apartFields {
	usage := func(b obsdb.Bill) *core.Usage {
		if len(b) == 0 {
			return nil
		}
		u := b.Usage()
		return &u
	}
	return apartFields{DelegatedUsage: usage(delegated), DelegatedCost: s.billFields(delegated),
		GeneratedUsage: usage(generated), GeneratedCost: s.billFields(generated)}
}

// waitingDoc is the calls that wait for a person: how many, since when
// the oldest does, when the first expires (absent when none does).
type waitingDoc struct {
	Count   int       `json:"count"`
	Oldest  time.Time `json:"oldest"`
	Expires time.Time `json:"expires,omitzero"`
}

func waitingOf(w *obsdb.Waiting) *waitingDoc {
	if w == nil {
		return nil
	}
	return &waitingDoc{Count: w.Count, Oldest: w.Oldest, Expires: w.Expires}
}

// turnMarks is what the session's records say of a turn: the session
// compactions made in it, the sessions its calls started, and what ended
// it.
type turnMarks struct {
	Compactions int      `json:"session_compactions,omitempty"`
	Delegated   int      `json:"delegated_sessions,omitempty"`
	EndedBy     *endedBy `json:"ended_by,omitempty"`
}

// endedBy is the later turn whose message ended this one, and the busy
// policy that did it: interrupt, or rollback (the session went on from
// before this turn).
type endedBy struct {
	Key    string `json:"key"`
	Turn   int    `json:"turn"`
	Policy string `json:"policy"`
}

// mark counts one session event.
func (m *turnMarks) mark(ev obsdb.SessionEvent) {
	switch obsdb.SessionEventKind(ev) {
	case obsdb.RecordCompaction:
		m.Compactions++
	case "helper.call":
		m.Delegated++
	case "interrupt":
		var f struct {
			Policy string `json:"policy"`
			Target string `json:"target"`
			ByRun  string `json:"by_run"`
			ByTurn int    `json:"by_turn"`
		}
		if m.EndedBy != nil || json.Unmarshal(ev.Body, &f) != nil || f.Target != "run" && f.Target != "boundary" {
			return
		}
		m.EndedBy = &endedBy{Key: obsdb.TurnTrace(ev.Session, f.ByRun), Turn: f.ByTurn, Policy: f.Policy}
	}
}

// turnMarkKinds are the session events turnMarks is read from.
var turnMarkKinds = []string{obsdb.RecordCompaction, "helper.call", "interrupt"}

// turnPage is one page of a session's turns with what every view of it
// needs.
type turnPage struct {
	head   sessionHead
	cursor turnCursor
	row    obsdb.SessionRow
	turns  []obsdb.Turn
	rows   []turnRow
	ends   [][]runRow // each turn's first and last run (obsdb.Turn.Ends), decorated
	marked bool       // the page's marks were all read
	ctl    *control
	cost   *coster
}

// keys are the page's turns.
func (p *turnPage) keys() []string {
	out := make([]string, len(p.turns))
	for i, t := range p.turns {
		out[i] = t.Key
	}
	return out
}

// pageParams reads limit and one of offset, tail (the newest page) and
// at (the page that holds the turn of that key).
func pageParams(w http.ResponseWriter, r *http.Request, def, most int) (q obsdb.TurnQuery, ok bool) {
	v := r.URL.Query()
	q.Limit = def
	for name, dst := range map[string]*int{"limit": &q.Limit, "offset": &q.Offset} {
		if s := v.Get(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 {
				badRequest(w, r, name+" must be a non-negative integer")
				return q, false
			}
			*dst = n
		}
	}
	if q.Limit == 0 {
		q.Limit = def
	}
	q.Limit = min(q.Limit, most)
	if s := v.Get("tail"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			badRequest(w, r, "tail must be true or false (1 or 0)")
			return q, false
		}
		q.Newest = b
	}
	if q.At = v.Get("at"); q.At != "" && (q.Newest || v.Has("offset")) {
		badRequest(w, r, "at says which page: no offset and no tail beside it")
		return q, false
	}
	return q, true
}

// readTurns reads the page of a session's turns the request asks for.
// It answers the request itself (false) when it cannot.
func (s *Server) readTurns(w http.ResponseWriter, r *http.Request, id string, def, most int) (*turnPage, bool) {
	q, ok := pageParams(w, r, def, most)
	if !ok {
		return nil, false
	}
	q.Session = sessionOf(r, id)
	p := &turnPage{ctl: s.control(r), cost: s.coster(r.Context())}
	page, err := s.db.Turns(r.Context(), q)
	if errors.Is(err, obsdb.ErrNotFound) { // marks and no turn, or no such turn or session
		if page.Session, ok = s.sessionRow(w, r, q.Session); !ok {
			return nil, false
		}
		if q.At == "" {
			err = nil
		}
	}
	if err != nil {
		dbError(w, r, "session", id, err)
		return nil, false
	}
	p.row, p.turns = page.Session, page.Turns
	p.cursor = turnCursor{TotalTurns: page.Total, Offset: page.Offset}
	if next := page.Offset + len(page.Turns); len(page.Turns) > 0 && next < page.Total {
		p.cursor.NextOffset = &next
	}
	p.head = sessionHead{SessionID: id, Namespace: p.row.Namespace, PublicID: p.row.PublicID, Agent: p.row.Agent,
		Title: p.row.Title, Status: string(p.row.Status)}
	if err := s.turnRows(p); err != nil {
		dbError(w, r, "session", id, err)
		return nil, false
	}
	return p, true
}

// originOf is the stored session a session was forked from: "" for one no
// fork made, and when the origin is not stored.
func (s *Server) originOf(ctx context.Context, row obsdb.SessionRow) (string, error) {
	i := strings.LastIndexByte(row.ForkedFrom, '#') // <origin>#<seq>
	if i < 0 {
		return "", nil
	}
	_, err := s.db.Session(ctx, obsdb.SessionKey{Namespace: row.Namespace, ID: row.ForkedFrom[:i]})
	if errors.Is(err, obsdb.ErrNotFound) {
		return "", nil
	}
	return row.ForkedFrom[:i], err
}

// sessionRow is a session's row. A session no turn of which is stored
// still answers when its state log has records (each held at Close, under
// no turn); else 404.
func (s *Server) sessionRow(w http.ResponseWriter, r *http.Request, key obsdb.SessionKey) (obsdb.SessionRow, bool) {
	row, err := s.db.Session(r.Context(), key)
	if errors.Is(err, obsdb.ErrNotFound) {
		if er, ok := s.db.(obsdb.SessionEventReader); ok {
			page, perr := er.SessionEvents(r.Context(), obsdb.SessionEventQuery{Session: key, Limit: 1})
			if perr != nil {
				err = perr
			} else if page.Total > 0 {
				return obsdb.SessionRow{Namespace: key.Namespace, ID: key.ID}, true
			}
		}
	}
	if err != nil {
		dbError(w, r, "session", key.ID, err)
		return obsdb.SessionRow{}, false
	}
	return row, true
}

// turnRows fills the page's rows from its turns.
func (s *Server) turnRows(p *turnPage) error {
	var own []obsdb.RunRow
	var held []string
	for _, t := range p.turns {
		own = append(own, t.Ends()...)
		if t.LedgerRun != "" {
			held = append(held, t.LedgerRun)
		}
	}
	p.ctl.lookup(held)
	p.cost.primeTrees(own)
	flat := make([]runRow, len(own))
	for i, rec := range own {
		flat[i] = p.cost.row(rec)
	}
	p.ctl.decorate(flat)
	p.rows, p.ends = make([]turnRow, len(p.turns)), make([][]runRow, len(p.turns))
	var heads []runRow
	for i, t := range p.turns {
		n := len(t.Ends())
		p.ends[i], flat = flat[:n:n], flat[n:]
		if n > 0 {
			heads = append(heads, p.ends[i][0])
		}
	}
	p.ctl.chainsOf(p.cost, heads)
	for i, t := range p.turns {
		p.rows[i] = turnRowOf(p.ctl, t, p.ends[i])
		p.rows[i].costFields = s.billCost(t.Bill).fields()
		p.rows[i].apartFields = s.apart(t.DelegatedBill, t.GeneratedBill)
		var err error
		if p.rows[i].Waits, err = s.turnWaits(p.ctl, p.cost, t, p.ends[i]); err != nil {
			return err
		}
	}
	p.marked = true
	if er, ok := s.db.(obsdb.SessionEventReader); ok && len(p.turns) > 0 {
		at := make(map[string]int, len(p.turns))
		for i, t := range p.turns {
			at[t.Key] = i
		}
		q := obsdb.SessionEventQuery{Session: p.row.Key(), TurnKeys: p.keys(), Kinds: turnMarkKinds}
		_, err := eachEvent(p.cost.ctx, er, q, turnMarksPages*obsdb.MaxSessionEventLimit, func(e obsdb.SessionEvent) {
			p.rows[at[e.TurnKey]].mark(e)
		})
		if err != nil {
			slog.DebugContext(p.cost.ctx, "weftbase: a page's turn marks could not be read", "session", p.row.Key().String(), "err", err)
			p.marked = false
		}
	}
	return nil
}

// eachEvent reads the events q selects, page after page, up to most of
// them, and says how many there are.
func eachEvent(ctx context.Context, er obsdb.SessionEventReader, q obsdb.SessionEventQuery, most int, each func(obsdb.SessionEvent)) (total int, err error) {
	for read := 0; ; {
		q.Offset, q.Limit = read, min(obsdb.MaxSessionEventLimit, most-read)
		page, err := er.SessionEvents(ctx, q)
		if err != nil {
			return total, err
		}
		for _, e := range page.Events {
			each(e)
		}
		total = page.Total
		if read += len(page.Events); len(page.Events) == 0 || read >= total || read >= most {
			return total, nil
		}
	}
}

// turnRowOf is a turn's row; runs are its first and last (turnPage.ends).
func turnRowOf(ctl *control, t obsdb.Turn, runs []runRow) turnRow {
	row := turnRow{Key: t.Key, Turn: t.Number, Position: t.Position, Status: string(t.Status), RunCount: len(t.Runs), Steps: t.Steps, Issues: turnIssues(t),
		Started: t.Started, LastSeen: t.LastSeen, Waiting: waitingOf(t.Waiting), Usage: t.Usage, WaitedMS: t.Waited.Milliseconds()}
	if t.Took != nil {
		ms := t.Took.Milliseconds()
		row.DurationMS = &ms
	}
	lr, held := ctl.ledger[t.LedgerRun]
	if len(runs) == 0 {
		if held {
			r := ctl.ledgerRow(lr)
			row.Agent, row.AgentVersion, row.PromptPreview = r.Agent, r.AgentVersion, ctl.ledgerRow(ctl.ledger[lr.ChainID]).PromptPreview
			row.CancelCause, row.ErrorType, row.Err, row.Finished = r.CancelCause, r.ErrorType, r.Err, r.Finished
		}
		return row
	}
	var sum obsdb.Problems
	for _, r := range t.Runs {
		p := r.Problems
		sum.AttemptsRetried += p.AttemptsRetried
		sum.Fallbacks += p.Fallbacks
		sum.ToolErrors += p.ToolErrors
		sum.Denied += p.Denied
		sum.Truncated += p.Truncated
		sum.Repaired += p.Repaired
		sum.TapPanics += p.TapPanics
	}
	for _, a := range t.Approvals { // a session's denied call has no span
		if a.State == obsdb.ApprovalDenied {
			sum.Denied++
		}
	}
	row.problemFields = problemsOf(sum)
	first, last := runs[0], runs[len(runs)-1]
	row.FirstRunID, row.LastRunID = &first.ID, &last.ID
	row.Agent, row.PromptPreview, row.AgentVersion = first.Agent, first.PromptPreview, first.AgentVersion
	row.Model = last.Model
	row.StoppedBy, row.ErrorType, row.CancelCause, row.Err = last.StoppedBy, last.ErrorType, last.CancelCause, last.Err
	row.Finished = last.Finished
	switch {
	case held && !sessions.Terminal(lr.Status):
		row.Finished, row.DurationMS = nil, nil
	case held && (lr.ID != last.ID || last.endedParked != nil): // no trace of its end
		r := ctl.ledgerRow(lr)
		row.CancelCause, row.ErrorType, row.Err, row.Finished = r.CancelCause, r.ErrorType, r.Err, r.Finished
	case row.Status == string(obsdb.TurnRunning) || row.Status == string(obsdb.TurnWaiting):
		row.Finished = nil
	}
	if held && row.Finished != nil && (row.DurationMS == nil || last.endedParked != nil) {
		// The trace does not say when it ended; a run that ended parked
		// waited until then.
		if from := last.parkedAt; last.endedParked != nil && row.Finished.After(*from) {
			row.WaitedMS += row.Finished.Sub(*from).Milliseconds()
		}
		ms := max(row.Finished.Sub(row.Started).Milliseconds()-row.WaitedMS, 0)
		row.DurationMS = &ms
	}
	return row
}

// turnsDoc is GET /v1/sessions/{id}/turns.
type turnsDoc struct {
	sessionHead
	turnCursor
	Turns []turnRow `json:"turns"`
	// MarksUnknown: the session's records could not be read, so the
	// turns lack session_compactions, delegated_sessions and ended_by.
	MarksUnknown bool `json:"marks_unknown,omitempty"`
}

// serveSessionTurns answers GET /v1/sessions/{id}/turns: the session's
// turns in the order they began, a page at a time.
func (s *Server) serveSessionTurns(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := s.readTurns(w, r, id, 50, 500)
	if !ok || p.ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, turnsDoc{sessionHead: p.head, turnCursor: p.cursor, Turns: p.rows, MarksUnknown: !p.marked})
}

// turnDoc is GET /v1/sessions/{id}/turns/{turn}: the turn and the runs
// its tools started. Its steps are GET …/turns/{turn}/steps.
type turnDoc struct {
	SessionID string  `json:"session_id"`
	Namespace string  `json:"namespace,omitempty"`
	Turn      turnRow `json:"turn"`
	// Nested are the runs the turn's tools started, at any depth, by
	// start: Subagent children and Generates inside a handler. Each
	// names the step it ran under (parent_step), when the store can say.
	Nested      []runRow        `json:"nested"`
	NestedMore  bool            `json:"nested_more,omitempty"`
	Compactions []runCompaction `json:"compactions"`
}

// nestedCap bounds a turn document's nested runs.
const nestedCap = 200

// serveSessionTurn answers GET /v1/sessions/{id}/turns/{turn}.
func (s *Server) serveSessionTurn(w http.ResponseWriter, r *http.Request) {
	key, turnKey := sessionOf(r, r.PathValue("id")), r.PathValue("turn")
	det, err := s.db.Turn(r.Context(), key, turnKey)
	if err != nil {
		dbError(w, r, "turn", turnKey+" of session "+key.String(), err)
		return
	}
	p := &turnPage{ctl: s.control(r), cost: s.coster(r.Context()), row: obsdb.SessionRow{Namespace: key.Namespace, ID: key.ID},
		turns: []obsdb.Turn{det.Turn}}
	if err := s.turnRows(p); err != nil {
		dbError(w, r, "turn", turnKey+" of session "+key.String(), err)
		return
	}
	doc := turnDoc{SessionID: key.ID, Namespace: key.Namespace, Turn: p.rows[0],
		Nested: []runRow{}, Compactions: runCompactions(det.Compactions)}
	nested := det.Nested
	if len(nested) > nestedCap {
		nested, doc.NestedMore = nested[:nestedCap], true
	}
	recs := make([]obsdb.RunRow, len(nested))
	for i, n := range nested {
		recs[i] = n.RunRow
	}
	p.cost.primeTrees(recs)
	for i, n := range nested {
		row := p.cost.row(recs[i])
		if n.Step >= 0 {
			row.ParentStep = &n.Step
		}
		doc.Nested = append(doc.Nested, row)
	}
	p.ctl.decorate(doc.Nested)
	if p.ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// triedSteps takes out of the turn's steps those a run that did not
// succeed never began (a step limit, a cancel between steps): the store
// lists the index after the run's last answer, and only the run's own
// records say whether anything was tried there.
func (s *Server) triedSteps(ctx context.Context, det *obsdb.TurnDetail) error {
	var after []obsdb.RunSteps
	never := map[string]int{}
	for _, r := range det.Runs {
		if r.Status != obsdb.StatusSucceeded {
			n := max(r.FirstStep, 0) + r.Steps
			after = append(after, obsdb.RunSteps{Run: r.ID, From: ownStep(r, n), To: ownStep(r, n) + 1})
			never[r.ID] = n
		}
	}
	recs, err := s.db.StepRecords(ctx, after)
	if err != nil {
		return err
	}
	for _, a := range after {
		if triedStep(recs[a.Run], a.From) {
			delete(never, a.Run)
		}
	}
	steps := det.Steps[:0]
	for _, st := range det.Steps {
		st.Runs = slices.DeleteFunc(st.Runs, func(id string) bool { n, ok := never[id]; return ok && n == st.Index })
		if len(st.Runs) > 0 {
			steps = append(steps, st)
		}
	}
	det.Steps = steps
	return nil
}

// serveTurnStep answers GET /v1/sessions/{id}/turns/{turn}/steps/{n}:
// step n of the turn, whichever run holds it. ?attempt= is one of the
// runs that tried it, from 1; the last, the step's own, by default.
func (s *Server) serveTurnStep(w http.ResponseWriter, r *http.Request) {
	key, turnKey := sessionOf(r, r.PathValue("id")), r.PathValue("turn")
	n, ok := stepOrdinal(w, r, r.PathValue("n"))
	if !ok {
		return
	}
	det, err := s.db.Turn(r.Context(), key, turnKey)
	if err == nil {
		err = s.triedSteps(r.Context(), &det)
	}
	if err != nil {
		dbError(w, r, "turn", turnKey+" of session "+key.String(), err)
		return
	}
	where := "step " + strconv.Itoa(n) + " of turn " + turnKey
	i := slices.IndexFunc(det.Steps, func(st obsdb.TurnStep) bool { return st.Index == n })
	if i < 0 {
		notFound(w, r, "no "+where+" is stored")
		return
	}
	attempts := det.Steps[i].Runs
	k := len(attempts)
	if v := r.URL.Query().Get("attempt"); v != "" {
		if k, err = strconv.Atoi(v); err != nil || k < 1 {
			badRequest(w, r, "attempt must be a positive integer")
			return
		}
		if k > len(attempts) {
			notFound(w, r, where+" was tried "+strconv.Itoa(len(attempts))+" times")
			return
		}
	}
	id := attempts[k-1]
	own := n
	for _, rec := range det.Runs {
		if rec.ID == id {
			own = ownStep(rec, n)
		}
	}
	sr, err := s.loadStepRun(r.Context(), id, own-1, own+1)
	if err != nil {
		writeStepError(w, r, id, n, err)
		return
	}
	sr.turn = &det
	s.writeStep(w, r, sr, own)
}

// ownStep is step n of the turn as its run numbers it, rec a row of the
// turn.
func ownStep(rec obsdb.RunRow, n int) int { return n - max(rec.FirstStep, 0) + ownFirst(rec) }

// ownFirst is the index a run gives its first step: a weft session's run
// counts on from the one before it, any other from 0. A resume of a turn
// has its place there in FirstStep.
func ownFirst(rec obsdb.RunRow) int {
	if rec.SessionID == "" || rec.ResumedFrom != "" {
		return 0
	}
	return max(rec.FirstStep, 0)
}

// triedStep is whether anything was recorded of a run's step n.
func triedStep(recs obsdb.StepRecords, n int) bool {
	if slices.ContainsFunc(recs.Spans, func(sp obsdb.Span) bool { return spanStep(sp) == n }) ||
		slices.ContainsFunc(recs.Messages, func(b obsdb.TranscriptBatch) bool { return b.Step == n }) {
		return true
	}
	return slices.ContainsFunc(recs.Events, func(pe obsdb.PosEvent) bool {
		h := headOf(pe)
		return h.Type == "step_start" && h.Index == n
	})
}

// turnOf is the turn a stored run is of, nested runs included; nil when
// the run is of no session, or its turn is not stored.
func (s *Server) turnOf(ctx context.Context, rec obsdb.RunRow) (*obsdb.TurnDetail, error) {
	if rec.SessionID == "" {
		return nil, nil
	}
	// The turn's key is that of the run that started it: up from a
	// nested run to the run whose tool started it, back from a resume.
	start := rec
	for range maxLinks {
		up := start.ResumedFrom
		if link := start.ParentRunID + start.CallerRunID; link != "" {
			up = start.ParentRunID
			if up == "" {
				up = start.CallerRunID
			}
		}
		if up == "" {
			break
		}
		prev, err := s.db.Run(ctx, up)
		if errors.Is(err, obsdb.ErrNotFound) || err == nil && prev.Session() != rec.Session() {
			break
		}
		if err != nil {
			return nil, err
		}
		start = prev.RunRow
	}
	for _, key := range []string{start.TurnKey(), start.ID} {
		det, err := s.db.Turn(ctx, rec.Session(), key)
		if errors.Is(err, obsdb.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(det.Runs, func(r obsdb.RunRow) bool { return r.ID == rec.ID }) ||
			slices.ContainsFunc(det.Nested, func(n obsdb.NestedRun) bool { return n.ID == rec.ID }) {
			return &det, nil
		}
	}
	return nil, nil
}

// endsTurn says the run is the last of its turn's own: the one that
// carries what the session's records say of the turn, so that no reader
// of the turn's runs meets it twice.
func endsTurn(det *obsdb.TurnDetail, run string) bool {
	return det != nil && len(det.Runs) > 0 && det.Runs[len(det.Runs)-1].ID == run
}

// runCompactionsOf are the compactions a run's document carries: its
// own views, and the session's markers when it ends its turn.
func (s *Server) runCompactionsOf(ctx context.Context, run string, last bool) ([]obsdb.Compaction, error) {
	cs, err := s.db.Compactions(ctx, run)
	if last {
		return cs, err
	}
	return slices.DeleteFunc(cs, func(c obsdb.Compaction) bool { return c.Scope == obsdb.CompactionSession }), err
}

// placeInTurn sets where a run stands in its turn: first_step for one of
// the turn's own runs, parent_step for a nested one; det is nil when the
// turn is not stored. A run of no session has the step its id names, the
// core's name for a Subagent child: <parent>/<step>/<call>.
func placeInTurn(row *runRow, det *obsdb.TurnDetail) {
	if det != nil {
		for _, r := range det.Runs {
			if r.ID == row.ID {
				row.TurnKey = det.Key
				if n := r.FirstStep; n >= 0 {
					row.FirstStep = &n
				}
				return
			}
		}
		for _, r := range det.Nested {
			if r.ID == row.ID {
				row.TurnKey = det.Key
				if n := r.Step; n >= 0 {
					row.ParentStep = &n
				}
				return
			}
		}
	}
	if rest, ok := strings.CutPrefix(row.ID, row.ParentRunID+"/"); ok && row.ParentRunID != "" {
		at, _, _ := strings.Cut(rest, "/")
		if n, err := strconv.Atoi(at); err == nil {
			row.ParentStep = &n
		}
	}
}

// skippedTurns are the numbers missing between the turns of a page, in
// ranges; before is the turn ahead of the page, nil at the start. A
// number that goes back starts the count again: nothing is said of it.
// Those ahead of a fork's first turn are origin's, the stored session it
// was forked from; "" for any other session.
func skippedTurns(before *obsdb.Turn, turns []obsdb.Turn, origin string) []skippedTurn {
	out := []skippedTurn{}
	last := 0
	if before != nil {
		last = before.Number
	}
	for _, t := range turns {
		if t.Number > last+1 && (last > 0 || before == nil) {
			s := skippedTurn{Turn: last + 1, To: t.Number - 1, Reason: "not_recorded", Note: "this server holds no record of these turns"}
			if last == 0 && origin != "" {
				s.Reason, s.SessionID, s.Note = "forked", origin, "these turns are the session's this one was forked from"
			}
			out = append(out, s)
		}
		if t.Number > 0 {
			last = t.Number
		}
	}
	return out
}
