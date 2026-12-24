package obsdbtest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// Asked is a session of one step that asked for calls: its run ended at
// at, and events are the turn's records, each "<kind> <body>".
func Asked(id string, at time.Time, events ...string) obsdb.Batch {
	run, trace := "t:"+id, obsdb.TurnTrace(obsdb.SessionKey{ID: id}, "t:"+id)
	b := obsdb.Batch{Spans: []obsdb.Span{{TraceID: trace, SpanID: trace[:16], Name: "invoke_agent asks", Kind: 1, Start: at.Add(-time.Millisecond), End: at, StatusCode: 1,
		Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": trace[:31], "weft.session.id": id, "weft.turn": int64(1),
			"gen_ai.agent.name": "asks", "weft.run.steps": int64(1), "weft.step.index": int64(0), "weft.run.stopped_by": "calls_returned"}}}}
	for i, e := range events {
		kind, body, _ := strings.Cut(e, " ")
		b.Records = append(b.Records, obsdb.Record{Time: at.Add(time.Duration(i+1) * time.Millisecond), EventName: "weft.thread." + kind, Severity: 9, TraceID: trace, Body: body,
			Attrs: map[string]any{"weft.record": obsdb.RecordThread, "weft.session.id": id, "weft.run.id": run, "weft.turn": int64(1)}})
	}
	return b
}

// AskedShapes are sessions that asked for approval at at, by name, one per
// way a request is closed or stays open: those that wait begin with open.
func AskedShapes(at time.Time) map[string]obsdb.Batch {
	const ask, approve = `approval.request {"wait_id":"w1","call_id":"c1","tool":"pay"}`, `approval.decision {"wait_id":"w1","entry":"e1","outcome":"approve","via":"user"}`
	const two = `approval.request {"wait_id":"w1","call_id":"c1","tool":"pay","quorum":2}`
	expires := func(d time.Duration) string {
		return fmt.Sprintf(`approval.request {"wait_id":"w1","call_id":"c1","tool":"pay","expiry":%q}`, at.Add(d).Format(time.RFC3339Nano))
	}
	out := map[string]obsdb.Batch{}
	for name, events := range map[string][]string{
		"open":                  {ask},
		"open_refused":          {ask, `approval.decision {"wait_id":"w1","outcome":"approve","refused":"not allowed"}`},
		"open_one_of_two":       {two, approve},
		"open_first_twice":      {two, approve, approve},
		"open_expires":          {expires(24 * time.Hour)},
		"open_revised":          {two, `approval.decision {"wait_id":"w1","outcome":"edit"}`, `approval.request {"wait_id":"w2","call_id":"c1","tool":"pay","quorum":2,"revision_of":"w1"}`},
		"open_asked_again":      {ask, `grant.use {"call_id":"c1","grant_id":"g1","outcome":"approved"}`, `approval.request {"wait_id":"w2","call_id":"c1","tool":"pay"}`},
		"open_after_a_grant":    {`grant.use {"call_id":"c1","grant_id":"g1","outcome":"approved"}`, ask},
		"open_another":          {ask, `approval.request {"wait_id":"w2","call_id":"c2","tool":"pay"}`, approve},
		"closed_approved":       {ask, approve},
		"closed_two_of_two":     {two, approve, `approval.decision {"wait_id":"w1","entry":"e2","outcome":"approve","via":"user"}`},
		"closed_denied":         {ask, `approval.decision {"wait_id":"w1","outcome":"deny"}`},
		"closed_canceled":       {ask, `approval.decision {"wait_id":"w1","outcome":"canceled","via":"cancel"}`},
		"closed_edited":         {ask, `approval.decision {"wait_id":"w1","outcome":"edit"}`, `approval.request {"wait_id":"w2","call_id":"c1","tool":"pay","revision_of":"w1"}`},
		"closed_granted":        {ask, `grant.use {"call_id":"c1","grant_id":"g1","outcome":"approved"}`},
		"closed_expired":        {ask, `approval.decision {"wait_id":"w1","outcome":"expired","via":"deadline"}`},
		"closed_expired_unsaid": {expires(time.Second)},
	} {
		out[name] = Asked(name, at, events...)
	}
	return out
}

// openWaits: what waits for a person is what no record closed, in whatever
// order the records came.
func openWaits(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
		for _, backward := range []bool{false, true} {
			db := open(t)
			var want []string
			for name, b := range AskedShapes(at) {
				if strings.HasPrefix(name, "open") {
					want = append(want, name)
				}
				if backward {
					slices.Reverse(b.Records)
				}
				for _, r := range b.Records {
					if err := db.Write(ctx(), obsdb.Batch{Records: []obsdb.Record{r}}); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.Write(ctx(), obsdb.Batch{Spans: b.Spans}); err != nil {
					t.Fatal(err)
				}
			}
			page, err := db.OpenWaits(ctx(), obsdb.OpenWaitQuery{Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range page.Waits {
				got = append(got, w.Session.ID)
			}
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("backward %v: waits of %v, want %v", backward, got, want)
			}
		}
	}
}

// WriteDecided writes n sessions whose approval was decided, and one that
// waits.
func WriteDecided(tb testing.TB, db obsdb.DB, n int) {
	tb.Helper()
	at := time.Now().UTC().Add(-time.Hour)
	const ask = `approval.request {"wait_id":"w1","call_id":"c1","tool":"pay"}`
	b := Asked("s_waits", at, ask)
	for i := range n {
		one := Asked(fmt.Sprintf("s_decided_%06d", i), at, ask, `approval.decision {"wait_id":"w1","outcome":"approve","via":"user"}`)
		b.Spans, b.Records = append(b.Spans, one.Spans...), append(b.Records, one.Records...)
		if len(b.Spans) >= 5000 || i == n-1 {
			if err := db.Write(ctx(), b); err != nil {
				tb.Fatal(err)
			}
			b = obsdb.Batch{}
		}
	}
}
