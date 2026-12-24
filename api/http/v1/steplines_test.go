package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// readCount counts the reads of a store a page of steps makes, and those
// of a run's input among them.
type readCount struct {
	obsdb.DB
	reads, inputs, records atomic.Int64
}

func (c *readCount) Run(ctx context.Context, id string) (obsdb.RunDetail, error) {
	c.reads.Add(1)
	return c.DB.Run(ctx, id)
}

func (c *readCount) Runs(ctx context.Context, q obsdb.RunQuery) (obsdb.RunPage, error) {
	c.reads.Add(1)
	return c.DB.Runs(ctx, q)
}

func (c *readCount) Turn(ctx context.Context, s obsdb.SessionKey, turn string) (obsdb.TurnDetail, error) {
	c.reads.Add(1)
	return c.DB.Turn(ctx, s, turn)
}

func (c *readCount) Session(ctx context.Context, s obsdb.SessionKey) (obsdb.SessionRow, error) {
	c.reads.Add(1)
	return c.DB.Session(ctx, s)
}

func (c *readCount) StepRecords(ctx context.Context, steps []obsdb.RunSteps) (map[string]obsdb.StepRecords, error) {
	if len(steps) > 0 {
		c.reads.Add(1)
	}
	return c.count(c.DB.StepRecords(ctx, steps))
}

func (c *readCount) IssueRecords(ctx context.Context, runs []string) (map[string]obsdb.StepRecords, error) {
	c.reads.Add(1)
	return c.count(c.DB.IssueRecords(ctx, runs))
}

func (c *readCount) count(recs map[string]obsdb.StepRecords, err error) (map[string]obsdb.StepRecords, error) {
	for _, r := range recs {
		c.records.Add(int64(len(r.Spans) + len(r.Messages) + len(r.Events)))
	}
	return recs, err
}

func (c *readCount) Transcripts(ctx context.Context, runs, inputs []string) (map[string][]obsdb.TranscriptBatch, error) {
	c.reads.Add(1)
	c.inputs.Add(int64(len(inputs)))
	return c.DB.Transcripts(ctx, runs, inputs)
}

func (c *readCount) TranscriptBatches(ctx context.Context, id string) ([]obsdb.TranscriptBatch, error) {
	c.reads.Add(1)
	c.inputs.Add(1)
	return c.DB.TranscriptBatches(ctx, id)
}

func (c *readCount) RunSpans(ctx context.Context, id string) ([]obsdb.Span, error) {
	c.reads.Add(1)
	return c.DB.RunSpans(ctx, id)
}

func (c *readCount) Events(ctx context.Context, id string, after int64, limit int) (obsdb.EventPage, error) {
	c.reads.Add(1)
	return c.DB.Events(ctx, id, after, limit)
}

func (c *readCount) SessionEvents(ctx context.Context, q obsdb.SessionEventQuery) (obsdb.SessionEventPage, error) {
	c.reads.Add(1)
	return c.DB.(obsdb.SessionEventReader).SessionEvents(ctx, q)
}

func (c *readCount) ChildRuns(ctx context.Context, ids []string) (map[string][]obsdb.RunRow, error) {
	c.reads.Add(1)
	return c.DB.(obsdb.TreeReader).ChildRuns(ctx, ids)
}

func (c *readCount) RunTreeSpans(ctx context.Context, q obsdb.TreeQuery) (obsdb.RunTree, error) {
	c.reads.Add(1)
	return c.DB.(obsdb.TreeReader).RunTreeSpans(ctx, q)
}

// TestStepPageReads: a page of 100 of 2,000 steps is a few reads, one of
// them a run's input, whether the turn has 2,000 runs or one.
func TestStepPageReads(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		counted := &readCount{DB: db}
		h := New(DB(counted)).Handler()
		for _, s := range []obsdbtest.Steps{{Session: "s_runs", Turns: 1, Runs: 2_000, Steps: 1, Inputs: 200}, {Session: "s_run", Turns: 1, Runs: 1, Steps: 2_000}} {
			s.Write(t, db)
			at := "/v1/sessions/" + s.Session + "/turns/" + s.Key(0) + "/steps"
			for _, q := range []string{"?tail=1", "?from=1850&limit=100&include=spans"} {
				counted.reads.Store(0)
				counted.inputs.Store(0)
				var doc stepLines
				want200(t, h, at+q, &doc)
				if n, in := counted.reads.Load(), counted.inputs.Load(); n > 12 || in > 1 {
					t.Errorf("%s%s made %d reads, %d of an input; want at most 12 and 1", s.Session, q, n, in)
				}
				if doc.Total != 2_000 || len(doc.Steps) != 100 || doc.PrevFrom == nil {
					t.Fatalf("%s%s = %d of %d steps, prev %v", s.Session, q, len(doc.Steps), doc.Total, doc.PrevFrom)
				}
				for i, st := range doc.Steps {
					if st.Step != doc.Steps[0].Step+i || st.Status != stepOK || st.Text == nil {
						t.Fatalf("%s%s step %d = %+v", s.Session, q, i, st)
					}
					if st.Step == 1999 { // the answer
						continue
					}
					if want := fmt.Sprintf("result 0.%d", st.Step); len(st.Calls) != 1 || st.Calls[0].Status != stepOK || st.Calls[0].ResultLine == nil || *st.Calls[0].ResultLine != want {
						t.Fatalf("%s%s step %d calls %+v, want the result %q", s.Session, q, st.Step, st.Calls, want)
					}
				}
				if strings.Contains(q, "spans") && len(doc.Spans) != 200 {
					t.Errorf("%s%s has %d spans, want the 200 of its steps", s.Session, q, len(doc.Spans))
				}
			}
		}
	})
}

// TestIssuesReadNoOtherStep: one failed call of a run of 2,000 steps is
// read without the other steps.
func TestIssuesReadNoOtherStep(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		s := obsdbtest.Steps{Session: "s_run", Turns: 1, Runs: 1, Steps: 2_000}
		s.Write(t, db)
		run, err := db.Run(context.Background(), s.Run(0, 0))
		if err != nil {
			t.Fatal(err)
		}
		writeHand(t, db, run.ID, run.Started, map[string]any{"weft.session.id": "s_run", "weft.turn": 1},
			[]handRec{ev(1_000_000, `{"type":"tool_finish","seq":2,"call_id":"bad","name":"look","content":"no such order","is_error":true}`)},
			obsdb.Span{TraceID: run.TraceID, SpanID: "00000000000000f1", Name: "execute_tool look", StatusCode: 2, Start: run.Started, End: run.Started, Attrs: map[string]any{
				"gen_ai.operation.name": "execute_tool", "gen_ai.tool.call.id": "bad", "weft.tool.seq": 1, "error.type": "tool_error", "weft.step.index": 700}})
		counted := &readCount{DB: db}
		var doc issuesDoc
		want200(t, New(DB(counted)).Handler(), "/v1/runs/"+run.ID+"/issues", &doc)
		if len(doc.Issues) != 1 || doc.Issues[0].line() != "tool_failed bad@700: no such order" {
			t.Errorf("issues = %+v", doc.Issues)
		}
		if n := counted.records.Load(); n == 0 || n > 10 {
			t.Errorf("read %d records for one issue", n)
		}
	})
}

// TestStepPages: the pages hold every step once, in order, and point at
// each other; a tool keeps the steps that called it.
func TestStepPages(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		h := New(DB(db)).Handler()
		s := obsdbtest.Steps{Session: "s", Turns: 1, Runs: 25, Steps: 1, Inputs: 25}
		s.Write(t, db)
		at := "/v1/sessions/s/turns/" + s.Key(0) + "/steps"
		var got []int
		for from := 0; ; {
			var doc stepLines
			want200(t, h, fmt.Sprintf("%s?limit=10&from=%d", at, from), &doc)
			for _, st := range doc.Steps {
				got = append(got, st.Step)
			}
			if (doc.PrevFrom == nil) != (from == 0) || doc.PrevFrom != nil && *doc.PrevFrom != from-10 {
				t.Errorf("the page from %d has the one before it at %v", from, doc.PrevFrom)
			}
			if doc.NextFrom == nil {
				break
			}
			from = *doc.NextFrom
		}
		if len(got) != 25 || !slices.IsSorted(got) || got[24] != 24 {
			t.Errorf("the pages hold steps %v", got)
		}
		var calls, none stepLines
		want200(t, h, at+"?tool=LOOK&tail=1&limit=5", &calls)
		if calls.Total != 24 || len(calls.Steps) != 5 || calls.Steps[4].Step != 23 {
			t.Errorf("the steps that called it: %d, the last page %+v", calls.Total, calls.Steps)
		}
		if want200(t, h, at+"?tool=nope", &none); none.Total != 0 || none.Steps == nil {
			t.Errorf("no step called it: %+v", none)
		}
		for _, q := range []string{"?tail=1&from=3", "?limit=0", "?from=x", "?include=all"} {
			if code, _, body := get(t, h, "/weftbase"+at+q); code != http.StatusBadRequest {
				t.Errorf("%s = %d %s", q, code, body)
			}
		}
	})
}

// TestStepLinesBothAddresses: a step of a session has one line, at its
// turn's address and at its run's.
func TestStepLinesBothAddresses(t *testing.T) {
	for _, fixture := range []string{"step_retried", "session_turns", "session_nested", "wait_closed", "subagent_child", "ledger_turn"} {
		t.Run(fixture, func(t *testing.T) {
			eachStore(t, func(t *testing.T, db obsdb.DB) {
				h, n := contractServer(t, db, fixture), 0
				eachTurn(t, h, func(at string, turn turnRow) {
					var doc stepLines
					want200(t, h, at+"/steps", &doc)
					for _, st := range doc.Steps {
						var alone stepLines
						want200(t, h, "/v1/runs/"+esc(st.RunID)+"/steps", &alone)
						var run runRow
						want200(t, h, "/v1/runs/"+esc(st.RunID), &run)
						i := slices.IndexFunc(alone.Steps, func(o stepLine) bool { return o.Step-run.OwnFirstStep+*run.FirstStep == st.Step })
						if i < 0 {
							t.Errorf("run %s has no step %d of turn %s", st.RunID, st.Step, turn.Key)
							continue
						}
						alone.Steps[i].Step = st.Step // a resume counts its own from 0
						a, _ := json.Marshal(st)
						b, _ := json.Marshal(alone.Steps[i])
						if n++; string(a) != string(b) {
							t.Errorf("step %d of turn %s reads\n%s\nat its run's address\n%s", st.Step, turn.Key, a, b)
						}
					}
				})
				if n == 0 {
					t.Error("no step compared")
				}
			})
		})
	}
}

// eachTurn calls f with every stored turn and its path.
func eachTurn(t *testing.T, h http.Handler, f func(at string, turn turnRow)) {
	t.Helper()
	var list struct{ Sessions []sessionRow }
	want200(t, h, "/v1/sessions?limit=200", &list)
	for _, s := range list.Sessions {
		var turns turnsDoc
		path, ns := "/v1/sessions/"+esc(s.ID)+"/turns", ""
		if s.Namespace != "" {
			ns = "?namespace=" + esc(s.Namespace)
		}
		want200(t, h, path+ns, &turns)
		for _, turn := range turns.Turns {
			if ns == "" {
				f(path+"/"+esc(turn.Key), turn)
			}
		}
	}
}

// TestCallStatus: what a call's records say of it, one row per rule, the
// first that holds.
func TestCallStatus(t *testing.T) {
	span := func(status int, errorType string, more ...any) *obsdb.Span {
		sp := &obsdb.Span{TraceID: strings.Repeat("cd", 16), SpanID: "00000000000000c1", ParentSpanID: "00000000000000aa", Name: "execute_tool t", StatusCode: status,
			Attrs: map[string]any{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "t", "gen_ai.tool.call.id": "c", "weft.step.index": 0}}
		if errorType != "" {
			sp.Attrs["error.type"] = errorType
		}
		for i := 0; i < len(more); i += 2 {
			sp.Attrs[more[i].(string)] = more[i+1]
		}
		return sp
	}
	result := func(text string, isError bool) string {
		return fmt.Sprintf(`{"type":"tool_finish","call_id":"c","name":"t","content":%q,"is_error":%v}`, text, isError)
	}
	for _, c := range []struct {
		name   string
		finish string // the call's event after its start
		span   *obsdb.Span
		waits  bool // run_finish names it as waiting
		live   bool // the run goes on
		want   string
	}{
		{name: "an open wait", waits: true, want: "waiting"},
		{name: "denied by a rule", span: span(2, "DENIED"), finish: result("denied: no", true), want: "denied"},
		{name: "refused before it ran", span: span(2, "DENIED", "weft.tool.denied", true, "weft.tool.denied_by", "rule"), want: "denied"},
		{name: "a result that says the outcome is unknown", finish: result("OUTCOME_UNKNOWN: the worker died", true), span: span(2, "tool_error"), want: "unknown"},
		{name: "an error", finish: result("no such order", true), span: span(2, "tool_error"), want: "error"},
		{name: "an error the span calls a timeout", finish: result("too slow", true), span: span(2, "timeout"), want: "error"},
		{name: "a result", finish: result("found", false), want: "ok"},
		{name: "timed out, no result", span: span(2, "timeout"), want: "unknown"},
		{name: "the server went away, no result", span: span(2, "mcp_transport"), want: "unknown"},
		{name: "cut off, no result", span: span(2, "context.Canceled"), want: "unknown"},
		{name: "past the deadline, no result", span: span(2, "context.DeadlineExceeded"), want: "unknown"},
		{name: "failed, no result", span: span(2, "tool_error"), want: "error"},
		{name: "ended, no result", span: span(1, ""), want: "ok"},
		{name: "still running", live: true, want: "running"},
		{name: "nothing after its start", want: "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, db obsdb.DB) {
				now := time.Now().UTC()
				recs := []handRec{ev(0, `{"type":"run_start","id":"r"}`), ev(1, `{"type":"step_start","index":0}`),
					ev(2, `{"type":"tool_start","call_id":"c","name":"t","args":{"a":1}}`)}
				if c.finish != "" {
					recs = append(recs, ev(3, c.finish))
				}
				if !c.live {
					end := `{"type":"run_finish","steps":1}`
					if c.waits {
						end = `{"type":"run_finish","steps":1,"tool_approvals":[{"call":{"type":"tool_call","id":"c","name":"t","args":{"a":1}}}]}`
					}
					recs = append(recs, ev(4, `{"type":"step_finish","index":0,"reason":"tool_calls"}`), ev(5, end))
				}
				var spans []obsdb.Span
				if c.span != nil {
					sp := *c.span
					sp.Start, sp.End = now, now.Add(time.Millisecond)
					spans = append(spans, sp)
				}
				if !c.live {
					root := obsdb.Span{TraceID: strings.Repeat("cd", 16), SpanID: "00000000000000aa", Name: "invoke_agent hand", StatusCode: 1,
						Start: now, End: now.Add(time.Second), Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.steps": 1}}
					if c.waits {
						root.Attrs["weft.run.pending"] = 1
					}
					spans = append(spans, root)
				}
				writeHand(t, db, "r", now, map[string]any{}, recs, spans...)
				var doc stepLines
				body := want200(t, New(DB(db)).Handler(), "/v1/runs/r/steps", &doc)
				if len(doc.Steps) != 1 || len(doc.Steps[0].Calls) != 1 || doc.Steps[0].Calls[0].Status != c.want {
					t.Errorf("want the call %s: %s", c.want, body)
				}
			})
		})
	}
}

// TestSessionStepLines: the calls of a session's step as weft records
// them — decided, answered in the next step, still open — and the session
// a call started.
func TestSessionStepLines(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		ctx := context.Background()
		r := newRealSessions(t, db, &otel.ContentConfig{})
		child := obsdbtest.Define(t, "clerk", r.agent("clerk", []wefttest.Step{wefttest.Say("refunded")}))
		lead := obsdbtest.Define(t, "lead", r.agent("lead", []wefttest.Step{
			wefttest.ToolCalls(orderCall("refund", "c1", "A-1"), orderCall("email", "c2", "A-1")),
			wefttest.ToolCalls(wefttest.Call{Name: "clerk", ID: "h1", Args: `{"prompt":"refund A-1"}`}),
			wefttest.Say("done")},
			heldTool("refund", core.RequireApproval()), heldTool("email", core.RequireApproval())), thread.Subagent("clerk", "Ask the clerk.", child, thread.ToolPolicy(core.NoApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{lead})
		s := r.Start("", "s", lead)
		r.Send(s, "Refund it.")
		r.Idle()
		var turns turnsDoc
		r.get("/v1/sessions/s/turns", &turns)
		at := "/v1/sessions/s/turns/" + turns.Turns[0].Key + "/steps"
		lines := func() string {
			var doc stepLines
			r.get(at, &doc)
			out := ""
			for _, st := range doc.Steps {
				out += fmt.Sprintf("%d %s %d:", st.Step, st.Status, st.Issues)
				for _, c := range st.Calls {
					line := "-"
					if c.ResultLine != nil {
						line = *c.ResultLine
					}
					if out += fmt.Sprintf(" %s %s %q", c.CallID, c.Status, line); c.Args == nil {
						t.Errorf("call %s has no arguments", c.CallID)
					}
					for _, w := range c.Waits {
						out += " " + w.State
					}
					if c.Child != nil {
						if c.Child.SessionID != r.Child(s) {
							t.Errorf("call %s started %+v", c.CallID, c.Child)
						}
						out += " +session"
					}
				}
				out += "\n"
			}
			return out
		}
		if got, want := lines(), "0 waiting 0: c1 waiting \"-\" waiting c2 waiting \"-\" waiting\n"; got != want {
			t.Errorf("while it waits:\n%swant\n%s", got, want)
		}
		r.Must(r.Decide(s, "c1").Approve(ctx, thread.Actor("ann")))
		r.Must(r.Decide(s, "c2").Deny(ctx, "no mail", thread.Actor("ben")))
		r.Idle()
		got := lines()
		want := "0 ok 1: c1 ok \"refund A-1\" approved c2 denied "
		if !strings.HasPrefix(got, want) || !strings.Contains(got, "\n1 ok 0: h1 ok ") || !strings.Contains(got, "+session\n2 ok 0:\n") {
			t.Errorf("once decided:\n%s", got)
		}
	})
}

// TestTakeResults: a call id that repeats has each step's own result, and
// a step whose messages a compaction dropped takes nobody else's.
func TestTakeResults(t *testing.T) {
	step := func(ids ...string) *madeStep {
		m := &madeStep{calls: &stepCalls{of: map[string]*stepToolCall{}}}
		for _, id := range ids {
			m.calls.call(id, "t")
		}
		return m
	}
	turn := func(id, result string) []core.Message {
		return []core.Message{
			{Role: core.RoleAssistant, Content: []core.Part{core.ToolCallPart{ID: id, Name: "t", Args: json.RawMessage(`{}`)}}},
			{Role: core.RoleTool, Content: []core.Part{core.ToolResultPart{CallID: id, Name: "t", Content: result}}}}
	}
	body, err := json.Marshal(slices.Concat(turn("a", "first"), turn("b", "second"), turn("a", "fourth")))
	if err != nil {
		t.Fatal(err)
	}
	first, second, third, fourth := step("a"), step("b"), step("gone"), step("a")
	takeResults([]obsdb.TranscriptBatch{{Input: true, Messages: body}}, []*madeStep{first, second, third, fourth})
	for i, c := range []struct {
		m    *madeStep
		want string
	}{{first, "first"}, {second, "second"}, {third, ""}, {fourth, "fourth"}} {
		got := ""
		for _, call := range c.m.calls.of {
			if call.Result != nil {
				got = call.Result.Content
			}
		}
		if got != c.want {
			t.Errorf("step %d has the result %q, want %q", i+1, got, c.want)
		}
	}
	// A page of the steps that called one tool leaves out the others, whose
	// calls may have the same ids.
	both := step("a", "b")
	takeResults([]obsdb.TranscriptBatch{{Input: true, Messages: body}}, []*madeStep{both})
	if c := both.calls.of["a"]; c.Result != nil {
		t.Errorf("a step of two calls has the result %q of another that made one", c.Result.Content)
	}
}

// TestStepsOfLostRun: a run whose process died while a tool worked has
// the step it was in, and nothing says what became of the call.
func TestStepsOfLostRun(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		writeHand(t, db, "r", time.Now().UTC().Add(-2*time.Hour), map[string]any{"weft.session.id": "s", "weft.turn": 1}, []handRec{
			ev(0, `{"type":"run_start","id":"r"}`),
			ev(1, `{"type":"step_start","index":0}`), ev(2, `{"type":"tool_start","call_id":"c0","name":"look","args":{}}`),
			ev(3, `{"type":"tool_finish","call_id":"c0","name":"look","content":"found"}`),
			ev(4, `{"type":"step_finish","index":0,"reason":"tool_calls","usage":{"input_tokens":10,"output_tokens":5}}`),
			ev(5, `{"type":"step_start","index":1}`), ev(6, `{"type":"tool_start","call_id":"c1","name":"print","args":{}}`)})
		h := New(DB(db)).Handler()
		var run runRow
		want200(t, h, "/v1/runs/r", &run)
		var turns turnsDoc
		want200(t, h, "/v1/sessions/s/turns", &turns)
		if run.Steps != 2 || turns.Turns[0].Steps != 2 {
			t.Errorf("the run says %d steps, its turn %d; two were begun", run.Steps, turns.Turns[0].Steps)
		}
		turn := "/v1/sessions/s/turns/" + turns.Turns[0].Key + "/steps"
		for _, at := range []string{turn, "/v1/runs/r/steps"} {
			var one struct{ Step int }
			want200(t, h, at+"/1", &one)
			var doc stepLines
			body := want200(t, h, at, &doc)
			if doc.Total != 2 || len(doc.Steps) != 2 || doc.Steps[0].Status != stepOK || doc.Steps[0].Usage.InputTokens != 10 || doc.Steps[1].Status != stepUnknown ||
				len(doc.Steps[1].Calls) != 1 || doc.Steps[1].Calls[0].Status != stepUnknown || doc.Steps[0].Calls[0].Status != stepOK {
				t.Errorf("%s = %s", at, body)
			}
		}
	})
}
