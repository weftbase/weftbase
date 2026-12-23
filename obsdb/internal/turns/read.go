package turns

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// Source is what a store reads for DB.Sessions, Session, Turns and Turn.
type Source interface {
	LinkSource
	// SessionKeys are the sessions with an own run that q's Agent,
	// PublicID, Parents, Keys, Namespace, IDPrefix, Meta, Compacted,
	// Lineage and Since keep, last seen first, ties by key descending:
	// the first q.Limit past q's cursor with up to obsdb.MaxTies more
	// that share the last one's time, and how many there are in all,
	// cursor aside. q.Limit 0 is every one.
	SessionKeys(ctx context.Context, q obsdb.SessionQuery) (keys []obsdb.SessionKey, total int, err error)
	// Facts are the rows the sessions are folded from.
	Facts(ctx context.Context, keys []obsdb.SessionKey) (Facts, error)
	// Prompts are the whole prompts of the runs that have one.
	Prompts(ctx context.Context, runs []string) (map[string]string, error)
	// Rows are the runs whole, their links as recorded.
	Rows(ctx context.Context, ids []string) ([]obsdb.RunRow, error)
}

// foldChunk is how many sessions a filter over what turns say folds at
// a time.
const foldChunk = 1000

// Sessions is DB.Sessions. What a run's row says filters in the store;
// what the turns say (Awaiting, Failed, Status) and the text filter Q
// are read off the folded sessions, so such a list reads every session
// the rest of the query keeps.
func Sessions(ctx context.Context, src Source, q obsdb.SessionQuery, now time.Time) (obsdb.SessionPage, error) {
	limit := obsdb.LimitOf(q.Limit)
	sc := scope{q.PublicID, q.Meta}
	var page obsdb.SessionPage
	var found []*session
	if q.Q == "" && !q.Awaiting && !q.Failed && q.Status == "" {
		q.Limit = limit
		keys, total, err := src.SessionKeys(ctx, q)
		if err != nil {
			return page, err
		}
		if found, err = read(ctx, src, keys, sc, now); err != nil {
			return page, err
		}
		page.Total = total
	} else {
		all := q
		all.Limit, all.Before, all.BeforeKey = 0, time.Time{}, obsdb.SessionKey{}
		keys, _, err := src.SessionKeys(ctx, all)
		if err != nil {
			return page, err
		}
		for chunk := range slices.Chunk(keys, foldChunk) {
			ss, err := read(ctx, src, chunk, sc, now)
			if err != nil {
				return page, err
			}
			if ss, err = matching(ctx, src, ss, q); err != nil {
				return page, err
			}
			page.Total += len(ss)
			for _, s := range ss {
				if past(s.row, q) && (len(found) < limit ||
					len(found) < limit+obsdb.MaxTies && s.row.LastSeen.Equal(found[limit-1].row.LastSeen)) {
					found = append(found, s)
				}
			}
		}
	}
	if err := head(ctx, src, found); err != nil {
		return page, err
	}
	for _, s := range found {
		page.Sessions = append(page.Sessions, s.row)
	}
	if n := len(page.Sessions); n >= limit {
		end := page.Sessions[n-1]
		page.NextBefore, page.NextBeforeKey = &end.LastSeen, end.Key()
	}
	return page, nil
}

// past is whether row comes after q's cursor.
func past(row obsdb.SessionRow, q obsdb.SessionQuery) bool {
	if q.Before.IsZero() || row.LastSeen.Before(q.Before) {
		return true
	}
	return !q.BeforeKey.IsZero() && row.LastSeen.Equal(q.Before) && row.Key().Compare(q.BeforeKey) < 0
}

// matching keeps the sessions q's filters over the folded row and the
// first prompt keep.
func matching(ctx context.Context, src Source, ss []*session, q obsdb.SessionQuery) ([]*session, error) {
	ss = slices.DeleteFunc(ss, func(s *session) bool {
		return q.Awaiting && s.row.Waiting == nil || q.Failed && s.row.FailedTurns == 0 ||
			q.Status != "" && s.row.Status != q.Status
	})
	terms := strings.Fields(strings.ToLower(q.Q))
	if len(terms) == 0 || len(ss) == 0 {
		return ss, nil
	}
	ids := make([]string, len(ss))
	for i, s := range ss {
		ids[i] = s.first.ID
	}
	prompts, err := src.Prompts(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ss, func(s *session) bool {
		text := strings.ToLower(strings.Join([]string{s.row.Title, prompts[s.first.ID], s.row.ID, s.row.PublicID, s.row.Agent}, "\n"))
		return slices.ContainsFunc(terms, func(t string) bool { return !strings.Contains(text, t) })
	}), nil
}

// read folds the sessions of keys that are there, in their order.
func read(ctx context.Context, src Source, keys []obsdb.SessionKey, sc scope, now time.Time) ([]*session, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	f, err := src.Facts(ctx, keys)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(fold(keys, f, sc, now), func(s *session) bool { return s == nil }), nil
}

// head sets what the rows take from each session's first run.
func head(ctx context.Context, src Source, ss []*session) error {
	rows := make([]*obsdb.RunRow, len(ss))
	for i, s := range ss {
		rows[i] = s.first
	}
	if len(rows) == 0 {
		return nil
	}
	if err := fill(ctx, src, rows); err != nil {
		return err
	}
	for _, s := range ss {
		s.row.FirstPrompt = s.first.PromptPreview
		s.row.ContentOff = obsdb.SessionContentOff(*s.first)
	}
	return nil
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
	return fill(ctx, src, rows)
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
