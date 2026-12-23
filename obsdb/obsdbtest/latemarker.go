package obsdbtest

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/obsdb"
)

// lateMarkerIsNotRunFact (P9-pre-go-fix2; record contract §4, §6): a
// session's compaction marker is filed under the session's turn and may
// land long after its runs — a manual Compact between turns. It is
// stored and the summarizer usage reads sum it, but it is never a run's
// own fact, on both backends:
//
//   - no run's last_seen moves: an ended run stays succeeded, an
//     interrupted one interrupted, whatever late marker lands;
//   - one landing after its session was deleted makes no run and lists
//     no session (Sessions, Session);
//   - SessionRow.SummarizerUsage sums the markers of the sessions kept.
func lateMarkerIsNotRunFact(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		const sid, gone = "s_sum", "s_sum_gone"
		ident := func(session string, turn int64) map[string]any {
			return map[string]any{"weft.session.id": session, "weft.session.public_id": "pub_" + session, "weft.turn": turn, "gen_ai.agent.name": "sum"}
		}
		shift := func(r obsdb.Record, d time.Duration) obsdb.Record {
			r.Time = at(d)
			return r
		}
		// t1 succeeded long ago; t2 started long ago and never finished
		// (interrupted); t3, alone in its session, is deleted, then a late
		// summarizer span lands under it.
		t1, t2, t3 := sid+"-t1", sid+"-t2", gone+"-t1"
		recs := []obsdb.Record{
			shift(record(t1, "event", "run_start", 0, `{"type":"run_start","id":"`+t1+`"}`, ident(sid, 1)), -10*time.Minute),
			shift(record(t1, "event", "run_finish", 1, `{"type":"run_finish","run_id":"`+t1+`","steps":1}`, ident(sid, 1)), -10*time.Minute+time.Second),
			shift(record(t2, "event", "run_start", 0, `{"type":"run_start","id":"`+t2+`"}`, ident(sid, 2)), -9*time.Minute),
			shift(record(t3, "event", "run_start", 0, `{"type":"run_start","id":"`+t3+`"}`, ident(gone, 1)), -8*time.Minute),
			shift(record(t3, "event", "run_finish", 1, `{"type":"run_finish","run_id":"`+t3+`","steps":1}`, ident(gone, 1)), -8*time.Minute+time.Second),
		}
		if err := db.Write(ctx(), obsdb.Batch{Records: recs}); err != nil {
			t.Fatal(err)
		}
		before := map[string]obsdb.RunRow{}
		for _, id := range []string{t1, t2} {
			det, err := db.Run(ctx(), id)
			if err != nil {
				t.Fatal(err)
			}
			before[id] = det.RunRow
		}
		if err := db.DeleteSession(ctx(), obsdb.SessionKey{ID: gone}); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		marker := func(turnID, session, hash string, in int64) obsdb.Record {
			attrs := ident(session, 1)
			for k, v := range map[string]any{
				"weft.record": obsdb.RecordCompaction, "weft.run.id": turnID, "weft.content": "none",
				"weft.compaction.scope": "session", "weft.compaction.hash": hash,
			} {
				attrs[k] = v
			}
			return obsdb.Record{Time: now, Severity: 9, EventName: "weft.compaction", Service: "conf-svc", Attrs: attrs,
				Body: fmt.Sprintf(`{"scope":"session","hash":%q,"reason":"manual","summarizer_model":{"provider":"xai","name":"summary-mini"},"summarizer_usage":{"input_tokens":%d,"output_tokens":10}}`, hash, in)}
		}
		if err := db.Write(ctx(), obsdb.Batch{Records: []obsdb.Record{
			marker("t:01", sid, "h1", 1800), marker("t:02", sid, "h2", 900), marker("t:03", gone, "h3", 700),
		}}); err != nil {
			t.Fatal(err)
		}

		for _, id := range []string{t1, t2} {
			det, err := db.Run(ctx(), id)
			if err != nil {
				t.Fatal(err)
			}
			if b, r := before[id], det.RunRow; !r.LastSeen.Equal(b.LastSeen) {
				t.Errorf("%s last_seen = %v, want %v: a late marker never moves it", id, r.LastSeen, b.LastSeen)
			}
			if det.Provider == "xai" || det.Model == "summary-mini" || det.TraceID != before[id].TraceID {
				t.Errorf("%s model = %s/%s trace %q: the summarizing call is not the run's", id, det.Provider, det.Model, det.TraceID)
			}
		}
		if det, _ := db.Run(ctx(), t1); det.Status != obsdb.StatusSucceeded {
			t.Errorf("%s status = %s, want succeeded", t1, det.Status)
		}
		if det, _ := db.Run(ctx(), t2); det.Status != obsdb.StatusInterrupted {
			t.Errorf("%s status = %s, want interrupted: a late marker is no sign of life", t2, det.Status)
		}
		if _, err := db.Run(ctx(), t3); !errors.Is(err, obsdb.ErrNotFound) {
			t.Errorf("Run(%s) after DeleteSession and a late marker: err = %v, want ErrNotFound (no stub row)", t3, err)
		}
		if _, err := db.Session(ctx(), obsdb.SessionKey{ID: gone}); !errors.Is(err, obsdb.ErrNotFound) {
			t.Errorf("Session(%s) after its delete and a late marker: err = %v, want ErrNotFound", gone, err)
		}
		page, err := db.Sessions(ctx(), obsdb.SessionQuery{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		var kept *obsdb.SessionRow
		for i, s := range page.Sessions {
			switch s.ID {
			case gone:
				t.Errorf("Sessions lists %s: a late marker brought it back", gone)
			case sid:
				kept = &page.Sessions[i]
			}
		}
		if page.Total != 1 {
			t.Errorf("Sessions total = %d, want 1 (%s alone)", page.Total, sid)
		}
		if kept == nil {
			t.Fatalf("Sessions does not list %s", sid)
		}
		if kept.SummarizerUsage.InputTokens != 2700 || kept.SummarizerUsage.OutputTokens != 20 {
			t.Errorf("%s summarizer usage = %+v, want 2700 in / 20 out: the markers are stored and summed", sid, kept.SummarizerUsage)
		}
		if kept.Usage.InputTokens != 0 {
			t.Errorf("%s usage = %+v: the summarizer's is never the runs' own", sid, kept.Usage)
		}
		want := []obsdb.ModelUsage{{Provider: "xai", Model: "summary-mini", Usage: core.Usage{InputTokens: 2700, OutputTokens: 20}}}
		if !reflect.DeepEqual(kept.SummarizerModels, want) {
			t.Errorf("%s summarizer models = %+v, want %+v", sid, kept.SummarizerModels, want)
		}
	}
}
