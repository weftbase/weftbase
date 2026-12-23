package turns

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// Source is what a store reads for DB.Sessions, Session, Turns and Turn.
type Source interface {
	LinkSource
	// SessionKeys are the sessions with an own run that q's Agent,
	// PublicID, Parents, Keys, Namespace, IDPrefix, Meta, Compacted and
	// Lineage keep, in any order, each with when one of those runs was
	// last heard of.
	SessionKeys(ctx context.Context, q obsdb.SessionQuery) ([]obsdb.SessionSeen, error)
	// OutputRuns are those of ids whose agent answers by calling its
	// output tool (weft.output.type).
	OutputRuns(ctx context.Context, ids []string) ([]string, error)
	// Facts are the rows the sessions are folded from.
	Facts(ctx context.Context, keys []obsdb.SessionKey) (Facts, error)
	// Events are the sessions' events of the kinds.
	Events(ctx context.Context, keys []obsdb.SessionKey, kinds []string) ([]obsdb.SessionEvent, error)
	// SessionsWith are the sessions with an event of one of the kinds.
	SessionsWith(ctx context.Context, kinds []string) ([]obsdb.SessionKey, error)
	// Prompts are the whole prompts of the runs that have one.
	Prompts(ctx context.Context, runs []string) (map[string]string, error)
	// Transcripts is DB.Transcripts.
	Transcripts(ctx context.Context, runs, inputs []string) (map[string][]obsdb.TranscriptBatch, error)
	// Rows are the runs whole, their links as recorded.
	Rows(ctx context.Context, ids []string) ([]obsdb.RunRow, error)
}

// foldChunk is how many sessions a filter over what turns say folds at
// a time.
const foldChunk = 1000

// Sessions is DB.Sessions. What a run's row says filters in the store;
// what the turns say (Awaiting, Failed, Cancelled, Status) and the text
// filter Q are read off the folded sessions, so such a list reads every
// session the rest of the query keeps.
func Sessions(ctx context.Context, src Source, q obsdb.SessionQuery, now time.Time) (obsdb.SessionPage, error) {
	limit := obsdb.LimitOf(q.Limit)
	sc := scope{q.PublicID, q.Meta}
	var page obsdb.SessionPage
	all, err := listed(ctx, src, q, now)
	if err != nil {
		return page, err
	}
	folds := q.Q != "" || q.Awaiting || q.Failed || q.Cancelled || q.Status != ""
	if !folds {
		page.Total = len(all)
		all = slices.DeleteFunc(all, func(s obsdb.SessionSeen) bool { return !past(s, q) })
		n := min(limit, len(all))
		for n > 0 && n < min(len(all), limit+obsdb.MaxTies) && all[n].LastSeen.Equal(all[limit-1].LastSeen) {
			n++
		}
		all = all[:n]
	}
	var found []*session
	var seen []obsdb.SessionSeen // found's places in the list
	for chunk := range slices.Chunk(all, foldChunk) {
		ss, err := read(ctx, src, keysOf(chunk), sc, now)
		if err != nil {
			return page, err
		}
		if folds {
			if ss, err = matching(ctx, src, ss, q); err != nil {
				return page, err
			}
			page.Total += len(ss)
		}
		at := make(map[obsdb.SessionKey]obsdb.SessionSeen, len(chunk))
		for _, s := range chunk {
			at[s.SessionKey] = s
		}
		for _, s := range ss {
			place := at[s.row.Key()]
			if !folds || past(place, q) && (len(found) < limit ||
				len(found) < limit+obsdb.MaxTies && place.LastSeen.Equal(seen[limit-1].LastSeen)) {
				found, seen = append(found, s), append(seen, place)
			}
		}
	}
	if err := head(ctx, src, found); err != nil {
		return page, err
	}
	for _, s := range found {
		page.Sessions = append(page.Sessions, s.row)
	}
	if n := len(seen); n >= limit {
		end := seen[n-1]
		page.NextBefore, page.NextBeforeKey = &end.LastSeen, end.SessionKey
	}
	return page, nil
}

// listed are the sessions the filters q names a run by keep, last seen
// first, ties by key descending: the store's and, under a ledger, those
// it alone knows of.
func listed(ctx context.Context, src Source, q obsdb.SessionQuery, now time.Time) ([]obsdb.SessionSeen, error) {
	all, err := src.SessionKeys(ctx, q)
	if err != nil {
		return nil, err
	}
	if led := obsdb.LedgerOf(ctx); led != nil && (q.Namespace == nil || *q.Namespace == "") {
		meta := q.Meta
		if q.PublicID != "" {
			meta = maps.Clone(q.Meta)
			if meta == nil {
				meta = map[string]string{}
			}
			meta[metaPublicID] = q.PublicID
		}
		held, err := led.Sessions(ctx, obsdb.LedgerQuery{Agent: q.Agent, Meta: meta})
		if err != nil {
			return nil, err
		}
		at := make(map[obsdb.SessionKey]int, len(all))
		for i, s := range all {
			at[s.SessionKey] = i
		}
		var unseen []obsdb.SessionSeen
		for _, h := range held {
			if i, ok := at[h.SessionKey]; ok {
				all[i].LastSeen = latest(all[i].LastSeen, h.LastSeen)
			} else if strings.HasPrefix(h.ID, q.IDPrefix) && (len(q.Keys) == 0 || slices.Contains(q.Keys, h.SessionKey)) {
				unseen = append(unseen, h)
			}
		}
		switch {
		case len(q.Parents) > 0 || q.Compacted || q.Lineage != "":
			// Facts of a stored run or marker, all.
		case q.Agent != "" || len(meta) > 0:
			// The store may hold the session and have left it out.
			for chunk := range slices.Chunk(unseen, foldChunk) {
				ss, err := read(ctx, src, keysOf(chunk), scope{q.PublicID, q.Meta}, now)
				if err != nil {
					return nil, err
				}
				for _, s := range ss {
					if q.Agent == "" || s.row.Agent == q.Agent {
						all = append(all, obsdb.SessionSeen{SessionKey: s.row.Key(), LastSeen: s.row.LastSeen})
					}
				}
			}
		default:
			all = append(all, unseen...)
		}
	}
	all = slices.DeleteFunc(all, func(s obsdb.SessionSeen) bool { return s.LastSeen.Before(q.Since) })
	slices.SortFunc(all, func(a, b obsdb.SessionSeen) int {
		return cmp.Or(b.LastSeen.Compare(a.LastSeen), b.Compare(a.SessionKey))
	})
	return all, nil
}

func keysOf(ss []obsdb.SessionSeen) []obsdb.SessionKey {
	out := make([]obsdb.SessionKey, len(ss))
	for i, s := range ss {
		out[i] = s.SessionKey
	}
	return out
}

// past is whether s comes after q's cursor.
func past(s obsdb.SessionSeen, q obsdb.SessionQuery) bool {
	if q.Before.IsZero() || s.LastSeen.Before(q.Before) {
		return true
	}
	return !q.BeforeKey.IsZero() && s.LastSeen.Equal(q.Before) && s.Compare(q.BeforeKey) < 0
}

// matching keeps the sessions q's filters over the folded row and the
// first prompt keep.
func matching(ctx context.Context, src Source, ss []*session, q obsdb.SessionQuery) ([]*session, error) {
	ss = slices.DeleteFunc(ss, func(s *session) bool {
		return q.Awaiting && s.row.Waiting == nil || q.Failed && s.row.FailedTurns == 0 ||
			q.Cancelled && s.row.CancelledTurns == 0 || q.Status != "" && s.row.Status != q.Status
	})
	terms := strings.Fields(strings.ToLower(q.Q))
	if len(terms) == 0 || len(ss) == 0 {
		return ss, nil
	}
	prompts, err := opening(ctx, src, ss)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ss, func(s *session) bool {
		text := strings.ToLower(strings.Join([]string{s.row.Title, prompts[s.opened], s.row.ID, s.row.PublicID, s.row.Agent}, "\n"))
		return slices.ContainsFunc(terms, func(t string) bool { return !strings.Contains(text, t) })
	}), nil
}

// opening are the prompts the sessions opened with, by the run that had
// it.
func opening(ctx context.Context, src Source, ss []*session) (map[string]string, error) {
	var stored, held []string
	for _, s := range ss {
		switch {
		case s.opened == "":
		case s.first != nil && s.first.ID == s.opened:
			stored = append(stored, s.opened)
		default:
			held = append(held, s.opened)
		}
	}
	out := map[string]string{}
	if len(stored) > 0 {
		p, err := src.Prompts(ctx, stored)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, p)
	}
	if len(held) > 0 {
		p, err := obsdb.LedgerOf(ctx).Prompts(ctx, held)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, p)
	}
	return out, nil
}

// read folds the sessions of keys that are there, in their order, with
// what the helper sessions they wait for say. A helper has none of its
// own.
func read(ctx context.Context, src Source, keys []obsdb.SessionKey, sc scope, now time.Time) ([]*session, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	f, err := src.Facts(ctx, keys)
	if err != nil {
		return nil, err
	}
	var children []obsdb.SessionKey
	for _, h := range openHelpers(f.Events) {
		children = append(children, h.child)
	}
	if len(children) > 0 {
		cf, err := src.Facts(ctx, children)
		if err != nil {
			return nil, err
		}
		folded, err := readFacts(ctx, src, children, cf, scope{}, now)
		if err != nil {
			return nil, err
		}
		f.Children = make(map[obsdb.SessionKey]*session, len(folded))
		for _, s := range folded {
			f.Children[s.row.Key()] = s
		}
	}
	if f.HelperEvents, err = helperEvents(ctx, src, f.Events); err != nil {
		return nil, err
	}
	return readFacts(ctx, src, keys, f, sc, now)
}

// helperEvents reads the approvals and the helper calls of the sessions
// events started, level by level.
func helperEvents(ctx context.Context, src Source, events []obsdb.SessionEvent) (map[obsdb.SessionKey][]obsdb.SessionEvent, error) {
	out := map[obsdb.SessionKey][]obsdb.SessionEvent{}
	for {
		var next []obsdb.SessionKey
		for _, k := range startedBy(events, nil) {
			if _, ok := out[k]; !ok {
				next, out[k] = append(next, k), nil
			}
		}
		if len(next) == 0 {
			return out, nil
		}
		var err error
		if events, err = src.Events(ctx, next, waitKinds); err != nil {
			return nil, err
		}
		slices.SortStableFunc(events, func(a, b obsdb.SessionEvent) int { return a.Time.Compare(b.Time) })
		for _, e := range events {
			out[e.Session] = append(out[e.Session], e)
		}
	}
}

// waitKinds say when a session waited for a person, and which sessions
// it started.
var waitKinds = []string{"approval.request", "approval.decision", helperCall}

func readFacts(ctx context.Context, src Source, keys []obsdb.SessionKey, f Facts, sc scope, now time.Time) (_ []*session, err error) {
	if f.Answered, err = answered(ctx, src, f.Runs); err != nil {
		return nil, err
	}
	if led := obsdb.LedgerOf(ctx); led != nil {
		var ids []string
		for _, k := range keys {
			if k.Namespace == "" {
				ids = append(ids, k.ID)
			}
		}
		if len(ids) > 0 {
			if f.Ledger, err = led.Runs(ctx, ids); err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(fold(keys, f, sc, now), func(s *session) bool { return s == nil }), nil
}

// outputTool is the tool core.Output registers: a turn ends on a call
// of it that is recorded without an error, and goes on after any other.
const outputTool = "submit_output"

// answered are the runs, among each turn's last, that called their
// agent's output tool and were not refused: their answer is the call.
func answered(ctx context.Context, src Source, runs []obsdb.RunRow) (map[string]bool, error) {
	last := map[string]obsdb.RunRow{} // by trace
	for _, r := range runs {
		if _, ok := keyOf(r); !ok || r.Steps == 0 {
			continue
		}
		if by, ok := last[r.TraceID]; !ok || r.FirstStep > by.FirstStep || r.FirstStep == by.FirstStep && byStart(r, by) > 0 {
			last[r.TraceID] = r
		}
	}
	var ids []string
	for _, r := range last {
		if r.StoppedBy == callsReturned {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	ids, err := src.OutputRuns(ctx, ids)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	typed := make(map[string]bool, len(ids))
	for _, id := range ids {
		typed[id] = true
	}
	var traces []string
	for trace, r := range last {
		if typed[r.ID] {
			traces = append(traces, trace)
		}
	}
	calls, err := src.TraceCalls(ctx, traces)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range calls {
		if r := last[c.TraceID]; c.Tool == outputTool && !c.Failed && c.Step == r.FirstStep {
			out[r.ID] = true
		}
	}
	return out, nil
}

// head sets what the rows take from each session's first run.
func head(ctx context.Context, src Source, ss []*session) error {
	var rows []*obsdb.RunRow
	var held []*session // opened by a run only the ledger holds
	for _, s := range ss {
		if s.first != nil {
			rows = append(rows, s.first)
		}
		if s.opened != "" && (s.first == nil || s.first.ID != s.opened) {
			held = append(held, s)
		}
	}
	if err := fill(ctx, src, rows); err != nil {
		return err
	}
	for _, s := range ss {
		if s.first != nil && s.first.ID == s.opened {
			s.row.FirstPrompt = s.first.PromptPreview
			s.row.ContentOff = obsdb.SessionContentOff(*s.first)
		}
	}
	prompts, err := opening(ctx, src, held)
	for _, s := range held {
		s.row.FirstPrompt = obsdb.PromptPreview(prompts[s.opened])
	}
	return err
}

func one(ctx context.Context, src Source, key obsdb.SessionKey, now time.Time) (*session, error) {
	ss, err := read(ctx, src, []obsdb.SessionKey{key}, scope{}, now)
	if err != nil {
		return nil, err
	}
	if len(ss) == 0 {
		return nil, fmt.Errorf("%w: session %s", obsdb.ErrNotFound, key)
	}
	return ss[0], nil
}

// Session is DB.Session.
func Session(ctx context.Context, src Source, key obsdb.SessionKey, now time.Time) (obsdb.SessionRow, error) {
	s, err := one(ctx, src, key, now)
	if err != nil {
		return obsdb.SessionRow{}, err
	}
	if err := head(ctx, src, []*session{s}); err != nil {
		return obsdb.SessionRow{}, err
	}
	return s.row, nil
}

// Turns is DB.Turns.
func Turns(ctx context.Context, src Source, q obsdb.TurnQuery, now time.Time) (obsdb.TurnPage, error) {
	s, err := one(ctx, src, q.Session, now)
	if err != nil {
		return obsdb.TurnPage{}, err
	}
	total, limit := len(s.turns), obsdb.LimitOf(q.Limit)
	from := min(max(q.Offset, 0), total)
	if q.Newest {
		from = max(total-limit, 0)
	}
	ts := s.turns[from:min(from+limit, total)]
	if err := fillTurns(ctx, src, ts); err != nil {
		return obsdb.TurnPage{}, err
	}
	page := obsdb.TurnPage{Turns: make([]obsdb.Turn, len(ts)), Offset: from, Total: total}
	for i, t := range ts {
		page.Turns[i] = t.Turn
	}
	return page, nil
}

// Turn is DB.Turn.
func Turn(ctx context.Context, src Source, key obsdb.SessionKey, id string, now time.Time) (obsdb.TurnDetail, error) {
	s, err := one(ctx, src, key, now)
	if err != nil {
		return obsdb.TurnDetail{}, err
	}
	i := slices.IndexFunc(s.turns, func(t *turn) bool { return t.Key == id })
	if i < 0 {
		i = slices.IndexFunc(s.turns, func(t *turn) bool {
			return slices.ContainsFunc(t.ledger, func(r obsdb.LedgerRun) bool { return r.ID == id })
		})
	}
	if i < 0 {
		return obsdb.TurnDetail{}, fmt.Errorf("%w: turn %s of session %s", obsdb.ErrNotFound, id, key)
	}
	t := s.turns[i]
	if err := fillTurns(ctx, src, []*turn{t}); err != nil {
		return obsdb.TurnDetail{}, err
	}
	out := obsdb.TurnDetail{Turn: t.Turn, Steps: t.steps(), Nested: t.nested}
	for _, e := range t.events {
		if e.Kind != obsdb.RecordCompaction {
			continue
		}
		c, err := Marker(e.Body)
		if err != nil {
			return obsdb.TurnDetail{}, err
		}
		out.Compactions = append(out.Compactions, c)
	}
	return out, nil
}

// Marker is a session's compaction marker, from its body.
func Marker(body []byte) (obsdb.Compaction, error) {
	c, _, err := obsdb.CompactionOf(obsdb.RecordCompaction, -1, -1, nil, body)
	return c, err
}

func fillTurns(ctx context.Context, src Source, ts []*turn) error {
	var rows []*obsdb.RunRow
	for _, t := range ts {
		for i := range t.Runs {
			rows = append(rows, &t.Runs[i])
		}
		for i := range t.nested {
			rows = append(rows, &t.nested[i].RunRow)
		}
	}
	if err := fill(ctx, src, rows); err != nil {
		return err
	}
	return placeApprovals(ctx, src, ts)
}

// fill reads the rows whole; their place in the turn and their links
// stay as folded. One deleted since keeps what it has.
func fill(ctx context.Context, src Source, rows []*obsdb.RunRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	whole, err := src.Rows(ctx, ids)
	if err != nil {
		return err
	}
	ptrs := make([]*obsdb.RunRow, len(whole))
	for i := range whole {
		ptrs[i] = &whole[i]
	}
	if err := CallProblems(ctx, src, ptrs); err != nil {
		return err
	}
	byID := make(map[string]obsdb.RunRow, len(whole))
	for _, r := range whole {
		byID[r.ID] = r
	}
	for _, r := range rows {
		if w, ok := byID[r.ID]; ok {
			w.FirstStep, w.ParentRunID, w.CallerRunID = r.FirstStep, r.ParentRunID, r.CallerRunID
			*r = w
		}
	}
	return nil
}
