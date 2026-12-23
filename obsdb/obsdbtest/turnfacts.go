package obsdbtest

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// sessionTurnFacts pins a session row's turn facts on every backend: the
// strip in the order the turns began — a decided park and its resume one
// turn, an open park waiting, a turn a later message interrupted ended,
// another cancel cancelled — the counts apart, the newest turn's wait,
// the fork lineage; and SessionQuery's Awaiting, Failed, Status, Lineage
// and Since filters on the same facts, scoped or not. A session past
// MaxOutcomes counts every turn and strips the newest.
func sessionTurnFacts(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		old := time.Now().UTC().Add(-2 * obsdb.InterruptedAfter)
		type turn struct {
			sid, pub string
			n        int64
			status   int // the root span's: 1 ok, 2 error
			extra    map[string]any
			ended    bool // thread's interrupt record names it
		}
		var b obsdb.Batch
		k := 0
		add := func(tr turn) {
			k++
			id := fmt.Sprintf("%s-t%d", tr.sid, tr.n)
			ident := map[string]any{"weft.session.id": tr.sid, "weft.session.public_id": tr.pub, "weft.turn": tr.n}
			attrs := map[string]any{}
			for kk, v := range ident {
				attrs[kk] = v
			}
			for kk, v := range tr.extra {
				attrs[kk] = v
			}
			s := invokeSpan(id, tr.status, attrs)
			turn := "t:" + id
			s.TraceID = obsdb.TurnTrace(obsdb.SessionKey{ID: tr.sid}, turn)
			s.SpanID = fmt.Sprintf("d7%014x", k)
			start := old.Add(time.Duration(k) * time.Second)
			s.Start, s.End = start, start.Add(time.Second/2)
			r := record(id, "event", "run_start", 0, `{"type":"run_start","id":"`+id+`"}`, ident)
			r.Time, r.TraceID, r.SpanID = start, s.TraceID, s.SpanID
			if from, ok := tr.extra["weft.resumed_from"]; ok {
				r.Attrs["weft.resumed_from"] = from
			}
			b.Spans = append(b.Spans, s)
			b.Records = append(b.Records, r)
			if tr.ended {
				b.Records = append(b.Records, obsdb.Record{Time: s.End, EventName: "weft.thread.interrupt",
					Body: `{"kind":"interrupt","target":"run","by_turn":"x"}`, Service: "conf-svc", Severity: 9,
					Attrs: map[string]any{"weft.record": obsdb.RecordThread, "weft.run.id": turn,
						"weft.session.id": tr.sid, "weft.session.public_id": tr.pub, "weft.turn": tr.n}})
			}
		}
		failed := func(cause string) map[string]any {
			return map[string]any{"error.type": "context.Canceled", "weft.run.stopped_by": "canceled", "weft.cancel.cause": cause}
		}
		for _, tr := range []turn{
			{sid: "s_tf", pub: "pub_tf", n: 1, status: 1},
			{sid: "s_tf", pub: "pub_tf", n: 2, status: 1, extra: map[string]any{"weft.run.pending": int64(2)}},
			{sid: "s_tf", pub: "pub_tf", n: 3, status: 1, extra: map[string]any{"weft.resumed_from": "s_tf-t2"}}, // of turn 2
			{sid: "s_tf", pub: "pub_tf", n: 4, status: 2, extra: map[string]any{"error.type": "model_error"}},
			{sid: "s_tf", pub: "pub_tf", n: 5, status: 2, extra: failed("thread.interrupted"), ended: true},
			{sid: "s_tf", pub: "pub_tf", n: 6, status: 2, extra: failed("app.cancel")},
			{sid: "s_tf", pub: "pub_tf", n: 7, status: 1, extra: map[string]any{"weft.run.pending": int64(1)}},
			// A fork: its turns carry weft.session.forked_from.
			{sid: "s_tf_fork", pub: "pub_tf", n: 1, status: 1, extra: map[string]any{obsdb.SessionForkedFromKey: "s_tf#e9"}},
			// A delegated session, and an ended-only one: an interrupt is
			// no failure.
			{sid: "s_tf_child", pub: "pub_tfc", n: 1, status: 1, extra: map[string]any{"weft.session.parent": "s_tf"}},
			{sid: "s_tf_child", pub: "pub_tfc", n: 2, status: 2, extra: failed("thread.interrupted"), ended: true},
			// Cancelled for another reason (thread.closed): counted apart,
			// never a failure — the Failed filter skips it (U16-fix).
			{sid: "s_tf_cancel", pub: "pub_tfx", n: 1, status: 2, extra: failed("thread.closed")},
			// A newest turn that failed for real: the one Status failed
			// keeps (P9-pre-web-fix).
			{sid: "s_tf_bad", pub: "pub_tfb", n: 1, status: 1},
			{sid: "s_tf_bad", pub: "pub_tfb", n: 2, status: 2, extra: map[string]any{"error.type": "model_error"}},
		} {
			add(tr)
		}
		// A long session (U16-fix): the counts are every turn's, the strip
		// and the open park the newest MaxOutcomes' — t1 failed, out of
		// the strip and still counted; t60 parked.
		const long = obsdb.MaxOutcomes + 20
		for n := 1; n <= long; n++ {
			tr := turn{sid: "s_tf_long", pub: "pub_tfl", n: int64(n), status: 1}
			switch n {
			case 1:
				tr.status, tr.extra = 2, map[string]any{"error.type": "model_error"}
			case long:
				tr.extra = map[string]any{"weft.run.pending": int64(3)}
			}
			add(tr)
		}
		longStrip := make([]obsdb.TurnStatus, obsdb.MaxOutcomes)
		for i := range longStrip {
			longStrip[i] = obsdb.TurnSucceeded
		}
		longStrip[obsdb.MaxOutcomes-1] = obsdb.TurnWaiting
		if err := db.Write(ctx(), b); err != nil {
			t.Fatal(err)
		}
		type facts struct {
			turns, waiting, failed, ended, cancelled int
			outcomes                                 []obsdb.TurnStatus
			fork                                     string
		}
		want := map[string]facts{
			"s_tf": {turns: 6, waiting: 1, failed: 1, ended: 1, cancelled: 1, outcomes: []obsdb.TurnStatus{
				obsdb.TurnSucceeded, obsdb.TurnSucceeded, obsdb.TurnFailed, obsdb.TurnEnded, obsdb.TurnCancelled, obsdb.TurnWaiting}},
			"s_tf_fork":   {turns: 1, outcomes: []obsdb.TurnStatus{obsdb.TurnSucceeded}, fork: "s_tf#e9"},
			"s_tf_child":  {turns: 2, ended: 1, outcomes: []obsdb.TurnStatus{obsdb.TurnSucceeded, obsdb.TurnEnded}},
			"s_tf_cancel": {turns: 1, cancelled: 1, outcomes: []obsdb.TurnStatus{obsdb.TurnCancelled}},
			"s_tf_long":   {turns: long, waiting: 3, failed: 1, outcomes: longStrip},
			"s_tf_bad":    {turns: 2, failed: 1, outcomes: []obsdb.TurnStatus{obsdb.TurnSucceeded, obsdb.TurnFailed}},
		}
		check := func(where string, r obsdb.SessionRow) {
			t.Helper()
			w, ok := want[r.ID]
			if !ok {
				return
			}
			got := facts{turns: r.Turns, failed: r.FailedTurns, ended: r.EndedTurns, cancelled: r.CancelledTurns, outcomes: r.Outcomes, fork: r.ForkedFrom}
			if r.Waiting != nil {
				got.waiting = r.Waiting.Count
			}
			if !reflect.DeepEqual(got, w) {
				t.Errorf("%s %s: facts %+v; want %+v", where, r.ID, got, w)
			}
		}
		page, err := db.Sessions(ctx(), obsdb.SessionQuery{})
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, r := range page.Sessions {
			if _, ok := want[r.ID]; ok {
				seen++
			}
			check("Sessions", r)
		}
		if seen != len(want) {
			t.Fatalf("Sessions listed %d of the %d sessions: %+v", seen, len(want), page.Sessions)
		}
		for id := range want {
			det, err := db.Session(ctx(), obsdb.SessionKey{ID: id})
			if err != nil {
				t.Fatal(err)
			}
			check("Session", det)
		}
		// Scoped to a public id: the same facts over its turns.
		scoped, err := db.Sessions(ctx(), obsdb.SessionQuery{PublicID: "pub_tf"})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range scoped.Sessions {
			check("Sessions(public id)", r)
		}
		ids := func(q obsdb.SessionQuery) []string {
			t.Helper()
			p, err := db.Sessions(ctx(), q)
			if err != nil {
				t.Fatalf("%+v: %v", q, err)
			}
			var out []string
			for _, r := range p.Sessions {
				if _, ok := want[r.ID]; ok {
					out = append(out, r.ID)
				}
			}
			slices.Sort(out)
			return out
		}
		for _, c := range []struct {
			name string
			q    obsdb.SessionQuery
			want []string
		}{
			{"awaiting", obsdb.SessionQuery{Awaiting: true}, []string{"s_tf", "s_tf_long"}},
			{"awaiting scoped", obsdb.SessionQuery{Awaiting: true, PublicID: "pub_tf"}, []string{"s_tf"}},
			{"awaiting other scope", obsdb.SessionQuery{Awaiting: true, PublicID: "pub_tfc"}, nil},
			{"failed", obsdb.SessionQuery{Failed: true}, []string{"s_tf", "s_tf_bad", "s_tf_long"}},
			{"child", obsdb.SessionQuery{Lineage: obsdb.LineageChild}, []string{"s_tf_child"}},
			{"fork", obsdb.SessionQuery{Lineage: obsdb.LineageFork}, []string{"s_tf_fork"}},
			{"unknown lineage", obsdb.SessionQuery{Lineage: "cousin"}, nil},
			{"since", obsdb.SessionQuery{Since: time.Now().Add(time.Hour)}, nil},
			{"since old", obsdb.SessionQuery{Since: old}, []string{"s_tf", "s_tf_bad", "s_tf_cancel", "s_tf_child", "s_tf_fork", "s_tf_long"}},
			{"compacted", obsdb.SessionQuery{Compacted: true}, nil},
			// Status: how the newest turn stands.
			{"status succeeded", obsdb.SessionQuery{Status: obsdb.TurnSucceeded}, []string{"s_tf_fork"}},
			{"status failed", obsdb.SessionQuery{Status: obsdb.TurnFailed}, []string{"s_tf_bad"}},
			{"status failed scoped", obsdb.SessionQuery{Status: obsdb.TurnFailed, PublicID: "pub_tfb"}, []string{"s_tf_bad"}},
			{"status failed other scope", obsdb.SessionQuery{Status: obsdb.TurnFailed, PublicID: "pub_tfc"}, nil},
			{"status cancelled", obsdb.SessionQuery{Status: obsdb.TurnCancelled}, []string{"s_tf_cancel"}},
			{"status ended", obsdb.SessionQuery{Status: obsdb.TurnEnded}, []string{"s_tf_child"}},
			{"status waiting", obsdb.SessionQuery{Status: obsdb.TurnWaiting}, []string{"s_tf", "s_tf_long"}},
			{"status running", obsdb.SessionQuery{Status: obsdb.TurnRunning}, nil},
			{"status unknown word", obsdb.SessionQuery{Status: "parked"}, nil},
			{"failed and fork", obsdb.SessionQuery{Failed: true, Lineage: obsdb.LineageFork}, nil},
		} {
			if got := ids(c.q); !slices.Equal(got, c.want) {
				t.Errorf("%s: %v; want %v", c.name, got, c.want)
			}
		}
		CheckTurnFactFilters(t, db)
	}
}

// SessionRuns are the session's own runs, turn by turn in step order,
// read a page of turns at a time.
func SessionRuns(t testing.TB, db obsdb.DB, key obsdb.SessionKey) []obsdb.RunRow {
	t.Helper()
	var out []obsdb.RunRow
	for _, turn := range sessionTurns(t, db, key) {
		out = append(out, turn.Runs...)
	}
	return out
}

func sessionTurns(t testing.TB, db obsdb.DB, key obsdb.SessionKey) (out []obsdb.Turn) {
	t.Helper()
	for {
		page, err := db.Turns(ctx(), obsdb.TurnQuery{Session: key, Offset: len(out), Limit: 200})
		if err != nil {
			t.Fatalf("Turns(%s): %v", key, err)
		}
		out = append(out, page.Turns...)
		if len(out) >= page.Total || len(page.Turns) == 0 {
			return out
		}
	}
}

// CheckTurnFactFilters pins every read of a session against its turns,
// over whatever db holds (every conformance fixture runs it,
// TestContract every contract fixture): the list's row is Session's; its
// counts, usage and strip are what DB.Turns' turns add up to, each of
// them DB.Turn's; its Runs is Runs{Session}'s Total — so a read that
// kept a run another's retention cut dropped is caught —; and the
// Awaiting, Failed and Status filters keep exactly the sessions whose
// rows say so.
func CheckTurnFactFilters(t testing.TB, db obsdb.DB) {
	t.Helper()
	all, err := db.Sessions(ctx(), obsdb.SessionQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var awaiting, failed []string
	byStatus := map[obsdb.TurnStatus][]string{}
	for _, r := range all.Sessions {
		key := r.Key()
		one, err := db.Session(ctx(), key)
		if err != nil {
			t.Fatalf("Session(%s): %v", key, err)
		}
		if !reflect.DeepEqual(one, r) {
			t.Errorf("session %s: Session = %+v\nthe list's row %+v", key, one, r)
		}
		runs, err := db.Runs(ctx(), obsdb.RunQuery{Session: key, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if runs.Total != r.Runs {
			t.Errorf("session %s: %d runs, Runs{Session}'s Total %d: one view of its runs on every read", key, r.Runs, runs.Total)
		}
		turns := sessionTurns(t, db, key)
		sum := obsdb.SessionRow{Turns: len(turns)}
		for _, tn := range turns {
			sum.Runs += len(tn.Runs)
			sum.Usage = sum.Usage.Add(tn.Usage)
			sum.Bill, sum.GeneratedBill = append(sum.Bill, tn.Bill...), append(sum.GeneratedBill, tn.GeneratedBill...)
			if tn.Bill.Usage() != tn.Usage || tn.DelegatedBill.Usage() != tn.DelegatedUsage {
				t.Errorf("session %s turn %s: bills %+v and %+v, usage %+v and %+v", key, tn.Key, tn.Bill, tn.DelegatedBill, tn.Usage, tn.DelegatedUsage)
			}
			sum.Status, sum.Waiting = tn.Status, tn.Waiting
			sum.Outcomes = append(sum.Outcomes, tn.Status)
			switch tn.Status {
			case obsdb.TurnFailed:
				sum.FailedTurns++
			case obsdb.TurnEnded:
				sum.EndedTurns++
			case obsdb.TurnCancelled:
				sum.CancelledTurns++
			}
		}
		sum.Outcomes = sum.Outcomes[max(len(sum.Outcomes)-obsdb.MaxOutcomes, 0):]
		sum.Bill, sum.GeneratedBill = obsdb.SumBill(sum.Bill), obsdb.SumBill(sum.GeneratedBill)
		got := obsdb.SessionRow{Turns: r.Turns, Runs: r.Runs, Usage: r.Usage, Bill: r.Bill, GeneratedBill: r.GeneratedBill, Status: r.Status, Waiting: r.Waiting,
			Outcomes: r.Outcomes, FailedTurns: r.FailedTurns, EndedTurns: r.EndedTurns, CancelledTurns: r.CancelledTurns}
		if !reflect.DeepEqual(got, sum) {
			t.Errorf("session %s: the row says %+v, its turns %+v", key, got, sum)
		}
		for _, tn := range turns[max(len(turns)-3, 0):] {
			d, err := db.Turn(ctx(), key, tn.Key)
			if err != nil {
				t.Fatalf("Turn(%s, %s): %v", key, tn.Key, err)
			}
			if !reflect.DeepEqual(d.Turn, tn) {
				t.Errorf("session %s: Turn(%s) = %+v\nTurns' %+v", key, tn.Key, d.Turn, tn)
			}
		}
		if r.Waiting != nil {
			awaiting = append(awaiting, key.String())
		}
		if r.FailedTurns > 0 {
			failed = append(failed, key.String())
		}
		byStatus[r.Status] = append(byStatus[r.Status], key.String())
	}
	check := func(name string, q obsdb.SessionQuery, want []string) {
		t.Helper()
		q.Limit = 500
		p, err := db.Sessions(ctx(), q)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range p.Sessions {
			got = append(got, r.Key().String())
		}
		slices.Sort(got)
		if want = slices.Sorted(slices.Values(want)); !slices.Equal(got, want) || p.Total != len(want) {
			t.Errorf("Sessions(%s) = %v (total %d); the rows say %v", name, got, p.Total, want)
		}
	}
	check("Awaiting", obsdb.SessionQuery{Awaiting: true}, awaiting)
	check("Failed", obsdb.SessionQuery{Failed: true}, failed)
	for _, st := range []obsdb.TurnStatus{obsdb.TurnSucceeded, obsdb.TurnFailed, obsdb.TurnRunning, obsdb.TurnInterrupted,
		obsdb.TurnCancelled, obsdb.TurnEnded, obsdb.TurnWaiting, obsdb.TurnUnknown, obsdb.TurnDropped} {
		check("Status "+string(st), obsdb.SessionQuery{Status: st}, byStatus[st])
	}
}
