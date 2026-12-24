package turns

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

const (
	familyLinks = 32 // read up from the one asked for
	// familyReads bounds the reads of a run that waited and went on again
	// and again: one for each time.
	familyReads = 1000
)

// family is one read of obsdb.Family.
type family struct {
	ctx    context.Context
	src    Source
	now    time.Time
	folded map[obsdb.SessionKey]*session
	at     map[string]*member // by run id
	of     map[obsdb.SessionKey]*member
	nodes  int
	next   []*member                 // with runs or a session whose callees are not read
	kids   map[string][]obsdb.RunRow // the stored Subagent children, by parent
	asked  map[string]bool           // the runs whose callees are read
	more   bool
}

type member struct {
	obsdb.FamilyNode
	parent *member
	kids   []*member
	s      *session
	key    string
}

// ReadFamily is DB.Family.
func ReadFamily(ctx context.Context, src Source, q obsdb.FamilyQuery, now time.Time) (obsdb.Family, error) {
	f := &family{ctx: ctx, src: src, now: now, folded: map[obsdb.SessionKey]*session{}, at: map[string]*member{},
		of: map[obsdb.SessionKey]*member{}, kids: map[string][]obsdb.RunRow{}, asked: map[string]bool{}}
	target, err := f.climb(q)
	if err != nil {
		return obsdb.Family{}, err
	}
	if err := f.descend(); err != nil {
		return obsdb.Family{}, err
	}
	picked := f.pick(target())
	if err := f.fill(picked); err != nil {
		return obsdb.Family{}, err
	}
	return f.answer(picked), nil
}

// climb adds the way from the topmost stored ancestor to the one asked
// for, which target finds once every node is there.
func (f *family) climb(q obsdb.FamilyQuery) (target func() *member, err error) {
	key := q.Session
	var runs []obsdb.RunRow // from the one asked for up
	if q.Run != "" {
		for id, links := q.Run, 0; id != "" && links <= familyLinks && len(runs) < familyReads; {
			rows, err := f.src.Runs(f.ctx, []string{id})
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 || slices.ContainsFunc(runs, func(r obsdb.RunRow) bool { return r.ID == id }) {
				break
			}
			r := rows[0]
			if s, err := f.session(r.Session()); err != nil {
				return nil, err
			} else if s != nil && s.has(r.ID) {
				key = r.Session()
				break
			}
			if runs, id = append(runs, r), r.ResumedFrom; id == "" {
				id = linkOf(r)
				links++
			}
		}
		if len(runs) == 0 && key.IsZero() {
			return nil, fmt.Errorf("%w: run %s", obsdb.ErrNotFound, q.Run)
		}
		target = func() *member { return f.at[q.Run] }
	}
	var up []*session
	for range familyLinks {
		s, err := f.session(key)
		if err != nil {
			return nil, err
		}
		if s == nil || slices.Contains(up, s) {
			break
		}
		up, key = append(up, s), s.row.Parent()
	}
	if len(up) == 0 && len(runs) == 0 {
		return nil, fmt.Errorf("%w: session %s", obsdb.ErrNotFound, q.Session)
	}
	for _, s := range slices.Backward(up) {
		f.addSession(s)
	}
	if err := f.addRuns(runs); err != nil {
		return nil, err
	}
	if target == nil {
		target = func() *member { return f.of[q.Session] }
	}
	return target, nil
}

// session folds one session, nil when none of its turns is stored.
func (f *family) session(key obsdb.SessionKey) (*session, error) {
	if s, ok := f.folded[key]; ok || key.IsZero() {
		return s, nil
	}
	ss, err := read(f.ctx, f.src, []obsdb.SessionKey{key}, scope{}, f.now)
	if err != nil {
		return nil, err
	}
	f.folded[key] = nil
	if len(ss) > 0 {
		f.folded[key] = ss[0]
	}
	return f.folded[key], nil
}

func (s *session) has(run string) bool {
	return slices.ContainsFunc(s.turns, func(t *turn) bool {
		return slices.ContainsFunc(t.Runs, func(r obsdb.RunRow) bool { return r.ID == run }) ||
			slices.ContainsFunc(t.nested, func(n obsdb.NestedRun) bool { return n.ID == run })
	})
}

// descend adds what the nodes started, level by level, until there are
// more than are answered.
func (f *family) descend() error {
	for reads := 0; len(f.next) > 0; reads++ {
		if f.nodes > obsdb.MaxFamily || reads == familyReads {
			f.more = true
			return nil
		}
		next := f.next
		f.next = nil
		var parents []obsdb.SessionKey
		for _, m := range next {
			if m.s != nil {
				parents = append(parents, m.Session)
			}
		}
		if len(parents) > 0 {
			seen, err := f.src.SessionKeys(f.ctx, obsdb.SessionQuery{Parents: parents})
			if err != nil {
				return err
			}
			seen = slices.DeleteFunc(seen, func(s obsdb.SessionSeen) bool { return f.of[s.SessionKey] != nil })
			slices.SortFunc(seen, func(a, b obsdb.SessionSeen) int {
				return cmp.Or(a.LastSeen.Compare(b.LastSeen), a.Compare(b.SessionKey))
			})
			if len(seen) > obsdb.MaxFamily {
				seen, f.more = seen[:obsdb.MaxFamily], true
			}
			ss, err := read(f.ctx, f.src, keysOf(seen), scope{}, f.now)
			if err != nil {
				return err
			}
			for _, s := range ss {
				f.addSession(s)
			}
		}
		started, err := f.started(next)
		if err != nil {
			return err
		}
		if err := f.addRuns(started); err != nil {
			return err
		}
	}
	return nil
}

// started are the runs the nodes' own started, or that went on from one
// of them, and that no session's rows hold already.
func (f *family) started(ms []*member) ([]obsdb.RunRow, error) {
	var ids []string
	for _, m := range ms {
		for _, r := range m.Runs {
			ids = append(ids, r.ID)
		}
		for _, t := range m.Turns {
			for _, r := range t.Runs {
				// A step of a weft session ran no call itself: what its
				// calls start names them, and is in the session's rows.
				if r.StoppedBy != callsReturned && (r.Steps > 1 || r.StoppedBy != finalAnswer) {
					ids = append(ids, r.ID)
				}
			}
		}
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return f.asked[id] })
	if len(ids) == 0 {
		return nil, nil
	}
	for _, id := range ids {
		f.asked[id] = true
	}
	rows, err := f.src.Started(f.ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r obsdb.RunRow) bool { return f.at[r.ID] != nil }), nil
}

func pointers(rows []obsdb.RunRow) []*obsdb.RunRow {
	out := make([]*obsdb.RunRow, len(rows))
	for i := range rows {
		out[i] = &rows[i]
	}
	return out
}

func (f *family) add(m *member) {
	f.nodes++
	f.next = append(f.next, m)
}

func (f *family) addSession(s *session) {
	k := s.row.Key()
	m := &member{s: s, key: "s" + k.String()}
	m.Session, m.Agent, m.Status, m.Started = k, s.row.Agent, s.row.Status, s.row.FirstSeen
	switch s.row.Status {
	case obsdb.TurnSucceeded, obsdb.TurnFailed, obsdb.TurnCancelled, obsdb.TurnEnded, obsdb.TurnInterrupted, obsdb.TurnDropped:
		m.Finished = &s.row.LastSeen
	}
	f.add(m)
	f.of[k] = m
	var nested []obsdb.RunRow
	steps := map[string]int{}
	for _, t := range s.turns {
		for _, n := range t.nested {
			if f.at[n.ID] == nil {
				nested, steps[n.ID] = append(nested, n.RunRow), n.Step
			}
		}
		for _, r := range t.Runs {
			f.at[r.ID] = m
		}
		m.Turns = append(m.Turns, t.Turn)
	}
	if p := f.of[s.row.Parent()]; p != nil {
		f.under(p, m)
		m.From = p.s.calling(s)
	}
	f.addNested(nested, steps)
}

// addRuns adds runs that are in no session's rows here.
func (f *family) addRuns(rows []obsdb.RunRow) error {
	if err := Spend(f.ctx, f.src, pointers(rows)); err != nil {
		return err
	}
	f.addNested(rows, nil)
	return nil
}

// addNested makes nodes of runs: one of a run and those that went on from
// it. steps are the turn's steps that started them.
func (f *family) addNested(rows []obsdb.RunRow, steps map[string]int) {
	at := make(map[string]obsdb.RunRow, len(rows))
	for _, r := range rows {
		at[r.ID] = r
		if r.ParentRunID != "" {
			f.kids[r.ParentRunID] = append(f.kids[r.ParentRunID], r)
		}
	}
	var made []*member
	var add func(r obsdb.RunRow)
	add = func(r obsdb.RunRow) {
		if _, ok := at[r.ID]; !ok {
			return
		}
		delete(at, r.ID)
		if by, ok := at[r.ResumedFrom]; ok {
			add(by)
		}
		m := f.at[r.ResumedFrom]
		if m == nil || m.s != nil {
			m = &member{key: "r" + r.ID}
			m.Agent, m.Started = r.Agent, r.Started
			made = append(made, m)
			f.add(m)
		} else if !slices.Contains(f.next, m) {
			f.next = append(f.next, m)
		}
		m.Runs, f.at[r.ID] = append(m.Runs, r), m
	}
	for _, r := range rows {
		add(r)
	}
	for _, m := range made {
		first := m.Runs[0]
		if p := f.at[linkOf(first)]; p != nil && p != m {
			step, ok := steps[first.ID]
			if !ok {
				step = -1
			}
			f.under(p, m)
			m.From = p.startedBy(first, step)
		}
	}
}

func (f *family) under(p, m *member) {
	for up := p; up != nil; up = up.parent {
		if up == m {
			return // records that name each other
		}
	}
	m.parent, p.kids = p, append(p.kids, m)
}

// spent is what the node's own runs spent, a child's apart.
func (f *family) spent(m *member) obsdb.Bill {
	var bill []obsdb.BillPart
	for _, r := range m.Runs {
		bill = append(bill, obsdb.BillOf(r, f.kids[r.ID])...)
	}
	if m.s != nil {
		for _, t := range m.s.turns {
			stored := map[string]bool{}
			for _, r := range t.Runs {
				stored[r.ID] = true
				bill = append(bill, obsdb.BillOf(r, f.kids[r.ID])...)
			}
			for _, r := range t.ledger {
				if !stored[r.ID] {
					bill = append(bill, unseenPart(r)...)
				}
			}
		}
	}
	return obsdb.SumBill(bill)
}

// calling is the call of s that started the session child. The record of
// it names the turn; the step is the one that was answered last before
// it.
func (s *session) calling(child *session) *obsdb.FamilyCall {
	out := &obsdb.FamilyCall{Turn: child.row.ParentTurnKey, Step: -1}
	for _, t := range s.turns {
		made, _ := helpersOf(t.events)
		for _, h := range made {
			if h.child != child.row.Key() {
				continue
			}
			out.Turn, out.Call = t.Key, h.call
			for _, r := range t.asking() {
				if !r.Started.After(h.at) {
					out.Run, out.Step = r, r.FirstStep
				}
			}
			out.Next = t.after(out.Step)
			return out
		}
	}
	return out
}

// after is the run of the turn's next step.
func (t *turn) after(step int) string {
	i := slices.IndexFunc(t.Runs, func(r obsdb.RunRow) bool { return r.FirstStep == step+1 && r.ResumedFrom == "" })
	if step < 0 || i < 0 {
		return ""
	}
	return t.Runs[i].ID
}

// startedBy is the call of the node that started run r; step is the
// turn's, -1 unknown.
func (m *member) startedBy(r obsdb.RunRow, step int) *obsdb.FamilyCall {
	by, out := linkOf(r), &obsdb.FamilyCall{Step: step}
	runs, first := m.Runs, 0
	if m.s != nil {
		for _, t := range m.s.turns {
			if slices.ContainsFunc(t.Runs, func(r obsdb.RunRow) bool { return r.ID == by }) {
				runs, out.Turn = t.Runs, t.Key
				defer func() {
					if out.Run.StoppedBy == callsReturned {
						out.Next = t.after(out.Step)
					}
				}()
			}
		}
	}
	i := slices.IndexFunc(runs, func(r obsdb.RunRow) bool { return r.ID == by })
	out.Run = runs[i]
	rest, ok := strings.CutPrefix(r.ID, by+"/") // <parent>/<step>/<call>
	if !ok || step >= 0 {
		return out
	}
	at, call, _ := strings.Cut(rest, "/")
	n, err := strconv.Atoi(at)
	switch before := slices.IndexFunc(runs, func(r obsdb.RunRow) bool { return r.ID == out.Run.ResumedFrom }); {
	case err == nil:
	case at == "resume" && before >= 0: // the last step of the run before asked for the call
		out.Run = runs[before]
		n = max(out.Run.AnsweredSteps-1, 0)
	default:
		return out
	}
	if m.s != nil {
		first = max(out.Run.FirstStep, 0)
	}
	out.Step, out.Call = first+n, call
	return out
}

// pick is at most obsdb.MaxFamily of the nodes: those from the first to
// target, then the nearest to the first.
func (f *family) pick(target *member) map[*member]bool {
	picked := map[*member]bool{}
	top := target
	for m := target; m != nil; m = m.parent {
		picked[m], top = true, m
	}
	seen := 0
	for level := []*member{top}; len(level) > 0; {
		var next []*member
		for _, m := range level {
			seen++
			if len(picked) < obsdb.MaxFamily && (m.parent == nil || picked[m.parent]) {
				picked[m] = true
			}
			slices.SortFunc(m.kids, func(a, b *member) int {
				return cmp.Or(a.Started.Compare(b.Started), strings.Compare(a.key, b.key))
			})
			next = append(next, m.kids...)
		}
		level = next
	}
	f.more = f.more || seen > len(picked)
	return picked
}

// fill reads what the picked nodes say of themselves.
func (f *family) fill(picked map[*member]bool) error {
	ms := slices.Collect(maps.Keys(picked))
	// A node on the last level read may hold a child's usage.
	rows, err := f.started(ms)
	if err != nil {
		return err
	}
	f.more = f.more || len(rows) > 0
	for _, r := range rows {
		f.kids[r.ParentRunID] = append(f.kids[r.ParentRunID], r)
	}
	var whole, all []*obsdb.RunRow
	var ss []*session
	var first []string
	for _, m := range ms {
		m.Bill = f.spent(m)
		if m.s != nil {
			ss = append(ss, m.s)
			for i := range m.Turns {
				all = append(all, pointers(m.Turns[i].Runs)...)
			}
		} else {
			first = append(first, m.Runs[0].ID)
			whole = append(whole, pointers(m.Runs)...)
		}
		if m.From != nil && m.From.Run.ID != "" {
			whole = append(whole, &m.From.Run)
		}
	}
	if err := fill(f.ctx, f.src, whole, append(all, whole...)); err != nil {
		return err
	}
	prompts := map[string]string{}
	if len(first) > 0 {
		if prompts, err = f.src.Prompts(f.ctx, first); err != nil {
			return err
		}
	}
	opened, err := opening(f.ctx, f.src, ss)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.s != nil {
			m.Prompt = opened[m.s.opened]
			continue
		}
		r := m.Runs[0]
		m.Prompt = prompts[r.ID]
		if m.From != nil {
			m.From.Call = cmp.Or(r.ParentCallID, r.CallerCallID, m.From.Call)
		}
	}
	return nil
}

// answer is the picked nodes depth first.
func (f *family) answer(picked map[*member]bool) obsdb.Family {
	out := obsdb.Family{More: f.more}
	var add func(m *member, parent int)
	add = func(m *member, parent int) {
		m.Parent = parent
		if parent < 0 {
			m.From = nil
		}
		at := len(out.Nodes)
		out.Nodes = append(out.Nodes, m.FamilyNode)
		for _, k := range m.kids {
			if picked[k] {
				add(k, at)
			}
		}
	}
	for m := range picked {
		if m.parent == nil {
			add(m, -1)
		}
	}
	return out
}
