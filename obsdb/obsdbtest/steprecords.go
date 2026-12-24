package obsdbtest

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// stepRecords: a turn of runs of one step, whose calls ran after them, a
// step that was cut off and tried again, and a run of several steps.
func stepRecords(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		turn := Steps{Session: "s_steps", Turns: 2, Runs: 4, Steps: 1}
		turn.Write(t, db)
		run := Steps{Session: "s_run", Turns: 1, Runs: 1, Steps: 6}
		run.Write(t, db)
		// The second step's first attempt: a run of the same step, before,
		// that no model answered.
		stored, err := db.Run(ctx(), turn.Run(0, 1))
		if err != nil {
			t.Fatal(err)
		}
		cut := map[string]any{"weft.run.id": "cut", "weft.session.id": turn.Session, "weft.turn": int64(1), "gen_ai.agent.name": "bench"}
		event := func(pos int64, typ, body string, step bool) obsdb.Record {
			a := map[string]any{"weft.record": "event", "weft.event.type": typ, "weft.event.pos": pos}
			if step {
				a["weft.step.index"] = int64(1)
			}
			for k, v := range cut {
				a[k] = v
			}
			return obsdb.Record{Time: stored.Started.Add(-1), EventName: "weft.event", Service: "bench", TraceID: turn.Key(0), Body: body, Attrs: a}
		}
		if err := db.Write(ctx(), obsdb.Batch{Records: []obsdb.Record{
			event(0, "run_start", `{"type":"run_start","id":"cut"}`, false),
			event(1, "step_start", `{"type":"step_start","index":1}`, true),
		}}); err != nil {
			t.Fatal(err)
		}
		CheckStepRecords(t, db)

		got, err := db.StepRecords(ctx(), []obsdb.RunSteps{{Run: turn.Run(0, 1), From: 1, To: 2}, {Run: "cut", From: 1, To: 2},
			{Run: run.Run(0, 0), From: 2, To: 4}, {Run: turn.Run(1, 0), From: 5, To: 9}, {Run: "nope", From: 0, To: 9}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 {
			t.Errorf("%d runs have records of the steps, want 3", len(got))
		}
		if r := got[turn.Run(0, 1)]; len(r.Spans) != 2 || r.Spans[1].Name != "execute_tool lookup" || len(r.Messages) != 1 {
			t.Errorf("the answered attempt's records = %+v, want its chat span, its call's and its message", r)
		}
		if r := got["cut"]; len(r.Spans) != 0 || len(r.Events) != 2 {
			t.Errorf("the attempt cut off has %d spans, %d events; want none and 2", len(r.Spans), len(r.Events))
		}
		if r := got[run.Run(0, 0)]; len(r.Spans) != 4 || len(r.Messages) != 4 || len(r.Events) != 9 {
			t.Errorf("two steps of six = %d spans, %d messages, %d events; want 4, 4, 9", len(r.Spans), len(r.Messages), len(r.Events))
		}
		if none, err := db.StepRecords(ctx(), nil); err != nil || len(none) != 0 {
			t.Errorf("no steps = %v, %v", none, err)
		}
		// A message sent into the run, reported twice.
		steer := event(2, "steered", `{"type":"steered","run_id":"cut","seq":3,"step":1,"messages":[]}`, true)
		for range 2 {
			if err := db.Write(ctx(), obsdb.Batch{Records: []obsdb.Record{steer}}); err != nil {
				t.Fatal(err)
			}
		}
		CheckStepRecords(t, db)
		if got, err := db.Steered(ctx(), []string{"cut", run.Run(0, 0)}); err != nil || len(got) != 1 || len(got["cut"]) != 1 || got["cut"][0].Pos != 2 {
			t.Errorf("Steered = %+v, %v, want the run's one", got, err)
		}
	}
}

// CheckStepRecords holds DB.StepRecords of every stored run, step by step
// and several at once, to what the reads of a whole run say.
func CheckStepRecords(t *testing.T, db obsdb.DB) {
	t.Helper()
	page, err := db.Runs(ctx(), obsdb.RunQuery{ParentRunID: "*", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var firsts []obsdb.RunSteps
	singly := map[string]obsdb.StepRecords{}
	for _, r := range page.Runs {
		whole := wholeRun(t, db, r.ID)
		first := max(r.FirstStep, 0)
		for _, s := range []obsdb.RunSteps{{Run: r.ID, From: first, To: first + 1}, {Run: r.ID, From: first + 1, To: first + 2},
			{Run: r.ID, From: first + 1, To: first + 4}, {Run: r.ID, From: 0, To: math.MaxInt32}, {Run: r.ID, From: -1, To: 1}, {Run: r.ID, From: -1, To: math.MaxInt32}} {
			got, err := db.StepRecords(ctx(), []obsdb.RunSteps{s})
			if err != nil {
				t.Fatal(err)
			}
			want := stepsOf(whole, s, first)
			_, has := got[r.ID]
			if has != (len(want.Spans)+len(want.Messages)+len(want.Events) > 0) || !sameRecords(got[r.ID], want) {
				t.Errorf("StepRecords(%+v) =\n%s\nwant\n%s", s, dump(got[r.ID]), dump(want))
			}
			if s.To == first+1 {
				firsts, singly[r.ID] = append(firsts, s), want
			}
		}
	}
	var ids []string
	steered := map[string][]obsdb.PosEvent{}
	for _, r := range page.Runs {
		ids = append(ids, r.ID)
		for _, e := range wholeRun(t, db, r.ID).Events {
			if strings.Contains(string(e.Event), `"type":"steered"`) {
				steered[r.ID] = append(steered[r.ID], e)
			}
		}
	}
	issues, err := db.IssueRecords(ctx(), append(ids, "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		whole := wholeRun(t, db, id)
		if got, want := obsdb.SpanIssues(issues[id].Spans), obsdb.SpanIssues(whole.Spans); !reflect.DeepEqual(got, want) {
			t.Errorf("run %s: the issues of IssueRecords = %+v, of the whole run %+v", id, got, want)
		}
		var failed []obsdb.PosEvent
		for _, e := range whole.Events {
			if strings.Contains(string(e.Event), `"tool_finish"`) && strings.Contains(string(e.Event), `"is_error":true`) {
				failed = append(failed, e)
			}
		}
		if !reflect.DeepEqual(issues[id].Events, failed) {
			t.Errorf("run %s: the failed results of IssueRecords = %+v, of the whole run %+v", id, issues[id].Events, failed)
		}
	}
	if got, err := db.Steered(ctx(), append(ids, "unknown")); err != nil || !reflect.DeepEqual(got, steered) {
		t.Errorf("Steered = %+v, %v, want %+v", got, err, steered)
	}
	all, err := db.StepRecords(ctx(), firsts)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range firsts {
		if !sameRecords(all[s.Run], singly[s.Run]) {
			t.Errorf("the step of %s among others =\n%s\nwant\n%s", s.Run, dump(all[s.Run]), dump(singly[s.Run]))
		}
	}
}

func wholeRun(t *testing.T, db obsdb.DB, id string) (out obsdb.StepRecords) {
	t.Helper()
	var err error
	if out.Spans, err = db.RunSpans(ctx(), id); err != nil {
		t.Fatal(err)
	}
	if out.Messages, err = db.TranscriptBatches(ctx(), id); err != nil {
		t.Fatal(err)
	}
	for after := int64(-1); ; {
		page, err := db.Events(ctx(), id, after, 1000)
		if err != nil {
			t.Fatal(err)
		}
		out.Events = append(out.Events, page.Events...)
		if page.NextAfter == nil {
			return out
		}
		after = *page.NextAfter
	}
}

// stepsOf picks the steps out of a whole run whose first is first.
func stepsOf(whole obsdb.StepRecords, s obsdb.RunSteps, first int) (out obsdb.StepRecords) {
	in := func(step int) bool { return step >= s.From && step < s.To }
	for _, sp := range whole.Spans {
		if in(obsdb.DeriveSpan(sp).Step) {
			out.Spans = append(out.Spans, sp)
		}
	}
	for _, b := range whole.Messages {
		if !b.Input && in(b.Step) {
			out.Messages = append(out.Messages, b)
		}
	}
	on := s.From <= first
	for _, e := range whole.Events {
		var h struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
		}
		_ = json.Unmarshal(e.Event, &h)
		start := h.Type == "step_start"
		on = on || start && in(h.Index)
		if on {
			out.Events = append(out.Events, e)
		}
		if start && h.Index >= s.To {
			break
		}
	}
	return out
}

func sameRecords(a, b obsdb.StepRecords) bool {
	id := func(s obsdb.Span) string { return s.TraceID + s.SpanID }
	return slices.EqualFunc(a.Spans, b.Spans, func(p, q obsdb.Span) bool { return id(p) == id(q) }) &&
		slices.EqualFunc(a.Messages, b.Messages, func(p, q obsdb.TranscriptBatch) bool { return reflect.DeepEqual(p, q) }) &&
		slices.EqualFunc(a.Events, b.Events, func(p, q obsdb.PosEvent) bool {
			return p.Pos == q.Pos && p.Time.Equal(q.Time) && string(p.Event) == string(q.Event) && p.Content == q.Content && p.TruncatedBytes == q.TruncatedBytes
		})
}

func dump(r obsdb.StepRecords) string {
	out := ""
	for _, s := range r.Spans {
		out += "span " + s.Name + " " + s.SpanID + "\n"
	}
	for _, b := range r.Messages {
		out += "messages " + string(b.Messages) + "\n"
	}
	for _, e := range r.Events {
		out += "event " + string(e.Event) + "\n"
	}
	return out
}

// begunSteps: a run has the steps that were begun, counted from its
// first, in whatever order the records come and whichever of them says so.
func begunSteps(open func(t *testing.T) obsdb.DB) func(*testing.T) {
	return func(t *testing.T) {
		db := open(t)
		step := func(run string, pos int64, typ string, index int) obsdb.Record {
			return record(run, "event", typ, pos, fmt.Sprintf(`{"type":%q,"index":%d}`, typ, index), map[string]any{"weft.step.index": int64(index)})
		}
		start := func(run string) obsdb.Record {
			return record(run, "event", "run_start", 0, fmt.Sprintf(`{"type":"run_start","id":%q}`, run), nil)
		}
		messages := func(run string, pos int64, index int, more map[string]any) obsdb.Record {
			more["weft.step.index"] = int64(index)
			return record(run, "messages", "", pos, `[{"role":"user","content":[{"type":"text","text":"hi"}]}]`, more)
		}
		for _, b := range []obsdb.Batch{
			{Records: []obsdb.Record{step("lost", 4, "step_finish", 5), step("done", 2, "step_finish", 0), start("said"),
				messages("said", 0, 0, map[string]any{"weft.messages.input": true})}},
			{Records: []obsdb.Record{step("lost", 5, "step_start", 6), step("lost", 1, "step_start", 4), start("tried"), start("asked"), start("named"), start("none")}},
			{Records: []obsdb.Record{step("lost", 2, "step_finish", 4), step("tried", 1, "step_start", 3), step("done", 1, "step_start", 0),
				record("done", "event", "run_finish", 9, `{"type":"run_finish","steps":3}`, nil),
				record("asked", "request", "", 0, `{}`, map[string]any{"weft.request.index": int64(0), "weft.step.index": int64(0)}),
				messages("said", 1, 1, map[string]any{}),
				messages("none", 0, 0, map[string]any{"weft.messages.input": true})},
				Spans: []obsdb.Span{{TraceID: hex16("begun/1") + hex16("begun/2"), SpanID: hex16("begun/3"), Name: "chat m", Start: at(0), End: at(time.Second),
					Attrs: map[string]any{"gen_ai.operation.name": "chat", "weft.run.id": "named", "weft.step.index": int64(1)}}}},
		} {
			if err := db.Write(ctx(), b); err != nil {
				t.Fatal(err)
			}
		}
		// A run whose end came says how many steps were answered.
		for run, want := range map[string][2]int{"lost": {3, 2}, "tried": {1, 0}, "done": {3, 3}, "asked": {1, 0}, "said": {2, 0}, "named": {1, 0}, "none": {0, 0}} {
			got, err := db.Run(ctx(), run)
			if err != nil {
				t.Fatal(err)
			}
			if got.Steps != want[0] || got.AnsweredSteps != want[1] {
				t.Errorf("run %s has %d steps, %d answered; want %d, %d", run, got.Steps, got.AnsweredSteps, want[0], want[1])
			}
		}
	}
}
