package turns

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// EventKinds are the session events a session is folded from
// (obsdb.SessionEventKind). Of the receipts a store may leave out those
// that are not dropped.
var EventKinds = []string{"receipt", "interrupt", "approval.request", "approval.decision", "grant.mint", "grant.use",
	subagentCall, subagentResult, obsdb.RecordCompaction}

// SubagentCalls is the kind of Facts.ParentCalls.
var SubagentCalls = []string{subagentCall}

const (
	subagentCall   = "subagent.call"
	subagentResult = "subagent.result"
)

const (
	metaParent = "weft.session.parent"
	metaCall   = "weft.session.parent_call"
	// metaPublicID is on the ledger's runs alone: a stored run has its
	// own column.
	metaPublicID = "weft.session.public_id"
	// callsReturned is what ended a session step that asked for calls:
	// the calls run after the run, and the next step is another run.
	callsReturned = "calls_returned"
	finalAnswer   = "final_answer"
)

// Facts are the rows a set of sessions is folded from.
type Facts struct {
	// Runs are every run carrying one of the keys, nested ones included,
	// with their links as recorded: identity, links, times, status, steps,
	// what stopped them, usage and metadata. The rest is Source.Rows'.
	Runs []obsdb.RunRow
	// Calls are the call spans those links name.
	Calls []Call
	// Events are the sessions' events of EventKinds.
	Events []obsdb.SessionEvent
	// Subagents are every run of the sessions these sessions started.
	Subagents []obsdb.RunRow
	// ParentCalls are the SubagentCalls of the sessions that started these
	// (Parents).
	ParentCalls []obsdb.SessionEvent

	// What read adds. Answered are the runs one of whose calls was the
	// turn's answer; Ledger the sessions' runs as the ledger has them;
	// Children the subagent sessions whose answer a turn has not got;
	// SubagentEvents the approvals of every session these started, at any
	// depth, and the calls that started them.
	Answered       map[string]bool
	Ledger         []obsdb.LedgerRun
	Children       map[obsdb.SessionKey]*session
	SubagentEvents map[obsdb.SessionKey][]obsdb.SessionEvent
}

// Parents are the sessions that started the ones runs are of.
func Parents(runs []obsdb.RunRow) []obsdb.SessionKey {
	seen := map[obsdb.SessionKey]bool{}
	var out []obsdb.SessionKey
	for _, r := range runs {
		k := obsdb.SessionKey{Namespace: r.Namespace, ID: r.Meta[metaParent]}
		if !k.IsZero() && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// scope is the turns a query sees: those one of whose own runs, or the
// run the ledger alone holds, carries the public id and every pair.
type scope struct {
	public string
	meta   map[string]string
}

func (s scope) set() bool { return s.public != "" || len(s.meta) > 0 }

func (s scope) keeps(r obsdb.RunRow) bool {
	if s.public != "" && r.PublicID != s.public {
		return false
	}
	for k, v := range s.meta {
		if got, ok := r.Meta[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// session is one session folded: its row, but for what fill reads, and
// its turns in the order they began.
type session struct {
	row   obsdb.SessionRow
	turns []*turn
	first *obsdb.RunRow        // the first stored run
	loose []obsdb.SessionEvent // the compactions filed under no turn there is
	// The run whose prompt titles the session: first's, unless a turn
	// only the ledger holds came before it.
	opened string
}

type turn struct {
	obsdb.Turn
	bill, generated []obsdb.BillPart
	nested          []obsdb.NestedRun
	events          []obsdb.SessionEvent
	answered        bool              // its last step's calls hold its answer
	ledger          []obsdb.LedgerRun // its runs in the ledger, oldest first
}

// fold makes the sessions of keys, in their order; nil for one no turn
// of which is in scope.
func fold(keys []obsdb.SessionKey, f Facts, sc scope, now time.Time) []*session {
	runs := groupBy(f.Runs, obsdb.RunRow.Session)
	events := groupBy(f.Events, func(e obsdb.SessionEvent) obsdb.SessionKey { return e.Session })
	ledger := groupBy(f.Ledger, func(r obsdb.LedgerRun) obsdb.SessionKey { return obsdb.SessionKey{ID: r.Session} })
	subagents := groupBy(f.Subagents, func(r obsdb.RunRow) obsdb.SessionKey {
		return obsdb.SessionKey{Namespace: r.Namespace, ID: r.Meta[metaParent]}
	})
	out := make([]*session, len(keys))
	for i, k := range keys {
		s := &session{row: obsdb.SessionRow{Namespace: k.Namespace, ID: k.ID}}
		s.turns = foldTurns(k, runs[k], events[k], ledger[k], f, now)
		s.delegate(subagents[k], events[k], sc)
		s.summarize(events[k], sc)
		for _, e := range f.ParentCalls {
			if s.row.ParentSession != "" && e.Session == s.row.Parent() && childOf(e) == k.ID {
				s.row.ParentTurn, s.row.ParentTurnKey = e.Turn, e.TurnKey
			}
		}
		if s.row.Turns > 0 {
			out[i] = s
		}
	}
	return out
}

func groupBy[T any](rows []T, key func(T) obsdb.SessionKey) map[obsdb.SessionKey][]T {
	out := map[obsdb.SessionKey][]T{}
	for _, r := range rows {
		out[key(r)] = append(out[key(r)], r)
	}
	return out
}

// foldTurns is one session's turns in the order they began: its rows,
// events and ledger runs are key's, the rest is f's.
func foldTurns(key obsdb.SessionKey, rows []obsdb.RunRow, events []obsdb.SessionEvent, ledger []obsdb.LedgerRun, f Facts, now time.Time) []*turn {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, byStart)
	at := make(map[string]int, len(rows))
	for i, r := range rows {
		at[r.ID] = i
	}
	for _, l := range ledger {
		if i, ok := at[l.ID]; ok {
			l.Settle(&rows[i])
		}
	}

	// The turn's own runs. A resume is of the turn it goes on with.
	type id struct {
		key    string
		number int
	}
	groups := map[id]*turn{}
	sharing := map[string]int{}
	turnOf := map[string]*turn{}
	for i := range rows {
		if !Own(rows[i]) {
			continue
		}
		start := origin(rows, at, i)
		g := id{rows[start].TurnKey(), rows[start].Turn}
		t := groups[g]
		if t == nil {
			t = &turn{Turn: obsdb.Turn{Session: key, Key: g.key, Number: g.number}}
			groups[g] = t
			sharing[g.key]++
		}
		t.Runs = append(t.Runs, rows[i])
		turnOf[rows[i].ID] = t
	}
	for _, t := range groups {
		// Two numbered turns of an app under one trace: the trace names
		// neither, so each is named by the run that started it.
		if sharing[t.Key] > 1 {
			t.Key = t.Runs[0].ID
		}
		place(t)
	}

	// The runs the turns' tools started.
	stored := make(map[string]bool, len(rows))
	for id := range at {
		stored[id] = true
	}
	l, runs := newLinker(stored, f.Calls, rows), treeOf(rows)
	for i := range rows {
		if Own(rows[i]) {
			t := turnOf[rows[i].ID]
			t.bill = runs.bill(t.bill, i)
			continue
		}
		r := rows[i]
		l.link(&r)
		top := enclosing(rows, at, i) // the outermost nested run r ran under
		by := top
		l.link(&by)
		t := turnOf[linkOf(by)]
		if t == nil {
			t = groups[id{r.TurnKey(), r.Turn}]
		}
		if t == nil {
			continue // no run of its turn is stored
		}
		t.nested = append(t.nested, obsdb.NestedRun{RunRow: r, Step: stepOf(t, top, l)})
		switch p := rows[i].ParentRunID; {
		case p == "":
			t.generated = runs.bill(t.generated, i)
		case !stored[p]: // a Subagent child a session's step asked for
			t.bill = runs.bill(t.bill, i)
		}
	}

	out := make([]*turn, 0, len(groups))
	for _, t := range groups {
		t.Bill, t.GeneratedBill = obsdb.SumBill(t.bill), obsdb.SumBill(t.generated)
		t.Usage = t.Bill.Usage()
		for i, r := range t.Runs {
			if i == 0 || r.Started.Before(t.Started) {
				t.Started = r.Started
			}
			t.LastSeen = latest(t.LastSeen, r.LastSeen)
		}
		for _, n := range t.nested {
			t.LastSeen = latest(t.LastSeen, n.LastSeen)
		}
		t.Steps = t.countSteps()
		t.answered = f.Answered[t.Runs[len(t.Runs)-1].ID]
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *turn) int {
		return cmp.Or(a.Started.Compare(b.Started), cmp.Compare(a.Number, b.Number), strings.Compare(a.Key, b.Key))
	})

	for _, t := range hold(key, ledger, turnOf) {
		out = insert(out, t)
	}

	byKey := make(map[string]*turn, len(out))
	for _, t := range out {
		byKey[t.Key] = t
	}
	events = slices.Clone(events)
	slices.SortStableFunc(events, func(a, b obsdb.SessionEvent) int { return a.Time.Compare(b.Time) })
	for _, e := range events {
		t := byKey[e.TurnKey]
		if t == nil && droppedTurn(e) {
			t = &turn{Turn: obsdb.Turn{Session: key, Key: e.TurnKey, Number: e.Turn, Status: obsdb.TurnDropped, Started: e.Time, LastSeen: e.Time}}
			byKey[e.TurnKey] = t
			out = insert(out, t)
		}
		if t != nil {
			t.events = append(t.events, e)
		}
	}
	grants := grantsOf(events)
	for i, t := range out {
		t.Position = i + 1
		if t.Status == "" {
			t.Approvals = approvals(key, t.events, grants)
			t.stand(i < len(out)-1, f.Children, now)
			t.time(f.SubagentEvents)
		}
	}
	return out
}

// hold gives each turn its runs in the ledger, and returns the turns
// nothing is stored of, those that were swept aside. A run the ledger lists is of the turn any run of
// its chain is; one that has begun and is not stored has a part in its
// bill that nobody knows.
func hold(key obsdb.SessionKey, ledger []obsdb.LedgerRun, turnOf map[string]*turn) (unseen []*turn) {
	byChain := map[string]*turn{}
	for _, r := range ledger {
		if t := turnOf[r.ID]; t != nil {
			byChain[r.Chain] = t
		}
	}
	for _, r := range ledger {
		t := byChain[r.Chain]
		if t == nil && r.Swept {
			continue
		}
		if t == nil {
			t = &turn{Turn: obsdb.Turn{Session: key, Key: r.ID, Number: r.Turn, Started: r.Started}}
			byChain[r.Chain] = t
			unseen = append(unseen, t)
		}
		if turnOf[r.ID] == nil {
			t.Bill = obsdb.SumBill(append(t.Bill, unseenPart(r)...))
			row := asRun(r)
			r.Settle(&row)
			t.Unseen = append(t.Unseen, row)
		}
		t.ledger = append(t.ledger, r)
		t.LedgerRun, t.LastSeen = r.ID, latest(t.LastSeen, r.LastSeen)
	}
	return unseen
}

// unseenPart is what a bill has of a run the ledger holds and nothing is
// stored of.
func unseenPart(r obsdb.LedgerRun) []obsdb.BillPart {
	switch r.Status {
	case obsdb.TurnQueued:
		return nil
	case obsdb.TurnRunning:
		return []obsdb.BillPart{{Runs: 1, Open: 1}}
	}
	return []obsdb.BillPart{{Runs: 1, Unreported: 1}}
}

// origin is the run that started the turn rows[i] is of: the first of
// the chain it resumes, as far as it is stored.
func origin(rows []obsdb.RunRow, at map[string]int, i int) int {
	for range rows { // a chain, never a loop
		p, ok := at[rows[i].ResumedFrom]
		if !ok || p == i || !Own(rows[p]) {
			break
		}
		i = p
	}
	return i
}

// place gives each run its first step within the turn and sorts the
// runs by it. A session's steps carry the turn's index; a resume starts
// its own count at 0 and goes on where the run it resumed stopped, after
// it whatever the clocks of the two machines say.
func place(t *turn) {
	at := make(map[string]int, len(t.Runs))
	for i, r := range t.Runs {
		at[r.ID] = i
	}
	runs := make([]obsdb.RunRow, 0, len(t.Runs))
	order := make(map[string]int, len(t.Runs))
	seen := make([]bool, len(t.Runs))
	next := 0
	var add func(i int)
	add = func(i int) {
		if seen[i] {
			return
		}
		seen[i] = true
		r := &t.Runs[i]
		if p, ok := at[r.ResumedFrom]; ok && p != i {
			add(p)
			r.FirstStep = max(t.Runs[p].FirstStep, 0) + t.Runs[p].AnsweredSteps
		}
		order[r.ID] = r.FirstStep
		if r.FirstStep < 0 {
			order[r.ID] = next // it named no step yet: after those before it
		}
		next = max(next, order[r.ID]+r.Steps)
		runs = append(runs, *r)
	}
	for i := range t.Runs {
		add(i)
	}
	slices.SortStableFunc(runs, func(a, b obsdb.RunRow) int { return cmp.Compare(order[a.ID], order[b.ID]) })
	t.Runs = runs
}

// CountSteps is how many steps a run of first step first has: what its end
// said, or those up to the index end, whichever is more.
func CountSteps(said, end, first int) int { return max(said, end-max(first, 0)) }

// countSteps is how many step indices were begun in the turn.
func (t *turn) countSteps() int {
	runs := slices.Clone(t.Runs)
	slices.SortFunc(runs, func(a, b obsdb.RunRow) int { return cmp.Compare(a.FirstStep, b.FirstStep) })
	n, next := 0, 0 // next is the first index no run before began
	for _, r := range runs {
		first := max(r.FirstStep, 0)
		if end := first + r.Steps; end > next {
			n += end - max(first, next)
			next = end
		}
	}
	return n
}

// steps is the turn's steps. It reads at most obsdb.MaxSteps of its runs'
// steps, more than a session of weft can hold.
func (t *turn) steps() []obsdb.TurnStep {
	runs := map[int][]string{}
	left := obsdb.MaxSteps
	for _, r := range t.Runs {
		first, n := max(r.FirstStep, 0), min(r.Steps, left)
		for i := range n {
			runs[first+i] = append(runs[first+i], r.ID)
		}
		if left -= n; left == 0 {
			break
		}
	}
	out := make([]obsdb.TurnStep, 0, len(runs))
	for _, i := range slices.Sorted(maps.Keys(runs)) {
		out = append(out, obsdb.TurnStep{Index: i, Runs: runs[i]})
	}
	return out
}

func linkOf(r obsdb.RunRow) string { return cmp.Or(r.ParentRunID, r.CallerRunID) }

// enclosing is the outermost nested run rows[i] ran under, itself when a
// turn's own run started it.
func enclosing(rows []obsdb.RunRow, at map[string]int, i int) obsdb.RunRow {
	for range rows {
		p, ok := at[linkOf(rows[i])]
		if !ok || Own(rows[p]) {
			break
		}
		i = p
	}
	return rows[i]
}

// stepOf is the turn's step the nested run top (its link as recorded)
// was started from: its call's, or the one its id names under its
// parent (<parent>/<step>/<call id>). -1 when neither says.
func stepOf(t *turn, top obsdb.RunRow, l linker) int {
	if step, ok := l.calls[callKey{linkOf(top), top.TraceID}]; ok {
		return step
	}
	for _, r := range t.Runs {
		if rest, ok := strings.CutPrefix(top.ID, r.ID+"/"); ok && r.ID == top.ParentRunID {
			s, _, _ := strings.Cut(rest, "/")
			if n, err := strconv.Atoi(s); err == nil {
				return max(r.FirstStep, 0) + n
			}
		}
	}
	return -1
}

// droppedTurn is whether e drops the message whose turn it is filed
// under: that turn never starts.
func droppedTurn(e obsdb.SessionEvent) bool {
	if obsdb.SessionEventKind(e) != "receipt" {
		return false
	}
	var b struct {
		State  string `json:"state"`
		Minted string `json:"minted_run"`
	}
	return json.Unmarshal(e.Body, &b) == nil && b.State == "dropped" && e.RunID != "" && b.Minted == e.RunID
}

// insert puts a turn with no run at its place: when its message was
// dropped, and before the turns of a higher number that began first.
func insert(ts []*turn, t *turn) []*turn {
	i := len(ts)
	for i > 0 && (ts[i-1].Started.After(t.Started) || ts[i-1].Number > t.Number) {
		i--
	}
	return slices.Insert(ts, i, t)
}

// stand says how a turn stands and what it waits for; later is whether
// another turn began after it.
func (t *turn) stand(later bool, children map[obsdb.SessionKey]*session, now time.Time) {
	// The ledger's word goes first: it decided.
	if n := len(t.ledger); n > 0 {
		t.Status, t.Waiting = t.ledger[n-1].Status, t.ledger[n-1].Waiting
		return
	}
	last := t.Runs[len(t.Runs)-1]
	s, open := status(t, last, later)
	t.settle(s == obsdb.TurnEnded || s == obsdb.TurnCancelled || later, open, now)
	t.adopt(children)
	if t.Status = s; !open {
		return
	}
	// The last step asked for calls and no step came after.
	if last.Pending > 0 {
		t.Waiting = &obsdb.Waiting{Count: last.Pending, Oldest: last.LastSeen}
	} else {
		t.Waiting = t.waits()
	}
	switch {
	case t.Waiting != nil:
		t.Status = obsdb.TurnWaiting
	case t.answered:
		t.Status = obsdb.TurnSucceeded
	case now.Sub(t.LastSeen) <= obsdb.InterruptedAfter:
		t.Status = obsdb.TurnRunning // a call may be running: no record says so
	}
}

// status is how a turn that has a run stands by its runs and the records
// that ended it; open is whether its last step asked for calls and
// nothing says what came of them: unknown, as far as this goes. weft's
// own word for a turn's end (weft.thread.turn.end) is sent at most once
// and is not read here, so the turns a limit or a stop condition ended
// are told from those whose next step was lost by nothing stored.
func status(t *turn, last obsdb.RunRow, later bool) (s obsdb.TurnStatus, open bool) {
	switch {
	case last.Status == obsdb.StatusSucceeded && last.StoppedBy != callsReturned && last.Pending == 0:
		return obsdb.TurnSucceeded, false
	case slices.ContainsFunc(t.events, endsTurn):
		return obsdb.TurnEnded, false
	case last.Status == obsdb.StatusRunning:
		return obsdb.TurnRunning, false
	case last.Status == obsdb.StatusInterrupted:
		return obsdb.TurnInterrupted, false
	case last.Status == obsdb.StatusFailed && last.ErrorType == obsdb.ErrorTypeCancelled,
		slices.ContainsFunc(t.Approvals, func(a obsdb.Approval) bool { return a.State == obsdb.ApprovalEnded }):
		return obsdb.TurnCancelled, false // a cancel closes what waits
	case last.Status == obsdb.StatusFailed:
		return obsdb.TurnFailed, false
	case later && t.answered:
		return obsdb.TurnSucceeded, false
	case later:
		return obsdb.TurnEnded, false
	}
	return obsdb.TurnUnknown, true
}

// endsTurn is whether e ended the turn it is filed under: a later
// message interrupted it or rolled it back, while it ran (run) or while
// its calls waited (boundary).
func endsTurn(e obsdb.SessionEvent) bool {
	if obsdb.SessionEventKind(e) != "interrupt" {
		return false
	}
	var b struct {
		Target string `json:"target"`
	}
	return json.Unmarshal(e.Body, &b) == nil && (b.Target == "run" || b.Target == "boundary")
}

// childOf is the session a subagent.call event started, "" for any other.
func childOf(e obsdb.SessionEvent) string {
	if obsdb.SessionEventKind(e) != subagentCall {
		return ""
	}
	var b struct {
		Child string `json:"child_session"`
	}
	_ = json.Unmarshal(e.Body, &b) // no body names no child
	return b.Child
}

// delegate gives each turn what the sessions its subagent calls started
// spent, and the session what all of them did — under a scope those of
// the turns in it.
func (s *session) delegate(runs []obsdb.RunRow, events []obsdb.SessionEvent, sc scope) {
	if len(runs) == 0 {
		return
	}
	starter := map[string]*turn{}
	for _, t := range s.turns {
		for _, e := range t.events {
			if c := childOf(e); c != "" {
				starter[c] = t
			}
		}
	}
	var all []obsdb.BillPart
	for child, rows := range groupBy(runs, obsdb.RunRow.Session) {
		var bill []obsdb.BillPart
		tree := treeOf(rows)
		for i, r := range rows {
			if _, held := tree.at[r.ParentRunID]; Own(r) || r.ParentRunID != "" && !held {
				bill = tree.bill(bill, i)
			}
		}
		t := starter[child.ID]
		if t != nil {
			t.DelegatedBill = obsdb.SumBill(append(t.DelegatedBill, bill...))
			t.DelegatedUsage = t.DelegatedBill.Usage()
		}
		if !sc.set() || t != nil && t.in(sc) {
			all = append(all, bill...)
		}
	}
	s.row.DelegatedBill = obsdb.SumBill(all)
	s.row.DelegatedUsage = s.row.DelegatedBill.Usage()
}

func (t *turn) in(sc scope) bool {
	return !sc.set() || slices.ContainsFunc(t.Runs, sc.keeps) || len(t.Runs) == 0 && slices.ContainsFunc(t.ledger, sc.holds)
}

// asRun is r as the row it would be stored as, as far as the ledger can
// say.
func asRun(r obsdb.LedgerRun) obsdb.RunRow {
	return obsdb.RunRow{ID: r.ID, SessionID: r.Session, Agent: r.Agent, PublicID: r.Meta[metaPublicID], Meta: r.Meta, FirstStep: -1, Started: r.Started, LastSeen: r.LastSeen}
}

func (s scope) holds(r obsdb.LedgerRun) bool { return s.keeps(asRun(r)) }

// summarize sets the row from the turns in scope. What a compaction
// spent counts for the session even when no turn is named; under a scope
// only a turn in it can say.
func (s *session) summarize(events []obsdb.SessionEvent, sc scope) {
	row := &s.row
	inScope, known := map[string]bool{}, map[string]bool{}
	seen := func(from, to time.Time) {
		if row.FirstSeen.IsZero() || from.Before(row.FirstSeen) {
			row.FirstSeen = from
		}
		row.LastSeen = latest(row.LastSeen, to)
	}
	var bill, generated []obsdb.BillPart
	stock := true
	unseenAgent := "" // the first turn's nothing is stored of
	for _, t := range s.turns {
		known[t.Key] = true
		if !t.in(sc) {
			continue
		}
		row.Turns++
		row.Runs += len(t.Runs)
		row.Status, row.Waiting = t.Status, t.Waiting
		bill, generated = append(bill, t.Bill...), append(generated, t.GeneratedBill...)
		switch t.Status {
		case obsdb.TurnFailed:
			row.FailedTurns++
		case obsdb.TurnEnded:
			row.EndedTurns++
		case obsdb.TurnCancelled:
			row.CancelledTurns++
		}
		row.Outcomes = append(row.Outcomes, t.Status)
		row.Held = row.Held || len(t.ledger) > 0
		for _, r := range t.ledger {
			if sc.holds(r) {
				seen(r.Started, r.LastSeen)
			}
		}
		if len(t.Runs) == 0 && len(t.ledger) > 0 {
			r := asRun(t.ledger[0])
			s.opened, unseenAgent = cmp.Or(s.opened, r.ID), cmp.Or(unseenAgent, r.Agent)
			row.PublicID = max(row.PublicID, r.PublicID)
			row.Title = cmp.Or(r.Meta[obsdb.SessionTitleKey], row.Title)
		}
		for i := range t.Runs {
			r := &t.Runs[i]
			stock = stock && r.Derived
			if s.first == nil {
				s.first, s.opened = r, cmp.Or(s.opened, r.ID)
			}
			if sc.keeps(*r) {
				seen(r.Started, r.LastSeen)
			}
			row.PublicID, row.Agent = max(row.PublicID, r.PublicID), max(row.Agent, r.Agent)
			row.Title = cmp.Or(r.Meta[obsdb.SessionTitleKey], row.Title)
			row.ForkedFrom = max(row.ForkedFrom, r.Meta[obsdb.SessionForkedFromKey])
			row.ParentSession = max(row.ParentSession, r.Meta[metaParent])
			row.ParentCall = max(row.ParentCall, r.Meta[metaCall])
		}
		for _, e := range t.events {
			row.PublicID = max(row.PublicID, e.PublicID)
		}
		inScope[t.Key] = true
	}
	row.Bill, row.GeneratedBill = obsdb.SumBill(bill), obsdb.SumBill(generated)
	row.Usage, row.Derived = row.Bill.Usage(), stock && row.Runs > 0
	row.Agent = cmp.Or(row.Agent, unseenAgent)
	if row.LastSeen.IsZero() { // every turn was dropped
		for _, t := range s.turns {
			seen(t.Started, t.LastSeen)
		}
	}
	var models []obsdb.ModelUsage
	for _, e := range events {
		if e.Kind != obsdb.RecordCompaction {
			continue
		}
		if !known[e.TurnKey] {
			s.loose = append(s.loose, e)
		}
		if sc.set() && !inScope[e.TurnKey] {
			continue
		}
		if u, ok := obsdb.MarkerUsage(e.Body); ok {
			models = append(models, u)
		}
	}
	if row.ParentSession == "" { // lineage is a child session's alone
		row.ParentCall = ""
	}
	row.Outcomes = row.Outcomes[max(len(row.Outcomes)-obsdb.MaxOutcomes, 0):]
	row.SummarizerUsage, row.SummarizerModels = obsdb.SumModelUsage(models)
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
