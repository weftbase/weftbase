package turns

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// OpenWaits is DB.OpenWaits. The requests are read first, with what
// closes them: a session none of whose requests is open is not folded.
func OpenWaits(ctx context.Context, src Source, q obsdb.OpenWaitQuery, now time.Time) (obsdb.OpenWaitPage, error) {
	page := obsdb.OpenWaitPage{Waits: []obsdb.OpenWait{}}
	asked, err := unclosed(ctx, src, q.Tool, now)
	if err != nil {
		return page, err
	}
	for chunk := range slices.Chunk(asked, max(q.Limit, 1)) {
		var keys []obsdb.SessionKey
		for _, a := range chunk {
			if !slices.Contains(keys, a.Session) {
				keys = append(keys, a.Session)
			}
		}
		ss, err := read(ctx, src, keys, scope{}, now)
		if err != nil {
			return page, err
		}
		if err := head(ctx, src, ss); err != nil {
			return page, err
		}
		var ts []*turn
		of := map[obsdb.SessionKey]*session{}
		for _, s := range ss {
			// The ledger's own approvals are the waits of a run it holds.
			if t := s.turns[len(s.turns)-1]; t.LedgerRun == "" && (q.Agent == "" || t.Agent() == q.Agent) {
				of[s.row.Key()], ts = s, append(ts, t)
			}
		}
		if err := placeApprovals(ctx, src, ts); err != nil {
			return page, err
		}
		for _, c := range chunk {
			s := of[c.Session]
			if s == nil {
				continue
			}
			t := s.turns[len(s.turns)-1]
			i := slices.IndexFunc(t.Approvals, func(a obsdb.Approval) bool {
				return a.ID == c.ID && a.Subagent == "" && a.State == obsdb.ApprovalWaiting
			})
			if i < 0 {
				continue // the turn ended while it waited
			}
			if len(page.Waits) == q.Limit {
				page.More = true
				return page, nil
			}
			page.Waits = append(page.Waits, obsdb.OpenWait{Approval: t.Approvals[i], Turn: t.Key, Position: t.Position,
				Agent: t.Agent(), Service: s.row.Service})
		}
	}
	return page, nil
}

// ApprovalKinds are the events that open and close an approval.
var ApprovalKinds = []string{"approval.request", "approval.decision", "grant.use"}

// Never is AskingUntil of a request that does not expire.
const Never = math.MaxInt64

// AskingUntil is the Unix second by which every request that no record of
// the turn's closes has expired, 0 when each is closed.
func AskingUntil(key obsdb.SessionKey, events []obsdb.SessionEvent) int64 {
	slices.SortStableFunc(events, func(a, b obsdb.SessionEvent) int { return a.Time.Compare(b.Time) })
	var until int64
	for _, a := range approvals(key, events, nil) {
		switch {
		case a.State != obsdb.ApprovalWaiting:
		case a.Expires.IsZero():
			return Never
		default:
			until = max(until, a.Expires.Unix()+1)
		}
	}
	return until
}

// unclosed are the requests no record closed and that have not expired,
// the first to expire first.
func unclosed(ctx context.Context, src Source, tool string, now time.Time) ([]obsdb.Approval, error) {
	keys, err := src.SessionsAsking(ctx, now)
	if err != nil {
		return nil, err
	}
	type turnOf struct {
		session obsdb.SessionKey
		turn    string
	}
	var out []obsdb.Approval
	for chunk := range slices.Chunk(keys, foldChunk) {
		events, err := src.Events(ctx, chunk, ApprovalKinds)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(events, func(a, b obsdb.SessionEvent) int { return a.Time.Compare(b.Time) })
		of := map[turnOf][]obsdb.SessionEvent{}
		for _, e := range events {
			k := turnOf{e.Session, e.TurnKey}
			of[k] = append(of[k], e)
		}
		for k, es := range of {
			for _, a := range approvals(k.session, es, nil) {
				if a.State == obsdb.ApprovalWaiting && (a.Expires.IsZero() || now.Before(a.Expires)) && (tool == "" || a.Tool == tool) {
					out = append(out, a)
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b obsdb.Approval) int {
		if a.Expires.IsZero() != b.Expires.IsZero() {
			if a.Expires.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.Expires.Compare(b.Expires), a.Requested.Compare(b.Requested), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}
