package v1

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestCounts: for every contract fixture, the issues on a run, a turn, a
// session's list and a turn's steps, and the steps on a run and a turn,
// are the number of rows listed.
func TestCounts(t *testing.T) {
	const contract = "../../../obsdb/testdata/contract"
	fixtures, err := os.ReadDir(contract)
	if err != nil {
		t.Fatal(err)
	}
	all := 0
	for _, f := range fixtures {
		if _, err := os.Stat(contract + "/" + f.Name() + "/logs.json"); err != nil {
			continue // spans alone: read by the store's own suite
		}
		t.Run(f.Name(), func(t *testing.T) {
			eachStore(t, func(t *testing.T, db obsdb.DB) {
				h := contractServer(t, db, f.Name())
				list := func(path string) issuesDoc {
					var doc issuesDoc
					want200(t, h, path, &doc)
					if doc.Total != len(doc.Issues) || doc.NextOffset != nil {
						t.Errorf("%s: %d rows of %d", path, len(doc.Issues), doc.Total)
					}
					return doc
				}
				steps := func(at string, says int) {
					var doc stepLines
					want200(t, h, at+"/steps", &doc)
					if doc.Total != says {
						t.Errorf("%s says %d steps, its list has %d", at, says, doc.Total)
					}
				}
				var page struct{ Runs []runRow }
				want200(t, h, "/v1/runs?limit=200&all=1&chains=0", &page)
				for _, r := range page.Runs {
					steps("/v1/runs/"+esc(r.ID), r.Steps)
					doc := list("/v1/runs/" + esc(r.ID) + "/issues")
					if all += doc.Total; doc.Total != r.Issues {
						t.Errorf("run %s says %d issues, its list has %d: %+v", r.ID, r.Issues, doc.Total, doc.Issues)
					}
				}
				bySession := map[string]int{}
				eachTurn(t, h, func(at string, turn turnRow) {
					steps(at, turn.Steps)
					session, _, _ := strings.Cut(at, "/turns/")
					bySession[session] += turn.Issues
					doc := list(session + "/issues?turn=" + esc(turn.Key))
					if doc.Total != turn.Issues {
						t.Errorf("turn %s says %d issues, its list has %d", turn.Key, turn.Issues, doc.Total)
					}
					of := map[int]int{}
					for _, i := range doc.Issues {
						if i.TurnKey != turn.Key || i.Position != turn.Position {
							t.Errorf("an issue of turn %s reads %+v", turn.Key, i)
						}
						if i.Step != nil {
							of[*i.Step]++
						}
					}
					var steps stepLines
					want200(t, h, at+"/steps", &steps)
					for _, st := range steps.Steps {
						if st.Issues != of[st.Step] {
							t.Errorf("step %d of turn %s says %d issues, the list has %d: %+v", st.Step, turn.Key, st.Issues, of[st.Step], doc.Issues)
						}
						delete(of, st.Step)
					}
					if len(of) > 0 {
						t.Errorf("turn %s lists issues of steps it has not: %v", turn.Key, of)
					}
				})
				for session, n := range bySession {
					if doc := list(session + "/issues"); doc.Total != n {
						t.Errorf("%s lists %d issues, its turns say %d", session, doc.Total, n)
					}
				}
			})
		})
	}
	if all < 10 {
		t.Errorf("the fixtures have %d issues in all: this compared nothing", all)
	}
}

func (i issue) line() string {
	step, text := "?", "-"
	if i.Step != nil {
		step = fmt.Sprint(*i.Step)
	}
	if i.Text != nil {
		text = *i.Text
	}
	return fmt.Sprintf("%s %s@%s: %s", i.Kind, i.CallID, step, text)
}

// TestIssueRows: the kinds, each with its step, call and recorded words.
// A denial of three calls is three rows, also when a span is missing.
func TestIssueRows(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		n := 0
		span := func(name, op, id, parent string, status, step int, attrs map[string]any) obsdb.Span {
			n++
			at := now.Add(time.Duration(n) * time.Millisecond)
			sp := obsdb.Span{TraceID: strings.Repeat("cd", 16), SpanID: id, ParentSpanID: parent, Name: name, StatusCode: status, Start: at, End: at, Attrs: map[string]any{}}
			if op != "" {
				sp.Attrs["gen_ai.operation.name"] = op
			}
			if step >= 0 {
				sp.Attrs["weft.step.index"] = step
			}
			for k, v := range attrs {
				sp.Attrs[k] = v
			}
			return sp
		}
		tool := func(id, call string, status, step int, message string, attrs map[string]any) obsdb.Span {
			sp := span("execute_tool t", "execute_tool", id, "00000000000000aa", status, step, attrs)
			sp.Attrs["gen_ai.tool.call.id"], sp.Attrs["gen_ai.tool.name"], sp.StatusMessage = call, "t", message
			return sp
		}
		attempt := func(id string, k, status int, message string, attrs map[string]any) obsdb.Span {
			sp := span("attempt", "", id, "00000000000000bb", status, 0, attrs)
			sp.Attrs["weft.attempt.index"], sp.StatusMessage = k, message
			return sp
		}
		writeHand(t, db, "r", now, map[string]any{}, []handRec{ev(0, `{"type":"run_start","id":"r"}`), ev(1, `{"type":"step_start","index":0}`),
			ev(2, `{"type":"step_finish","index":0,"reason":"tool_calls"}`), ev(3, `{"type":"step_start","index":1}`)},
			attempt("0000000000000001", 1, 2, "\n  overloaded\nretry later", nil),
			attempt("0000000000000002", 2, 1, "", map[string]any{"weft.attempt.layer": "fallback"}),
			span("chat m", "chat", "00000000000000bb", "00000000000000aa", 1, 0, nil),
			tool("0000000000000003", "c1", 2, 0, "no such order", map[string]any{"error.type": "tool_error"}),
			tool("0000000000000004", "c2", 2, 0, "gave up after 5s", map[string]any{"error.type": "timeout"}),
			tool("0000000000000005", "c3", 1, 0, "", map[string]any{"weft.tool.truncated_bytes": 9, "weft.tool.args_repaired": true}),
			tool("0000000000000006", "c4", 2, 0, "not on Sundays", map[string]any{"error.type": "DENIED", "weft.tool.denied": true, "weft.tool.denied_by": "rule"}),
			tool("0000000000000007", "c5", 2, 0, "not on Sundays", map[string]any{"error.type": "DENIED", "weft.tool.denied": true, "weft.tool.denied_by": "rule"}),
			func() obsdb.Span {
				root := span("invoke_agent hand", "invoke_agent", "00000000000000aa", "", 2, -1, map[string]any{"weft.run.denied": 3, "weft.tap.panics": 2, "weft.run.steps": 1, "error.type": "model_error"})
				root.StatusMessage = "the provider said no\nand more"
				return root
			}())
		h := New(DB(db)).Handler()
		var doc issuesDoc
		want200(t, h, "/v1/runs/r/issues", &doc)
		var got []string
		for _, i := range doc.Issues {
			got = append(got, i.line())
		}
		slices.Sort(got)
		want := []string{"denied @?: -", "denied c4@0: not on Sundays", "denied c5@0: not on Sundays", "fallback @0: -", "observer_failed @?: -",
			"repaired c3@0: -", "retried @0: overloaded", "run_failed @1: the provider said no", "tool_failed c1@0: no such order",
			"truncated c3@0: -", "unknown c2@0: gave up after 5s"}
		if !slices.Equal(got, want) || doc.Total != len(want) {
			t.Errorf("issues =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		var paged []string
		for offset := 0; ; {
			var page issuesDoc
			want200(t, h, fmt.Sprintf("/v1/runs/r/issues?limit=4&offset=%d", offset), &page)
			for _, i := range page.Issues {
				paged = append(paged, i.line())
			}
			if page.NextOffset == nil {
				break
			}
			offset = *page.NextOffset
		}
		slices.Sort(paged)
		if !slices.Equal(paged, want) {
			t.Errorf("in pages of 4 =\n%s", strings.Join(paged, "\n"))
		}
	})
}

// TestSessionDenial: three calls a person denied are three issues of the
// turn and of the step that asked.
func TestSessionDenial(t *testing.T) {
	eachStore(t, func(t *testing.T, db obsdb.DB) {
		r := newRealSessions(t, db, &otel.ContentConfig{})
		def := obsdbtest.Define(t, "support", r.agent("support", []wefttest.Step{
			wefttest.ToolCalls(orderCall("refund", "c1", "A-1"), orderCall("refund", "c2", "A-2"), orderCall("refund", "c3", "A-3")), wefttest.Say("done")},
			heldTool("refund", core.RequireApproval())))
		r.Threads = obsdbtest.NewThreads(t, []*thread.Definition{def})
		s := r.Start("", "s", def)
		r.Ask(s, "refund them")
		for _, c := range []string{"c1", "c2", "c3"} {
			r.Must(r.Decide(s, c).Deny(context.Background(), "not "+c, thread.Actor("ann")))
		}
		r.Idle()
		var doc issuesDoc
		r.get("/v1/sessions/s/issues", &doc)
		var got []string
		for _, i := range doc.Issues {
			got = append(got, i.line())
		}
		if want := []string{"denied c1@0: not c1", "denied c2@0: not c2", "denied c3@0: not c3"}; !slices.Equal(got, want) {
			t.Errorf("issues = %q, want %q", got, want)
		}
		var turns turnsDoc
		r.get("/v1/sessions/s/turns", &turns)
		var steps stepLines
		r.get("/v1/sessions/s/turns/"+turns.Turns[0].Key+"/steps", &steps)
		if turns.Turns[0].Issues != 3 || steps.Steps[0].Issues != 3 || steps.Steps[1].Issues != 0 {
			t.Errorf("the turn says %d issues, its steps %d and %d; want 3, 3, 0", turns.Turns[0].Issues, steps.Steps[0].Issues, steps.Steps[1].Issues)
		}
	})
}
