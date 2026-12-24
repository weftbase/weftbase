package obsdbtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

// Steps is a session of Turns turns, each of Runs runs of Steps model
// steps. Every step but a turn's last asks for one call, "lookup", whose
// result is "result <turn>.<step>" and a second line. With Steps 1 the
// runs are a weft session's: a call is no span of its run, and its result
// is in the next run's input alone. Otherwise each run holds its calls.
type Steps struct {
	Session            string
	Turns, Runs, Steps int
	// Inputs are how many of the newest runs, and of the oldest, have
	// their input stored; 0 is all. An input holds the 150 steps before it.
	Inputs int
}

// Key is the turn i, from 0, of the session; Run its run k.
func (s Steps) Key(i int) string {
	return obsdb.TurnTrace(obsdb.SessionKey{ID: s.Session}, fmt.Sprintf("t:%s-%d", s.Session, i+1))
}

func (s Steps) Run(i, k int) string { return fmt.Sprintf("%s%06x", s.Key(i)[:26], k) }

// Write stores the session, ended a minute ago.
func (s Steps) Write(tb testing.TB, db obsdb.DB) {
	tb.Helper()
	var b obsdb.Batch
	flush := func() {
		if err := db.Write(context.Background(), b); err != nil {
			tb.Fatal(err)
		}
		b = obsdb.Batch{}
	}
	perTurn := s.Runs * s.Steps
	const gap = 10 * time.Millisecond
	at := time.Now().UTC().Add(-time.Minute - time.Duration(s.Turns*perTurn)*gap)
	session := s.Steps == 1
	said := func(role, part string) string { return `{"role":"` + role + `","content":[` + part + `]}` }
	call := func(i, n int) string {
		return said("assistant", fmt.Sprintf(`{"type":"text","text":"Looking up %d."},{"type":"tool_call","id":"c%d_%d","name":"lookup","args":{"order_id":"A-%d"}}`, n, i, n, n))
	}
	result := func(i, n int) string { return fmt.Sprintf(`result %d.%d\nmore of it`, i, n) }
	answer := func(i, n int) string {
		return said("tool", fmt.Sprintf(`{"type":"tool_result","call_id":"c%d_%d","name":"lookup","content":"%s","is_error":false}`, i, n, result(i, n)))
	}
	total, runs := 0, s.Turns*s.Runs
	for i := range s.Turns {
		trace := s.Key(i)
		for k := range s.Runs {
			run, nth := s.Run(i, k), i*s.Runs+k
			ident := func(extra map[string]any) map[string]any {
				m := map[string]any{"weft.run.id": run, "weft.session.id": s.Session, "weft.turn": int64(i + 1), "gen_ai.agent.name": "bench"}
				for k, v := range extra {
					m[k] = v
				}
				return m
			}
			pos, msg := int64(0), int64(0)
			event := func(t time.Time, step int, typ, body string) {
				a := ident(map[string]any{"weft.record": "event", "weft.event.type": typ, "weft.event.pos": pos})
				if step >= 0 {
					a["weft.step.index"] = int64(step)
				}
				b.Records = append(b.Records, obsdb.Record{Time: t, EventName: "weft.event", Severity: 9, Service: "bench", TraceID: trace, Body: `{"type":"` + typ + `",` + body + `}`, Attrs: a})
				pos++
			}
			messages := func(t time.Time, step int, body string, input bool) {
				a := ident(map[string]any{"weft.record": "messages", "weft.step.index": int64(step), "weft.messages.index": msg})
				if input {
					a["weft.messages.input"] = true
				}
				b.Records = append(b.Records, obsdb.Record{Time: t, EventName: "weft.messages", Severity: 9, Service: "bench", TraceID: trace, Body: "[" + body + "]", Attrs: a})
				msg++
			}
			span := func(name, op string, from, to time.Time, parent string, extra map[string]any) string {
				id := fmt.Sprintf("%s%08x", trace[:8], total)
				total++
				a := ident(extra)
				a["gen_ai.operation.name"] = op
				b.Spans = append(b.Spans, obsdb.Span{TraceID: trace, SpanID: id, ParentSpanID: parent, Name: name, Kind: 1, Start: from, End: to, StatusCode: 1, Service: "bench", Attrs: a})
				return id
			}
			begin := at.Add(time.Duration(nth*s.Steps) * gap)
			event(begin, -1, "run_start", `"id":"`+run+`","agent":"bench"`)
			first := k * s.Steps
			if !session {
				first = 0
			}
			if s.Inputs == 0 || nth < s.Inputs || nth >= runs-s.Inputs {
				in := []string{said("user", fmt.Sprintf(`{"type":"text","text":"question %d"}`, i))}
				for n := max(0, k*s.Steps-150); n < k*s.Steps; n++ {
					in = append(in, call(i, n), answer(i, n))
				}
				messages(begin, first, strings.Join(in, ","), true)
			}
			stopped := "calls_returned"
			if k == s.Runs-1 {
				stopped = "final_answer"
			}
			root := span("invoke_agent bench", "invoke_agent", begin, begin.Add(time.Duration(s.Steps)*gap-time.Millisecond), "", map[string]any{
				"gen_ai.provider.name": "anthropic", "gen_ai.request.model": "claude-fable-5", "weft.run.steps": int64(s.Steps), "weft.run.stopped_by": stopped,
				"gen_ai.usage.input_tokens": int64(10 * s.Steps), "gen_ai.usage.output_tokens": int64(5 * s.Steps)})
			for j := range s.Steps {
				n, own, t := k*s.Steps+j, first+j, begin.Add(time.Duration(j)*gap)
				last := n == perTurn-1
				event(t, own, "step_start", fmt.Sprintf(`"index":%d`, own))
				span("chat claude-fable-5", "chat", t, t.Add(4*time.Millisecond), root, map[string]any{"weft.step.index": int64(own), "weft.stream": true,
					"gen_ai.provider.name": "anthropic", "gen_ai.request.model": "claude-fable-5", "gen_ai.response.model": "claude-fable-5",
					"gen_ai.usage.input_tokens": int64(10), "gen_ai.usage.output_tokens": int64(5)})
				reason := "tool_calls"
				if last {
					reason = "stop"
					messages(t, own, said("assistant", fmt.Sprintf(`{"type":"text","text":"answer %d"}`, i)), false)
				} else {
					messages(t, own, call(i, n), false)
				}
				id := fmt.Sprintf("c%d_%d", i, n)
				event(t.Add(4*time.Millisecond), own, "step_finish", fmt.Sprintf(`"index":%d,"reason":"%s","usage":{"input_tokens":10,"output_tokens":5},"latency_ms":4`, own, reason))
				if last {
					continue
				}
				if !session {
					event(t.Add(5*time.Millisecond), own, "tool_start", fmt.Sprintf(`"seq":1,"call_id":"%s","name":"lookup","args":{"order_id":"A-%d"}`, id, n))
					event(t.Add(8*time.Millisecond), own, "tool_finish", fmt.Sprintf(`"seq":1,"call_id":"%s","name":"lookup","content":"%s","is_error":false`, id, result(i, n)))
					messages(t.Add(8*time.Millisecond), own, answer(i, n), false)
				}
				as := run
				if session {
					as = "m" + run[1:] + ".c1"
				}
				span("execute_tool lookup", "execute_tool", t.Add(5*time.Millisecond), t.Add(8*time.Millisecond), root, map[string]any{"weft.run.id": as,
					"weft.step.index": int64(own), "gen_ai.tool.name": "lookup", "gen_ai.tool.call.id": id, "weft.tool.seq": int64(1), "weft.tool.result_bytes": int64(len(result(i, n)) - 1)})
				if len(b.Spans) >= 1000 {
					flush()
				}
			}
			event(begin.Add(time.Duration(s.Steps)*gap-time.Millisecond), -1, "run_finish", fmt.Sprintf(`"steps":%d,"stopped_by":"%s"`, s.Steps, stopped))
			if len(b.Records) >= 3000 {
				flush()
			}
		}
	}
	flush()
}
