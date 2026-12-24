package v1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/weftbase/weftbase/obsdb"
)

// The conversation export:
//
//	GET /v1/sessions/{id}/export?format=jsonl
//
// A session as one JSON-lines download, read from obsdb's tables and
// nothing else (the run export's rule: data, never a write), streamed:
// each line goes out as it is read, so the server holds one turn's
// export at a time, never the file. The lines, in order:
//
//   - one "session" record, from the reads made before the first byte:
//     the format (weft.session.export/2), the session's id, public id,
//     agent, its turn count and its state-log marks (what the file can
//     hold, before either cap);
//   - every turn, oldest first: a "session_turn" record (its key, number,
//     status, the ids of its runs, none for a dropped message, and its
//     waits: the calls a decision was asked for and what came of them,
//     as the conversation has them, less the arguments), then
//     each of its runs' export, exactly as
//     GET /v1/runs/{id}/export?format=jsonl writes it (each run's lines
//     begin with its own "run" record) — at most sessionExportTurnCap
//     turns;
//   - the session's state log, one "session_mark" record per thread
//     record or compaction marker ({"record":"session_mark","mark":…},
//     the mark as the timeline serves it), in record-time order
//     (timelineMarkCap at most), when the database reads session
//     events;
//   - one "session_hole" record per hole: truncated (cause
//     response_cap) past the turn cap, the mark cap or the byte cap
//     (sessionExportByteCap, 64 MiB of every line before the holes —
//     the session line, the turns', the marks': a turn or mark line
//     that would pass it is not written, nor anything of its kind
//     after it); a
//     plain truncated hole when a read failed after the first byte (the
//     status was already sent: the lines before it are whole);
//     stripped, counted over the marks written; and not_recorded
//     naming obsdb.SessionEventReader when the database cannot read
//     the state log;
//   - one "session_end" record, last: turns_exported, marks_exported
//     and bytes (the lines before it). A file without it was cut in
//     transit.
//
// The turns come from one Turns read and their runs' children from
// one obsdb.TreeReader.ChildRuns read for them all (the per-run Run
// read only without a TreeReader), priced on one coster; each run's
// events, transcript, compactions, spans and requests are its own reads.
//
// jsonl is the only format: a session is many runs, and the per-run
// json and otlp exports stay the run page's.

// sessionExportVersion names the session export's line shape.
const sessionExportVersion = "weft.session.export/2"

// sessionExportTurnCap bounds the turns one session export reads.
var sessionExportTurnCap = 200

// sessionExportByteCap bounds the bytes of every line one session
// export writes before its holes — the session line, the turns' and the
// marks' lines: 64 MiB. The holes and the session_end line close the
// file past it. A variable for tests.
var sessionExportByteCap = 64 << 20

var sessionExportFormat = exportFormat{ext: "session.jsonl", contentType: "application/x-ndjson"}

// sessionStream writes the export's lines: the download headers before
// the first, the byte count after each.
type sessionStream struct {
	w       http.ResponseWriter
	r       *http.Request
	id      string
	started bool
	bytes   int
	err     error // the first write error: the client went away
}

func (st *sessionStream) start() {
	if st.started {
		return
	}
	st.started = true
	w := st.w
	w.Header().Set("Content-Type", sessionExportFormat.contentType)
	w.Header().Set("Content-Disposition", contentDisposition(st.id, sessionExportFormat))
	w.WriteHeader(http.StatusOK)
}

// line renders {"record": kind, …v's fields}.
func sessionLine(kind string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(b)+len(kind)+16)
	out = append(out, `{"record":`...)
	out = append(out, strconv.Quote(kind)...)
	if len(b) > 2 {
		out = append(out, ',')
		out = append(out, b[1:]...)
	} else {
		out = append(out, '}')
	}
	return append(out, '\n'), nil
}

func (st *sessionStream) write(b []byte) {
	st.start()
	if st.err != nil {
		return
	}
	if _, err := st.w.Write(b); err != nil {
		st.err = err
		return
	}
	st.bytes += len(b)
}

// fits is whether n more bytes stay within sessionExportByteCap.
func (st *sessionStream) fits(n int) bool { return st.bytes+n <= sessionExportByteCap }

// byteCapHole is the truncated hole the byte cap leaves, naming what of
// kind it stopped.
func byteCapHole(what string, left int) stepHole {
	return stepHole{Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
		Reason: fmt.Sprintf("the export reached its %d MiB cap: %d %s after it are not in this file — nothing was lost", sessionExportByteCap>>20, left, what),
		Fix:    "list the later turns: GET /v1/sessions/{id}/turns, and export their runs one by one: GET /v1/runs/{id}/export?format=jsonl; page the marks: GET /v1/sessions/{id}/entries",
		Count:  left}
}

// readFailedHole is the hole a read failing after the first byte
// leaves: the status was sent, so the file says it.
func readFailedHole(what string, err error) stepHole {
	return stepHole{Hole: string(obsdb.HoleTruncated),
		Reason: "a read failed mid-export (" + what + ": " + err.Error() + "): the lines before this one are whole, the rest are not in this file",
		Fix:    "export again"}
}

// serveSessionExport answers GET /v1/sessions/{id}/export?format=jsonl.
func (s *Server) serveSessionExport(w http.ResponseWriter, r *http.Request, id string) {
	if f := r.URL.Query().Get("format"); f != "" && f != "jsonl" {
		badRequest(w, r, "format must be jsonl: a session exports as JSON lines — its turns and their runs' exports, then its state log; a single run's json, otlp or wefttest export is GET /v1/runs/{id}/export")
		return
	}
	ctx := r.Context()
	key := sessionOf(r, id)
	row, err := s.db.Session(ctx, key)
	if err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	page, err := s.db.Turns(ctx, obsdb.TurnQuery{Session: key, Limit: sessionExportTurnCap})
	if err != nil {
		dbError(w, r, "session", id, err)
		return
	}
	// The state log's count before the first byte: it is the head's,
	// and a failure here is still an error status.
	er, hasMarks := s.db.(obsdb.SessionEventReader)
	visible := 0
	if hasMarks {
		first, err := er.SessionEvents(ctx, obsdb.SessionEventQuery{Session: key, Limit: 1})
		if err != nil {
			dbError(w, r, "session events", id, err)
			return
		}
		visible = first.Total
	}
	st := &sessionStream{w: w, r: r, id: id}
	head, err := sessionLine("session", struct {
		Format    string `json:"format"`
		SessionID string `json:"session_id"`
		Namespace string `json:"namespace,omitempty"`
		PublicID  string `json:"public_id,omitempty"`
		Agent     string `json:"agent"`
		Turns     int    `json:"turns"`
		Marks     int    `json:"marks"`
	}{sessionExportVersion, row.ID, row.Namespace, row.PublicID, row.Agent, page.Total, visible})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal", "export session "+id+": "+err.Error())
		return
	}
	if r.Method == http.MethodHead {
		st.start()
		return
	}
	st.write(head)

	var holes []stepHole
	if left := page.Total - len(page.Turns); left > 0 {
		holes = append(holes, stepHole{Hole: string(obsdb.HoleTruncated), Cause: string(obsdb.CauseResponseCap),
			Reason: fmt.Sprintf("the session has %d turns; this export carries the first %d — nothing was lost", page.Total, len(page.Turns)),
			Fix:    fmt.Sprintf("list the later turns: GET /v1/sessions/{id}/turns?offset=%d, and export their runs one by one: GET /v1/runs/{id}/export?format=jsonl", len(page.Turns)),
			Count:  left})
	}
	c, ctl := s.coster(ctx), s.control(r)
	runs, err := wholeRuns(ctx, s.db, runIDs(page.Turns))
	if err != nil {
		holes = append(holes, readFailedHole("runs", err))
	}
	kids, batched := exportTurnChildren(ctx, s.db, c, runs)
	exported, failed := 0, false
	for i, t := range page.Turns {
		b, err := s.exportTurn(ctx, ctl, c, t, runs, kids, batched)
		if st.err != nil {
			return // the client went away
		}
		if err != nil {
			holes = append(holes, readFailedHole("turn "+t.Key, err))
			failed = true
			break
		}
		if !st.fits(len(b)) {
			holes = append(holes, byteCapHole("turns", len(page.Turns)-i))
			if visible > 0 {
				holes = append(holes, byteCapHole("marks", visible))
			}
			failed = true // past the cap: no mark line either
			break
		}
		st.write(b)
		exported++
	}
	marks := 0
	switch {
	case hasMarks && !failed:
		read, stopped := 0, false
		var written []sessionEntry
		reader := s.marksOf(key, page.Turns)
	pages:
		for read < timelineMarkCap && read < visible {
			page, err := er.SessionEvents(ctx, obsdb.SessionEventQuery{Session: key, Offset: read,
				Limit: min(obsdb.MaxSessionEventLimit, timelineMarkCap-read)})
			if err != nil {
				holes = append(holes, readFailedHole("session events", err))
				stopped = true
				break
			}
			for j, e := range page.Events {
				m := reader.mark(ctx, e)
				if reader.err != nil {
					holes = append(holes, readFailedHole("session mark", reader.err))
					stopped = true
					break pages
				}
				// Wrapped: a mark has a "record" field of its own (thread |
				// compaction), the line's kind beside it.
				b, err := sessionLine("session_mark", struct {
					Mark sessionEntry `json:"mark"`
				}{m})
				if err != nil {
					holes = append(holes, readFailedHole("session mark", err))
					stopped = true
					break pages
				}
				if !st.fits(len(b)) {
					holes = append(holes, byteCapHole("marks", visible-read-j))
					stopped = true
					break pages
				}
				st.write(b)
				written = append(written, m)
			}
			read += len(page.Events)
			if len(page.Events) == 0 {
				break
			}
		}
		total := visible
		if stopped {
			total = len(written) // said already
		}
		marks = len(written)
		holes = append(holes, markHoles(written, total)...)
	case !hasMarks:
		holes = append(holes, stepHole{Hole: string(obsdb.HoleNotRecorded),
			Reason: "the session's state log is not in this export: " + offTimeline,
			Fix:    "serve weftbase over obsdb/sqlite or obsdb/clickhouse"})
	}
	for _, h := range holes {
		if b, err := sessionLine("session_hole", h); err == nil {
			st.write(b)
		}
	}
	end, err := sessionLine("session_end", struct {
		TurnsExported int `json:"turns_exported"`
		MarksExported int `json:"marks_exported"`
		Bytes         int `json:"bytes"`
	}{exported, marks, st.bytes})
	if err == nil {
		st.write(end)
	}
	if st.err != nil {
		slog.DebugContext(ctx, "weftbase: a session export's client went away", "session", id, "err", st.err)
	}
}

// exportTurn is one turn's lines: its own, then its runs' exports.
func (s *Server) exportTurn(ctx context.Context, ctl *control, c *coster, t obsdb.Turn, runs map[string]obsdb.RunRow, kids map[string][]obsdb.RunRow, batched bool) ([]byte, error) {
	ids := make([]string, len(t.Runs))
	for i, rr := range t.Runs {
		ids[i] = rr.ID
	}
	waits, err := s.exportedWaits(ctl, c, t)
	if err != nil {
		return nil, err
	}
	out, err := sessionLine("session_turn", struct {
		Key    string     `json:"key"`
		Turn   int        `json:"turn"`
		Status string     `json:"status"`
		Runs   []string   `json:"runs"`
		Waits  []heldCall `json:"waits"`
	}{t.Key, t.Number, string(t.Status), ids, waits})
	if err != nil {
		return nil, err
	}
	for i, rr := range t.Runs {
		var x *runExport
		if whole, ok := runs[rr.ID]; ok && batched {
			x, err = s.collectExportOf(ctx, c, obsdb.RunDetail{RunRow: whole, Children: kids[rr.ID]}, i == len(t.Runs)-1)
		} else {
			x, err = s.collectExport(ctx, rr.ID)
		}
		if errors.Is(err, obsdb.ErrNotFound) {
			continue // deleted between the reads
		}
		if err != nil {
			return nil, err
		}
		b, err := x.jsonl()
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// runIDs are the turns' own runs.
func runIDs(turns []obsdb.Turn) (ids []string) {
	for _, t := range turns {
		for _, r := range t.Runs {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// wholeRuns are the rows of the stored runs among ids, by id: a turn has
// most of its own in part (obsdb.Turn.Runs).
func wholeRuns(ctx context.Context, db obsdb.DB, ids []string) (map[string]obsdb.RunRow, error) {
	out := make(map[string]obsdb.RunRow, len(ids))
	for batch := range slices.Chunk(ids, 500) {
		page, err := db.Runs(ctx, obsdb.RunQuery{IDs: batch, ParentRunID: "*", Limit: len(batch)})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Runs {
			out[r.ID] = r
		}
	}
	return out, nil
}

// exportedWaits are the turn's held calls, as a page of turns has them.
func (s *Server) exportedWaits(ctl *control, c *coster, t obsdb.Turn) ([]heldCall, error) {
	if t.LedgerRun != "" {
		ctl.lookup([]string{t.LedgerRun})
	}
	rows := make([]runRow, 0, 2)
	for _, rec := range t.Ends() {
		rows = append(rows, c.row(rec))
	}
	ctl.decorate(rows)
	waits, err := s.turnWaits(ctl, c, t, rows)
	return waits, cmp.Or(err, ctl.err)
}

// exportTurnChildren reads the turns' children in one
// obsdb.TreeReader.ChildRuns read and primes c with their subagent
// trees (one read per level for every turn at once), so each turn's
// export reads no row and no cost tree of its own. ok false — no
// TreeReader, or the read failed or passed its cap — leaves each turn
// to collectExport's own Run read.
func exportTurnChildren(ctx context.Context, db obsdb.DB, c *coster, runs map[string]obsdb.RunRow) (map[string][]obsdb.RunRow, bool) {
	tr, ok := db.(obsdb.TreeReader)
	if !ok || len(runs) == 0 {
		return nil, false
	}
	ids := slices.Sorted(maps.Keys(runs))
	kids, err := tr.ChildRuns(ctx, ids)
	if err != nil {
		slog.DebugContext(ctx, "weftbase: a session export's turn children could not be read at once; reading each turn", "err", err)
		return nil, false
	}
	var all []obsdb.RunRow
	for _, id := range ids {
		c.prime(id, kids[id])
		all = append(all, c.kids[id]...)
	}
	c.primeTrees(all)
	return kids, true
}

// contentDisposition is writeDownload's attachment header for id.
func contentDisposition(id string, f exportFormat) string {
	name := id + "." + f.ext
	ascii := strings.Map(func(c rune) rune {
		if c == '/' || c == '\\' || c == '"' || c < 0x20 || c >= 0x7f {
			return '_'
		}
		return c
	}, name)
	cd := `attachment; filename="` + ascii + `"`
	for _, c := range name {
		if c >= 0x80 {
			cd += "; filename*=UTF-8''" + rfc5987(strings.ReplaceAll(name, "/", "_"))
			break
		}
	}
	return cd
}
