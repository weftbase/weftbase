package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// The session timeline:
// GET /v1/sessions/{id}/timeline — a page of the session's turns beside
// their marks (thread's state-log records and compaction markers, in
// record-time order, each placed on a lane) — and GET
// /v1/sessions/{id}/entries, every mark of the session as a paged list.
// The marks are read from the session_events index
// (obsdb.SessionEventReader): an
// index of the session file, never evidence (weft's ADR 0021 §5).
//
// Content: a mark's content object (who decided, a reason, a steer's
// text, a summary) rides only when the record carried it (content on).

// timelineMarkCap bounds the marks one timeline response reads; past it
// a truncated hole (cause response_cap) points at /entries. A var so a
// test can lower it.
var timelineMarkCap = 2000

// The lanes a mark sits on, in the order a timeline lists them
// (the filters): approvals, grants, compaction, steer / queue,
// branch / fork, delegation; a kind this build does not know lands on other,
// listed only when one does.
const (
	laneApprovals  = "approvals"
	laneGrants     = "grants"
	laneCompaction = "compaction"
	laneSteerQueue = "steer_queue"
	laneBranchFork = "branch_fork"
	laneDelegation = "delegation"
	laneOther      = "other"
)

var timelineLanes = []string{laneApprovals, laneGrants, laneCompaction, laneSteerQueue, laneBranchFork, laneDelegation}

// laneOf is the lane of a mark's kind (obsdb.SessionEventKind):
// approval.* approvals, and call.resolve, a person's answer to a call
// whose outcome was unknown; grant.* grants; a compaction marker, uncompact
// and pin compaction; a receipt, an interrupt and a rewind steer /
// queue (the busy policies' outcomes); branch, fork and label branch /
// fork (the tree's navigation); subagent.* delegation. The rest,
// a turn's end (turn.end) with it, is other.
func laneOf(kind string) string {
	switch {
	case strings.HasPrefix(kind, "approval."), kind == "call.resolve":
		return laneApprovals
	case strings.HasPrefix(kind, "grant."):
		return laneGrants
	case kind == obsdb.RecordCompaction, kind == "uncompact", kind == "pin":
		return laneCompaction
	case kind == "receipt", kind == "interrupt", kind == "rewind":
		return laneSteerQueue
	case kind == "branch", kind == "fork", kind == "label":
		return laneBranchFork
	case strings.HasPrefix(kind, "subagent."):
		return laneDelegation
	}
	return laneOther
}

// sessionEntry is one mark: a thread record or a compaction marker as
// the timeline and the entries list draw it. At is the record's time
// (the order); FactAt the body's at, the fact's time on the session's
// clock (absent for a marker, which names none). TurnKey and Turn are
// the turn it is filed under, both null for a session-level record
// (filed under none: held at Close). Entry is the thread entry the fact
// names. ContentMark is the record's weft.content (full, none,
// stripped). Fields is the body without kind, session, at, entry and
// content; Content the content object, absent when the record carried
// none.
type sessionEntry struct {
	At          time.Time  `json:"at"`
	FactAt      *time.Time `json:"fact_at,omitempty"`
	Record      string     `json:"record"`
	Kind        string     `json:"kind"`
	Event       string     `json:"event"`
	Lane        string     `json:"lane"`
	TurnKey     *string    `json:"turn_key"`
	Turn        *int       `json:"turn"`
	Entry       string     `json:"entry,omitempty"`
	ContentMark string     `json:"content_mark"`
	// State is, on an approval.request and a grant.use, how the approval
	// stands (obsdb.ApprovalState): the turn's word, as in its waits.
	State   string         `json:"state,omitempty"`
	Fields  map[string]any `json:"fields"`
	Content map[string]any `json:"content,omitempty"`
}

// timelineTurn is one turn on the timeline and how many of the marks
// read are filed under it.
type timelineTurn struct {
	turnRow
	Marks int `json:"marks"`
	// Summarizer is what the summarizer calls the marks filed under the
	// turn name cost (a compaction marker's summarizer_usage):
	// never in usage. Absent when no mark under it names one.
	Summarizer *summarizerCost `json:"summarizer,omitempty"`
}

// summarizerCost is a summarizer figure: its usage and its price at
// read time (never stored) — each mark's at its
// summarizer_model's rates when recorded, else at its turn's model's.
type summarizerCost struct {
	Usage core.Usage `json:"usage"`
	costFields
}

// timelineFork is one fork an origin's fork mark names (thread's
// weft.thread.fork, weft's record contract §4): the forked session, the
// origin's entry it was taken at, the turn the mark is filed under (the
// turn whose line was forked), and the forked session as stored here —
// its turns and newest status (Turns 0, no status: no turn of it was
// recorded, the fork ran none yet); Unknown when it was not looked up
// (past timelineForkCap) or the read failed.
type timelineFork struct {
	SessionID string  `json:"session_id"`
	Entry     string  `json:"entry,omitempty"`
	TurnKey   *string `json:"turn_key"`
	Turns     int     `json:"turns"`
	Status    string  `json:"status,omitempty"`
	Unknown   bool    `json:"unknown,omitempty"`
}

// timelineForkCap bounds the forked sessions one timeline looks up. A
// var so a test can lower it.
var timelineForkCap = 20

// timelineLane is one lane's count of the marks read.
type timelineLane struct {
	Lane  string `json:"lane"`
	Marks int    `json:"marks"`
}

// timelineDoc is GET /v1/sessions/{id}/timeline: a page of the
// session's turns, the marks filed under them and under no turn (record
// time order, at most timelineMarkCap; MarksTotal is how many there
// are), the lanes with their counts (the six always, other when a mark
// sits on it) and the holes — stripped (marks a content-off destination
// stripped), truncated (marks past the cap).
type timelineDoc struct {
	sessionHead
	turnCursor
	Turns      []timelineTurn `json:"turns"`
	Marks      []sessionEntry `json:"marks"`
	Lanes      []timelineLane `json:"lanes"`
	MarksTotal int            `json:"marks_total"`
	Holes      []stepHole     `json:"holes"`
	// Forks are the sessions the marks read say this one forked:
	// one per fork mark, in mark order, each with what this
	// server stored of the forked session — its turns (0: it ran none
	// yet, so it has no page of its own) and its newest status. Absent
	// when there are none.
	Forks []timelineFork `json:"forks,omitempty"`
	// Summarizer is the whole session's summarizer bill:
	// obsdb.SessionRow.SummarizerUsage, each model's part at its own
	// rates. Absent when the session summarized nothing. Never folded
	// into a turn's usage.
	Summarizer *summarizerCost `json:"summarizer,omitempty"`
}

// entriesDoc is GET /v1/sessions/{id}/entries: one page of the
// session's marks in record-time order (offset, limit ≤ 1000), the
// session's whole count, the next page's offset (null on the last) and
// the stripped hole. TurnKey is ?turn=: the one turn whose marks the
// page is of, its total their count; absent for the whole session.
type entriesDoc struct {
	SessionID  string         `json:"session_id"`
	Namespace  string         `json:"namespace,omitempty"`
	TurnKey    string         `json:"turn_key,omitempty"`
	Entries    []sessionEntry `json:"entries"`
	Total      int            `json:"total"`
	Offset     int            `json:"offset"`
	NextOffset *int           `json:"next_offset"`
	Holes      []stepHole     `json:"holes"`
}

// sessionEventsFor checks the database reads session events: 501 with
// the capability's off reason when it does not.
func (s *Server) sessionEventsFor(w http.ResponseWriter, r *http.Request) (obsdb.SessionEventReader, bool) {
	er, ok := s.db.(obsdb.SessionEventReader)
	if !ok {
		writeError(w, r, http.StatusNotImplemented, "not_implemented", offTimeline)
		return nil, false
	}
	return er, true
}

// markOf is one event as a mark.
func markOf(e obsdb.SessionEvent) sessionEntry {
	kind := obsdb.SessionEventKind(e)
	out := sessionEntry{
		At: e.Time, Record: e.Kind, Kind: kind, Event: e.Name, Lane: laneOf(kind),
		ContentMark: e.Content, Fields: map[string]any{},
	}
	if e.TurnKey != "" {
		out.TurnKey = &e.TurnKey
		if e.Turn > 0 {
			out.Turn = &e.Turn
		}
	}
	var body map[string]any
	if json.Unmarshal(e.Body, &body) != nil {
		// A body that does not parse is shown as a mark of its kind and
		// time with no fields (the record's attributes said what it is).
		return out
	}
	for k, v := range body {
		switch k {
		case "kind", "session":
		case "at":
			if str, ok := v.(string); ok {
				if t, err := time.Parse(time.RFC3339Nano, str); err == nil {
					t = t.UTC()
					out.FactAt = &t
				}
			}
		case "entry":
			out.Entry, _ = v.(string)
		case "content":
			c, ok := v.(map[string]any)
			if !ok || len(c) == 0 {
				continue
			}
			out.Content = c
		default:
			out.Fields[k] = v
		}
	}
	return out
}

// steerMarks are the messages sent into the turns' runs while they ran,
// each as the receipt a weft session records of one. A session's step
// (calls_returned) is given none: its messages wait in the session.
func (s *Server) steerMarks(ctx context.Context, turns []obsdb.Turn, each func(turn int, m sessionEntry)) error {
	var runs []string
	of := map[string]int{}
	for i, t := range turns {
		for _, r := range t.Runs {
			if r.StoppedBy != stoppedCallsReturned {
				runs, of[r.ID] = append(runs, r.ID), i
			}
		}
	}
	if len(runs) == 0 {
		return nil
	}
	steered, err := s.db.Steered(ctx, runs)
	if err != nil {
		return err
	}
	for _, id := range runs {
		for _, e := range steered[id] {
			var ev struct {
				Step     int            `json:"step"`
				Messages []core.Message `json:"messages"`
			}
			if err := json.Unmarshal(e.Event, &ev); err != nil {
				return fmt.Errorf("run %s: steered event %d: %w", id, e.Pos, err)
			}
			t := &turns[of[id]]
			m := sessionEntry{At: e.Time, Record: "event", Kind: "receipt", Event: "steered", Lane: laneSteerQueue, TurnKey: &t.Key,
				ContentMark: e.Content, Fields: map[string]any{"input": "steer", "state": "delivered", "run_id": id, "step": ev.Step}}
			if t.Number > 0 {
				m.Turn = &t.Number
			}
			if len(ev.Messages) == 0 { // left out with the content
				each(of[id], m)
			}
			for _, msg := range ev.Messages {
				m.Content = map[string]any{"text": msg.Text()}
				each(of[id], m)
			}
		}
	}
	return nil
}

func byTime(a, b sessionEntry) int { return a.At.Compare(b.At) }

// markReader makes marks that agree with the turns they are filed under:
// a request says how its approval stands, and the use of a grant which
// way it decided, which the record of weft 0.28.0 does not (it says
// "approved" of a grant that denies, too).
type markReader struct {
	db    obsdb.DB
	key   obsdb.SessionKey
	turns map[string][]obsdb.Approval // by turn key, as read so far
	err   error                       // the first turn that could not be read
}

func (s *Server) marksOf(key obsdb.SessionKey, turns []obsdb.Turn) *markReader {
	m := &markReader{db: s.db, key: key, turns: map[string][]obsdb.Approval{}}
	for _, t := range turns {
		m.turns[t.Key] = t.Approvals
	}
	return m
}

func (m *markReader) mark(ctx context.Context, e obsdb.SessionEvent) sessionEntry {
	out := markOf(e)
	if out.Kind != "approval.request" && out.Kind != "grant.use" {
		return out
	}
	approvals, ok := m.turns[e.TurnKey]
	if !ok {
		det, err := m.db.Turn(ctx, m.key, e.TurnKey)
		if err == nil {
			approvals = det.Approvals
		} else if m.err == nil && !errors.Is(err, obsdb.ErrNotFound) {
			m.err = err
		}
		m.turns[e.TurnKey] = approvals
	}
	wait, _ := out.Fields["wait_id"].(string)
	call, _ := out.Fields["call_id"].(string)
	grant, _ := out.Fields["grant_id"].(string)
	out.State = string(obsdb.ApprovalUnclear)
	for _, a := range approvals {
		if wait != "" && a.ID == wait || grant != "" && a.CallID == call &&
			slices.ContainsFunc(a.Decisions, func(d obsdb.ApprovalDecision) bool { return d.GrantID == grant }) {
			out.State = string(a.State)
		}
	}
	if out.Kind == "grant.use" {
		out.Fields["outcome"] = out.State
	}
	return out
}

// markHoles are the holes of the marks read: total is how many there
// are, more than were read when the timeline stopped at its cap.
func markHoles(marks []sessionEntry, total int) []stepHole {
	hs := holeSet{}
	stripped := 0
	for _, m := range marks {
		if m.ContentMark == string(obsdb.HoleStripped) {
			stripped++
		}
	}
	if stripped > 0 {
		reason, fix := obsdb.HoleNote(obsdb.HoleStripped)
		hs[obsdb.HoleStripped] = stepHole{Hole: string(obsdb.HoleStripped), Reason: reason, Fix: fix, Count: stripped}
	}
	if len(marks) < total {
		hs[obsdb.HoleTruncated] = stepHole{Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
			Reason: fmt.Sprintf("there are %d marks; this response reads the first %d — nothing was lost", total, len(marks)),
			Fix:    "page every mark of the session: GET /v1/sessions/{id}/entries, or one turn's: ?turn=<key>", Count: total - len(marks)}
	}
	return hs.list()
}

// serveSessionTimeline answers /v1/sessions/{id}/timeline.
func (s *Server) serveSessionTimeline(w http.ResponseWriter, r *http.Request, id string) {
	er, ok := s.sessionEventsFor(w, r)
	if !ok {
		return
	}
	p, ok := s.readTurns(w, r, id, 50, 500)
	if !ok {
		return
	}
	doc := timelineDoc{sessionHead: p.head, turnCursor: p.cursor, Turns: make([]timelineTurn, len(p.rows)), Marks: []sessionEntry{}}
	var err error
	marks := s.marksOf(p.row.Key(), p.turns)
	q := obsdb.SessionEventQuery{Session: p.row.Key(), TurnKeys: append(p.keys(), "")}
	doc.MarksTotal, err = eachEvent(r.Context(), er, q, timelineMarkCap, func(e obsdb.SessionEvent) {
		doc.Marks = append(doc.Marks, marks.mark(r.Context(), e))
	})
	if err != nil {
		dbError(w, r, "session events", id, err)
		return
	}
	if err := s.steerMarks(r.Context(), p.turns, func(_ int, m sessionEntry) {
		doc.Marks = append(doc.Marks, m)
		doc.MarksTotal++
	}); err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	slices.SortStableFunc(doc.Marks, byTime)
	for i := range p.rows {
		doc.Turns[i].turnRow = p.rows[i]
	}
	s.countMarks(&doc, p.turns)
	s.lookUpForks(r, p.row.Namespace, &doc)
	doc.Holes = markHoles(doc.Marks, doc.MarksTotal)
	// A part whose markers named no model is priced at the newest model
	// the page shows, an estimate.
	var newest core.ModelInfo
	for _, t := range p.turns {
		if n := len(t.Runs); n > 0 {
			newest = core.ModelInfo{Provider: t.Runs[n-1].Provider, Name: t.Runs[n-1].Model}
		}
	}
	doc.Summarizer = s.summarizerFigure(p.row.SummarizerModels, newest)
	if p.ctl.unavailable(w, r) {
		return
	}
	writeJSON(w, r, http.StatusOK, doc)
}

// countMarks counts the marks read, by turn and by lane, and prices the
// summarizer calls of each turn: at the model a mark names, else at its
// turn's, an estimate, said so.
func (s *Server) countMarks(doc *timelineDoc, turns []obsdb.Turn) {
	at := make(map[string]int, len(turns))
	for i, t := range turns {
		at[t.Key] = i
	}
	lanes := map[string]int{}
	sums := make([]summarizerSum, len(turns))
	for _, m := range doc.Marks {
		lanes[m.Lane]++
		if m.TurnKey == nil {
			continue
		}
		i := at[*m.TurnKey]
		doc.Turns[i].Marks++
		if u, mi, ok := markSummarizer(m); ok {
			var model core.ModelInfo
			if runs := turns[i].Runs; len(runs) > 0 {
				last := runs[len(runs)-1]
				model = core.ModelInfo{Provider: last.Provider, Name: last.Model}
			}
			sums[i].add(u, s.markCost(u, mi, model))
		}
	}
	for i := range sums {
		if sums[i].n > 0 {
			doc.Turns[i].Summarizer = sums[i].figure()
		}
	}
	for _, l := range timelineLanes {
		doc.Lanes = append(doc.Lanes, timelineLane{Lane: l, Marks: lanes[l]})
	}
	if n := lanes[laneOther]; n > 0 {
		doc.Lanes = append(doc.Lanes, timelineLane{Lane: laneOther, Marks: n})
	}
}

// summarizerFigure prices a session's summarizer usage, model by model;
// nil when it has none.
func (s *Server) summarizerFigure(parts []obsdb.ModelUsage, newest core.ModelInfo) *summarizerCost {
	var sum summarizerSum
	for _, p := range parts {
		sum.add(p.Usage, s.markCost(p.Usage, core.ModelInfo{Provider: p.Provider, Name: p.Model}, newest))
	}
	if sum.n == 0 {
		return nil
	}
	return sum.figure()
}

// lookUpForks fills doc.Forks from the fork marks read: each forked
// session's stored turns and status (a fork that ran no turn
// yet is said so, never a link to a page that cannot open). The
// distinct forked sessions — the first timelineForkCap of them, the
// rest Unknown — are read in one Sessions query (SessionQuery.Keys): a
// live page refetches the timeline on every run frame, so the lookup
// is one grouped read, never a session document per fork.
func (s *Server) lookUpForks(r *http.Request, namespace string, doc *timelineDoc) {
	var forks []obsdb.SessionKey // a fork is in its origin's namespace
	seen := map[string]bool{}
	for _, m := range doc.Marks {
		if m.Kind != "fork" {
			continue
		}
		id, _ := m.Fields["new_session"].(string)
		if id == "" {
			continue
		}
		doc.Forks = append(doc.Forks, timelineFork{SessionID: id, Entry: m.Entry, TurnKey: m.TurnKey})
		if !seen[id] && len(forks) < timelineForkCap {
			seen[id] = true
			forks = append(forks, obsdb.SessionKey{Namespace: namespace, ID: id})
		}
	}
	if len(doc.Forks) == 0 {
		return
	}
	var rows map[string]obsdb.SessionRow
	failed := false
	if len(forks) > 0 {
		page, err := s.db.Sessions(r.Context(), obsdb.SessionQuery{Keys: forks, Limit: len(forks)})
		if err != nil {
			failed = true
		} else {
			rows = make(map[string]obsdb.SessionRow, len(page.Sessions))
			for _, row := range page.Sessions {
				rows[row.ID] = row
			}
		}
	}
	for i := range doc.Forks {
		f := &doc.Forks[i]
		switch {
		case !seen[f.SessionID] || failed:
			// Past the cap, or the read failed: not looked up.
			f.Unknown = true
		default:
			if row, ok := rows[f.SessionID]; ok {
				f.Turns, f.Status = row.Turns, string(row.Status)
			}
		}
	}
}

// serveSessionEntries answers /v1/sessions/{id}/entries?offset=&limit=.
func (s *Server) serveSessionEntries(w http.ResponseWriter, r *http.Request, id string) {
	er, ok := s.sessionEventsFor(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	offset, limit := 0, 0
	for name, dst := range map[string]*int{"offset": &offset, "limit": &limit} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				badRequest(w, r, name+" must be a non-negative integer")
				return
			}
			*dst = n
		}
	}
	key := sessionOf(r, id)
	if _, ok := s.sessionRow(w, r, key); !ok {
		return
	}
	// ?turn= narrows the page to the marks filed under one turn: total,
	// offsets and the holes are then that turn's.
	turn := q.Get("turn")
	eq := obsdb.SessionEventQuery{Session: key, Offset: offset, Limit: limit}
	if turn != "" {
		det, err := s.db.Turn(r.Context(), key, turn)
		if err != nil {
			dbError(w, r, "turn", turn+" of session "+key.String(), err)
			return
		}
		turn = det.Key
		eq.TurnKeys = []string{turn}
	}
	page, err := er.SessionEvents(r.Context(), eq)
	if err != nil {
		dbError(w, r, "session events", id, err)
		return
	}
	doc := entriesDoc{SessionID: id, Namespace: key.Namespace, TurnKey: turn, Entries: []sessionEntry{}, Total: page.Total, Offset: offset}
	marks := s.marksOf(key, nil)
	for _, e := range page.Events {
		doc.Entries = append(doc.Entries, marks.mark(r.Context(), e))
	}
	if marks.err != nil {
		dbError(w, r, "session", id, marks.err)
		return
	}
	if next := offset + len(page.Events); len(page.Events) > 0 && next < page.Total {
		doc.NextOffset = &next
	}
	doc.Holes = markHoles(doc.Entries, len(doc.Entries))
	writeJSON(w, r, http.StatusOK, doc)
}

// markSummarizer is the summarizer usage and model a mark's fields
// name (a compaction marker's summarizer_usage / summarizer_model,
// weft's record contract §4), ok false when it names none.
func markSummarizer(m sessionEntry) (u core.Usage, model core.ModelInfo, ok bool) {
	raw, has := m.Fields["summarizer_usage"]
	if !has {
		return u, model, false
	}
	if b, err := json.Marshal(raw); err != nil || json.Unmarshal(b, &u) != nil || u == (core.Usage{}) {
		return core.Usage{}, model, false
	}
	if raw, has := m.Fields["summarizer_model"]; has {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &model)
		}
	}
	return u, model, true
}

// summarizerSum folds priced summarizer calls into one figure: known
// when every part is, the first unknown part's badge and reason, the
// unpriced models of all, a scripted badge only when every part is
// scripted, an estimate (its reason) when any known part is one, the
// cache not_reported when any part's is.
type summarizerSum struct {
	u core.Usage
	c cost
	n int
}

func (s *summarizerSum) add(u core.Usage, c cost) {
	s.u = s.u.Add(u)
	if s.n == 0 {
		s.c = c
		s.c.models = slices.Clone(c.models)
		s.n = 1
		return
	}
	s.n++
	out := cost{usd: s.c.usd + c.usd, known: s.c.known && c.known, cache: s.c.cache,
		models: addModels(s.c.models, c.models...)}
	if c.cache == cacheNotReported {
		out.cache = cacheNotReported
	}
	switch {
	case !s.c.known:
		out.badge, out.reason = s.c.badge, s.c.reason
	case !c.known:
		out.badge, out.reason = c.badge, c.reason
	case s.c.badge == costEstimate || c.badge == costEstimate:
		out.badge, out.reason = costEstimate, estimateReason
	case s.c.badge == costScripted && c.badge == costScripted:
		out.badge, out.reason = costScripted, scriptedReason
	}
	s.c = out
}

func (s *summarizerSum) figure() *summarizerCost {
	return &summarizerCost{Usage: s.u, costFields: s.c.fields()}
}

// estimate is c priced at a stand-in model: still known when that
// model is priced, badged an estimate with its reason (an unpriced or
// unknown figure keeps its own badge and reason: it is no estimate).
func estimate(c cost) cost {
	if c.known && c.badge != costScripted {
		c.badge, c.reason = costEstimate, estimateReason
	}
	return c
}

// markCost is one summarizer call's figure: at its recorded model's
// rates (mi), else at the stand-in turn model's (at) — an estimate,
// badged so, its reason the words a reader shows; unknown with neither.
func (s *Server) markCost(u core.Usage, mi, at core.ModelInfo) cost {
	if mi != (core.ModelInfo{}) {
		return price(s.pricing, mi.Provider, mi.Name, u)
	}
	if at == (core.ModelInfo{}) {
		return cost{badge: costUnknown, reason: "the summarizer's model was not recorded", cache: cacheOf(u)}
	}
	return estimate(price(s.pricing, at.Provider, at.Name, u))
}
