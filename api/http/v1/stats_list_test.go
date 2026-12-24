package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/sessions"
)

// TestStatisticsAgreeWithTheList: the total, the agents, the kinds of
// error, their series and the list count each run once, with its trace or
// without, and under the same word.
func TestStatisticsAgreeWithTheList(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		f := ledgerOver(t, db)
		ctx := context.Background()
		manifest := []byte(`{"weft":1,"agents":[{"name":"alone"}]}`)
		if _, err := f.reg.RegisterIn(ctx, f.s, "sha256:bbb", "binary", []registry.AgentSpec{{Name: "alone", Manifest: manifest, ManifestHash: registry.ManifestHash(manifest)}}); err != nil {
			t.Fatal(err)
		}
		ok := wire.Ack{Status: wire.StatusSucceeded}
		lost := wire.Ack{Status: wire.StatusFailed, Error: "worker_lost: the worker stopped answering"}
		run := func(agent string, ack wire.Ack) string {
			if _, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: agent, Input: wire.Input{Prompt: "hi"}, Metadata: map[string]string{"by": agent}}); err != nil {
				t.Fatal(err)
			}
			return f.run(t, ack)
		}
		parked := func() (head string, resume func(wire.Ack) string) {
			head = run("support", wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
				Pending: []wire.PendingCall{{CallID: "c1", Tool: "refund", Args: json.RawMessage(`{}`)}}})
			return head, func(ack wire.Ack) string {
				page, err := f.ledger.Approvals(ctx, f.s, sessions.ApprovalQuery{RunID: head})
				if err != nil {
					t.Fatal(err)
				}
				a := page.Approvals[0]
				if _, err := f.ledger.Decide(ctx, f.s, events.System, a.ID, "approve", "", "", a.ArgsSHA256); err != nil {
					t.Fatal(err)
				}
				return f.run(t, ack)
			}
		}
		want := map[string]string{} // the word of each logical run, by its first run
		first := run("support", lost)
		want[first] = "failed worker_lost"
		want[run("alone", lost)] = "failed worker_lost"
		want[run("support", ok)] = "succeeded "
		id := run("support", lost) // its trace stops short
		f.trace(t, id, "")
		want[id] = "failed worker_lost"
		id = run("support", lost) // it ended, and could not say so
		f.finish(t, id, "", "", 10)
		want[id] = "failed worker_lost"
		id = run("support", ok)
		f.finish(t, id, "", "", 10)
		want[id] = "succeeded "
		id = run("support", wire.Ack{Status: wire.StatusFailed, Error: "out of steps"})
		f.at = f.at.Add(time.Second)
		if err := db.Write(ctx, obsdb.Batch{Spans: []obsdb.Span{{TraceID: fmt.Sprintf("%032x", f.at.UnixNano()), SpanID: "00000000000000aa", Name: "invoke_agent support", StatusCode: 2,
			Start: f.at, End: f.at.Add(time.Second), Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.record.v": int64(2), "weft.run.id": id,
				"gen_ai.agent.name": "support", "error.type": "max_steps", "weft.meta.by": "support"}, Resource: map[string]any{}}}}); err != nil {
			t.Fatal(err)
		}
		want[id] = "failed max_steps"
		// Chains: no trace of the resume, of the first run, of either.
		head, resume := parked()
		f.trace(t, head, "")
		resume(lost)
		want[head] = "failed worker_lost"
		head, resume = parked()
		f.finish(t, resume(ok), "", head, 10)
		want[head] = "succeeded "
		head, resume = parked()
		resume(lost)
		want[head] = "failed worker_lost"
		head, resume = parked()
		f.trace(t, head, "")
		f.finish(t, resume(ok), "", head, 10)
		want[head] = "succeeded "
		head, _ = parked()
		want[head] = "waiting "
		queued, err := f.ledger.Admit(ctx, f.s, events.System, sessions.AdmitRequest{Agent: "support", Input: wire.Input{Prompt: "hi"}})
		if err != nil {
			t.Fatal(err)
		}
		want[queued.ID] = "queued "

		until := time.Now().Add(time.Minute).UTC()
		window := url.Values{"since": {until.Add(-3 * time.Hour).Format(time.RFC3339Nano)}, "until": {until.Format(time.RFC3339Nano)}}.Encode()
		list := func(path string) map[string]string {
			t.Helper()
			got := map[string]string{}
			for next := path; next != ""; {
				page := f.ok(t, next)
				for _, r := range page["runs"].([]any) {
					r := r.(map[string]any)
					kind := r["error_type"]
					if c, _ := r["chain"].(map[string]any); c != nil {
						kind = c["error_type"]
					}
					if kind == nil {
						kind = ""
					}
					if _, twice := got[r["id"].(string)]; twice {
						t.Fatalf("GET %s lists %s twice", next, r["id"])
					}
					got[r["id"].(string)] = fmt.Sprintf("%v %v", r["status"], kind)
				}
				next = ""
				if at, _ := page["next_before"].(string); at != "" {
					next = path + "&before=" + url.QueryEscape(at)
					if id, _ := page["next_before_id"].(string); id != "" {
						next += "&before_id=" + id
					}
				}
				if at, ok := page["next_offset"].(float64); ok {
					next = fmt.Sprintf("%s&offset=%v", path, at)
				}
			}
			return got
		}
		for _, path := range []string{"/v1/runs?limit=3", "/v1/runs?limit=100", "/v1/runs?oldest=1&limit=3", "/v1/runs?limit=3&" + window, "/v1/runs?limit=100&" + window,
			"/v1/runs?limit=3&sort=duration&" + window, "/v1/runs?limit=3&sort=cost&" + window} {
			if got := list(path); !maps.Equal(got, want) {
				t.Errorf("GET %s\n%v\nwant\n%v", path, got, want)
			}
		}

		counts := func(b map[string]any, into map[string]int) {
			for _, word := range runStatuses {
				if n := int(b[word].(float64)); n > 0 {
					into[word] += n
				}
			}
		}
		for _, filter := range []string{"", "&agent=support", "&agent=alone", "&tag.by=alone", "&status=failed"} {
			byWord, byKind := map[string]int{}, map[string]int{}
			for _, w := range list("/v1/runs?limit=3&" + window + filter) {
				var word, kind string
				_, _ = fmt.Sscan(w, &word, &kind)
				byWord[word]++
				if word == "failed" {
					byKind[kind]++
				}
			}
			if filter != "&status=failed" {
				total := f.ok(t, "/v1/stats?by=total&"+window+filter)
				got, series := map[string]int{}, map[string]int{}
				counts(total["total"].(map[string]any), got)
				for _, b := range total["series"].([]any) {
					counts(b.(map[string]any), series)
				}
				if !maps.Equal(got, byWord) || !maps.Equal(series, byWord) {
					t.Errorf("%q: by=total %v, its series %v, the list %v", filter, got, series, byWord)
				}
			}
			got, series := map[string]int{}, map[string]int{}
			for _, g := range f.ok(t, "/v1/stats?by=agent&"+window+filter)["groups"].([]any) {
				g := g.(map[string]any)
				counts(g["outcomes"].(map[string]any), got)
				for _, b := range g["outcome_series"].([]any) {
					counts(b.(map[string]any), series)
				}
			}
			if !maps.Equal(got, byWord) || !maps.Equal(series, byWord) {
				t.Errorf("%q: by=agent %v, its series %v, the list %v", filter, got, series, byWord)
			}
			got, series = map[string]int{}, map[string]int{}
			for _, g := range f.ok(t, "/v1/stats?by=error_type&"+window+filter)["groups"].([]any) {
				g := g.(map[string]any)
				kind := g["key"].(string)
				got[kind] = int(g["runs"].(float64))
				for _, b := range g["series"].([]any) {
					series[kind] += int(b.(map[string]any)["runs"].(float64))
				}
				if q, _ := g["runs_query"].(string); len(list("/v1/runs?limit=3&"+q)) != byKind[kind] {
					t.Errorf("%q: %s lists %d runs, want %d", filter, q, len(list("/v1/runs?limit=3&"+q)), byKind[kind])
				}
				if known := g["cost_known"].(bool); known && kind == "worker_lost" {
					t.Errorf("%q: the cost of the runs whose worker was lost reads as known", filter)
				}
			}
			if !maps.Equal(got, byKind) || !maps.Equal(series, byKind) {
				t.Errorf("%q: by=error_type %v, their series %v, the list %v", filter, got, series, byKind)
			}
		}
		// Nobody knows what a run without a trace has spent; a queued one
		// has spent nothing.
		costs := func(b map[string]any) string {
			return fmt.Sprintf("%v %v", b["cost_known"], b["cost_reason"])
		}
		since := time.Now().Add(-time.Minute).UTC()
		recent := url.Values{"since": {since.Format(time.RFC3339Nano)}, "until": {until.Format(time.RFC3339Nano)}}.Encode()
		total := f.ok(t, "/v1/stats?by=total&buckets=1&"+recent+"&agent=alone")
		const untold = "false the usage of 1 run is not known (the run's end never arrived, its spans report no usage, or its records are not stored)"
		if got := costs(total["total"].(map[string]any)); got != untold {
			t.Errorf("by=total: %s", got)
		}
		if got := costs(total["series"].([]any)[0].(map[string]any)); got != untold {
			t.Errorf("by=total, its series: %s", got)
		}
		for _, g := range f.ok(t, "/v1/stats?by=agent&"+recent+"&agent=alone")["groups"].([]any) {
			g := g.(map[string]any)
			if got := costs(g); got != untold {
				t.Errorf("by=agent: %s", got)
			}
			if got := costs(g["outcomes"].(map[string]any)); got != untold {
				t.Errorf("by=agent, its outcomes: %s", got)
			}
		}
		// What the retention took does not come back from the ledger.
		f.srv.retain, f.srv.now = time.Hour, func() time.Time { return time.Now().Add(2 * time.Hour) }
		if got := list("/v1/runs?limit=100"); got[first] != "" || got[queued.ID] == "" {
			t.Errorf("after the retention the list has %v, want no %s, which is over, and %s", got, first, queued.ID)
		}
	})
}

// TestStatisticsTakeWholeRuns: a run that waited for a person twice has one
// duration, the time it worked, where it is counted: with its last part,
// also when an earlier one began before the window.
func TestStatisticsTakeWholeRuns(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := New(DB(db)).Handler()
		at := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
		run := func(n int, id, from string, start, took time.Duration, attrs map[string]any) {
			trace := fmt.Sprintf("%032x", n)
			sp := obsdb.Span{TraceID: trace, SpanID: trace[16:], Name: "invoke_agent support", StatusCode: 1, Start: at.Add(start), End: at.Add(start + took),
				Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.record.v": int64(2), "weft.run.id": id, "gen_ai.agent.name": "support"}, Resource: map[string]any{}}
			if from != "" {
				sp.Attrs["weft.resumed_from"] = from
			}
			if maps.Copy(sp.Attrs, attrs); attrs["error.type"] != nil {
				sp.StatusCode = 2
			}
			if err := db.Write(t.Context(), obsdb.Batch{Spans: []obsdb.Span{sp}}); err != nil {
				t.Fatal(err)
			}
		}
		waits := map[string]any{"weft.run.pending": int64(1)}
		run(1, "a1", "", -10*time.Minute, 4*time.Second, waits)
		run(2, "a2", "a1", 10*time.Minute, 3*time.Second, waits)
		run(3, "a3", "a2", 70*time.Minute, 2*time.Second, nil) // 9 s, in the second hour
		run(4, "b1", "", 5*time.Minute, 5*time.Second, waits)
		run(5, "b2", "b1", 20*time.Minute, time.Second, map[string]any{"error.type": "max_steps"}) // 6 s, failed in the first
		run(6, "c1", "", 30*time.Minute, time.Second, nil)
		run(7, "d1", "", 40*time.Minute, 8*time.Second, waits) // waits still
		q := url.Values{"since": {at.Format(time.RFC3339)}, "until": {at.Add(2 * time.Hour).Format(time.RFC3339)}, "buckets": {"2"}}.Encode()

		type bucket struct {
			Runs     int
			Duration *statsPercentiles `json:"duration_ms"`
		}
		is := func(of string, got *statsPercentiles, p50, p95 float64, n int64) {
			t.Helper()
			if got == nil || *got != (statsPercentiles{p50, p95, n}) {
				t.Errorf("%s: %+v, want %v, %v over %d", of, got, p50, p95, n)
			}
		}
		var total struct {
			Total  bucket
			Series []bucket
		}
		want200(t, h, "/v1/stats?by=total&"+q, &total)
		if total.Total.Runs != 4 {
			t.Errorf("%d runs, want 4", total.Total.Runs)
		}
		is("total", total.Total.Duration, 6000, 9000, 3)
		is("the first hour", total.Series[0].Duration, 1000, 6000, 2)
		is("the second", total.Series[1].Duration, 9000, 9000, 1)
		groups := func(query string) statsGroup {
			var page statsBody
			want200(t, h, "/v1/stats?"+query+"&"+q, &page)
			if len(page.Groups) != 1 {
				t.Fatalf("%s: %+v", query, page.Groups)
			}
			return page.Groups[0]
		}
		agent := groups("by=agent")
		is("by=agent", agent.DurationMS, 6000, 9000, 3)
		is("its outcomes", agent.Outcomes.DurationMS, 6000, 9000, 3)
		is("by=agent, those that succeeded", groups("by=agent&status=succeeded").DurationMS, 1000, 9000, 2)
		is("by=error_type", groups("by=error_type").DurationMS, 6000, 6000, 1)
	})
}
