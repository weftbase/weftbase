package clickhouse

import (
	"context"
	"encoding/json"

	"github.com/weftbase/weftbase/obsdb"
)

// SessionEvents pages a session's thread records and compaction markers
// from weft_session_events (obsdb.SessionEventReader):
// one session (its public id's under q.PublicID), FINAL and one row
// per (run, kind, BodyHash) so a retried batch's duplicate reads once, in (time, run, kind, body) order — the
// SQLite reader's order, body the tie-break two records of one time,
// run and kind need; the table's key (the session's first) makes the scan a
// range read of the session's prefix.
func (d *DB) SessionEvents(ctx context.Context, q obsdb.SessionEventQuery) (_ obsdb.SessionEventPage, err error) {
	if err := d.checkOpen(); err != nil {
		return obsdb.SessionEventPage{}, err
	}
	defer d.closedErr(&err)
	page := obsdb.SessionEventPage{Events: []obsdb.SessionEvent{}}
	if q.Session.IsZero() {
		return page, nil
	}
	where := `Namespace = ? AND SessionId = ? AND (? = '' OR PublicId = ?)`
	args := []any{q.Session.Namespace, q.Session.ID, q.PublicID, q.PublicID}
	if len(q.TurnKeys) > 0 {
		where += ` AND TurnKey IN (?)`
		args = append(args, q.TurnKeys)
	}
	if len(q.Kinds) > 0 {
		where += ` AND ` + eventKindIn
		args = append(args, q.Kinds)
	}
	one := eventsSQL(where)
	var total uint64
	if err := d.conn.QueryRow(ctx, `SELECT count() FROM (`+one+`)`, args...).Scan(&total); err != nil {
		return obsdb.SessionEventPage{}, err
	}
	page.Total = int(total)
	page.Events, err = d.scanEvents(ctx, `SELECT * FROM (`+one+`) ORDER BY Time, RunId, Kind, Body LIMIT ? OFFSET ?`,
		append(args, q.PageLimit(), max(q.Offset, 0))...)
	return page, err
}

// eventKindIn is an event being of one of the kinds:
// obsdb.SessionEventKind's rule over the read-time name
// (obsdb.SessionEventName: a stored EventName, else the body's kind for
// a thread record). One bind, the kinds.
const eventKindIn = eventKind + ` IN (?)`

const eventKind = `if(Kind = 'compaction', 'compaction',
	if(EventName != '', if(startsWith(EventName, 'weft.thread.'), substring(EventName, 13), EventName),
		if(Kind = 'thread', JSONExtractString(Body, 'kind'), '')))`

// eventsSQL is the events where keeps, one row per (run, kind, BodyHash)
// of a session — SQLite's key, whose position is the same identity
// (obsdb.DeriveRecord) — the earliest kept: a compaction marker re-sent
// at another time collapses as it does there (FINAL collapses only an
// identical key, time included).
func eventsSQL(where string) string {
	return `SELECT Namespace, SessionId, RunId, TurnKey, Turn, Kind, EventName, PublicId, Content, Time, Body FROM weft_session_events FINAL
		WHERE ` + where + `
		ORDER BY Time, Body LIMIT 1 BY Namespace, SessionId, RunId, Kind, BodyHash`
}

func (d *DB) queryEvents(ctx context.Context, where string, args ...any) ([]obsdb.SessionEvent, error) {
	return d.scanEvents(ctx, eventsSQL(where), args...)
}

func (d *DB) scanEvents(ctx context.Context, q string, args ...any) ([]obsdb.SessionEvent, error) {
	rs, err := d.conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rs.Close() }()
	out := []obsdb.SessionEvent{}
	for rs.Next() {
		var e obsdb.SessionEvent
		var turn int32
		var body string
		if err := rs.Scan(&e.Session.Namespace, &e.Session.ID, &e.RunID, &e.TurnKey, &turn, &e.Kind, &e.Name, &e.PublicID, &e.Content, &e.Time, &body); err != nil {
			return nil, err
		}
		e.Turn, e.Time = int(turn), e.Time.UTC()
		e.Body = json.RawMessage(body)
		e.Name = obsdb.SessionEventName(e.Kind, e.Name, e.Body)
		out = append(out, e)
	}
	return out, rs.Err()
}
