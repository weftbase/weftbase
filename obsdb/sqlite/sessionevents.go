package sqlite

import (
	"context"
	"encoding/json"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// SessionEvents pages a session's thread records and compaction markers
// from the session_events index (obsdb.SessionEventReader): one session (its public id's under q.PublicID) in (time, run,
// kind, body) order — the ClickHouse reader's order, body the tie-break
// two records of one time, run and kind need — session_events_time
// serving both the count and the page.
func (d *DB) SessionEvents(ctx context.Context, q obsdb.SessionEventQuery) (_ obsdb.SessionEventPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.SessionEventPage{}, err
	}
	defer d.closedErr(&err)
	page := obsdb.SessionEventPage{Events: []obsdb.SessionEvent{}}
	if q.Session.IsZero() {
		return page, nil
	}
	where := `namespace = ? AND session_id = ? AND (? = '' OR public_id = ?)`
	args := []any{q.Session.Namespace, q.Session.ID, q.PublicID, q.PublicID}
	if len(q.TurnKeys) > 0 {
		where += ` AND turn_key IN (` + marks(len(q.TurnKeys)) + `) AND turn_key <> ''`
		args = append(args, anys(q.TurnKeys)...)
	}
	if len(q.Kinds) > 0 {
		in, kindArgs := eventKindIn(q.Kinds)
		where += ` AND ` + in
		args = append(args, kindArgs...)
	}
	if err := d.reads.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_events WHERE `+where, args...).Scan(&page.Total); err != nil {
		return obsdb.SessionEventPage{}, err
	}
	page.Events, err = querySessionEvents(ctx, d.reads, where+` ORDER BY time_ns, run_id, kind, body LIMIT ? OFFSET ?`,
		append(args, q.PageLimit(), max(q.Offset, 0))...)
	return page, err
}

// eventKindIn is an event being of one of the kinds:
// obsdb.SessionEventKind's rule over the stored name (the writer stores
// the derived one, obsdb.SessionEventName).
func eventKindIn(kinds []string) (string, []any) {
	return `(CASE WHEN kind = 'compaction' THEN 'compaction'
		WHEN substr(event_name, 1, 12) = 'weft.thread.' THEN substr(event_name, 13)
		ELSE event_name END) IN (` + marks(len(kinds)) + `)`, anys(kinds)
}

func querySessionEvents(ctx context.Context, q queryer, where string, args ...any) ([]obsdb.SessionEvent, error) {
	rs, err := q.QueryContext(ctx, `SELECT namespace, session_id, run_id, turn_key, turn, kind, event_name, public_id, content, time_ns, body
		FROM session_events WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := []obsdb.SessionEvent{}
	for rs.Next() {
		var e obsdb.SessionEvent
		var ns int64
		var body string
		if err := rs.Scan(&e.Session.Namespace, &e.Session.ID, &e.RunID, &e.TurnKey, &e.Turn, &e.Kind, &e.Name, &e.PublicID, &e.Content, &ns, &body); err != nil {
			return nil, err
		}
		e.Time = time.Unix(0, ns).UTC()
		e.Body = json.RawMessage(body)
		out = append(out, e)
	}
	return out, rs.Err()
}
