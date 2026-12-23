package turns

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

var (
	t0  = time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	key = obsdb.SessionKey{Namespace: "acme", ID: "s_1"}
)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

// step is a run of a session's turn: one model step that began at sec.
func step(id string, turn, index, sec int, stopped string) obsdb.RunRow {
	return obsdb.RunRow{ID: id, TraceID: fmt.Sprint("trace", turn), Namespace: key.Namespace, SessionID: key.ID, Turn: turn,
		FirstStep: index, Steps: 1, StoppedBy: stopped, Status: obsdb.StatusSucceeded, Started: at(sec), LastSeen: at(sec),
		Usage: core.Usage{InputTokens: 1}}
}

func event(turn, kind, body string, sec int) obsdb.SessionEvent {
	return obsdb.SessionEvent{Session: key, TurnKey: "trace" + turn, RunID: "t:" + turn, Turn: int(turn[0] - '0'), Kind: obsdb.RecordThread,
		Name: "weft.thread." + kind, Body: []byte(body), Time: at(sec)}
}

// words is the turns in short: number, status, and each run at its step.
func words(ts []*turn) string {
	var out []string
	for _, t := range ts {
		s := fmt.Sprint(t.Number, " ", t.Status)
		for _, r := range t.Runs {
			s += fmt.Sprint(" ", r.ID, "@", r.FirstStep)
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

// TestFoldTurns: the runs and events of a session, in any order, make
// the same turns.
func TestFoldTurns(t *testing.T) {
	with := func(r obsdb.RunRow, f func(*obsdb.RunRow)) obsdb.RunRow { f(&r); return r }
	own := func(id string, sec int) obsdb.RunRow { // a run no turn numbers
		return with(step(id, 0, 0, sec, "final_answer"), func(r *obsdb.RunRow) { r.TraceID = "of-" + id })
	}
	resume := func(id, of string, turn, sec int) obsdb.RunRow {
		return with(step(id, turn, 0, sec, "final_answer"), func(r *obsdb.RunRow) { r.TraceID, r.ResumedFrom = "of-"+id, of })
	}
	parked := with(step("r1", 1, 0, 1, "parked"), func(r *obsdb.RunRow) { r.Pending = 2 })
	request := `{"at":"2026-12-23T09:00:01Z","expiry":"2026-12-23T10:00:00Z"}`
	const called = "calls_returned"
	for _, c := range []struct {
		name   string
		runs   []obsdb.RunRow
		events []obsdb.SessionEvent
		now    int
		want   string
	}{
		{"steps of one turn", []obsdb.RunRow{step("a", 1, 0, 1, called), step("b", 1, 1, 2, "final_answer")}, nil, 100, "1 succeeded a@0 b@1"},
		{"a call may be running", []obsdb.RunRow{step("a", 1, 0, 1, called)}, nil, 10, "1 running a@0"},
		{"nothing came after its calls", []obsdb.RunRow{step("a", 1, 0, 1, called)}, nil, 100, "1 unknown a@0"},
		{"a later turn began", []obsdb.RunRow{step("a", 1, 0, 1, called), step("b", 2, 0, 2, "final_answer")}, nil, 100, "1 ended a@0; 2 succeeded b@0"},
		{"interrupted by a message", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "interrupt", `{"target":"run"}`, 2)}, 10, "1 ended a@0"},
		{"waiting", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2)}, 100, "1 waiting a@0"},
		{"its approval expired", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2)}, 7200, "1 unknown a@0"},
		{"a parked run", []obsdb.RunRow{parked}, nil, 100, "1 waiting r1@0"},
		{"canceled, then answered",
			[]obsdb.RunRow{with(step("a", 1, 0, 1, "canceled"), func(r *obsdb.RunRow) { r.Status, r.ErrorType, r.Steps = obsdb.StatusFailed, "cancelled", 0 }),
				step("b", 1, 0, 2, "final_answer")}, nil, 100, "1 succeeded a@0 b@0"},
		{"failed", []obsdb.RunRow{with(step("a", 1, 0, 1, ""), func(r *obsdb.RunRow) { r.Status = obsdb.StatusFailed })}, nil, 100, "1 failed a@0"},
		{"resumed twice", []obsdb.RunRow{parked, with(resume("r2", "r1", 1, 5), func(r *obsdb.RunRow) { r.Pending = 1 }), resume("r3", "r2", 1, 9)},
			nil, 100, "1 succeeded r1@0 r2@1 r3@2"},
		{"resumed on a machine whose clock is behind", []obsdb.RunRow{parked, resume("r2", "r1", 1, 0)}, nil, 100, "1 succeeded r1@0 r2@1"},
		{"a resume whose first run is gone", []obsdb.RunRow{resume("r2", "r1", 1, 5)}, nil, 100, "1 succeeded r2@0"},
		{"runs that resume each other", []obsdb.RunRow{resume("r1", "r2", 1, 1), resume("r2", "r1", 1, 2)}, nil, 100, "1 succeeded r1@0; 1 succeeded r2@0"},
		{"no numbers", []obsdb.RunRow{own("x", 1), own("y", 2)}, nil, 100, "0 succeeded x@0; 0 succeeded y@0"},
		{"deleted and started again", []obsdb.RunRow{step("a", 1, 0, 1, "final_answer"),
			with(step("b", 1, 0, 9, "final_answer"), func(r *obsdb.RunRow) { r.TraceID = "again" })}, nil, 100, "1 succeeded a@0; 1 succeeded b@0"},
		{"one trace of an app holds two turns", []obsdb.RunRow{step("a", 1, 0, 1, "final_answer"),
			with(step("b", 2, 0, 2, "final_answer"), func(r *obsdb.RunRow) { r.TraceID = "trace1" })}, nil, 100, "1 succeeded a@0; 2 succeeded b@0"},
		{"a dropped message", []obsdb.RunRow{step("a", 1, 0, 1, "final_answer"), step("c", 3, 0, 3, "final_answer")},
			[]obsdb.SessionEvent{event("2", "receipt", `{"state":"queued","minted_run":"t:2"}`, 2), event("2", "receipt", `{"state":"dropped","minted_run":"t:2"}`, 50)},
			100, "1 succeeded a@0; 2 dropped; 3 succeeded c@0"},
		{"a message dropped into another's turn", []obsdb.RunRow{step("a", 1, 0, 1, "final_answer")},
			[]obsdb.SessionEvent{event("2", "receipt", `{"state":"dropped","minted_run":"t:9"}`, 50)}, 100, "1 succeeded a@0"},
	} {
		for seed := range uint64(4) {
			rng := rand.New(rand.NewPCG(seed, 28)) //nolint:gosec // a fixed order, not a secret
			runs, events := slices.Clone(c.runs), slices.Clone(c.events)
			rng.Shuffle(len(runs), func(i, j int) { runs[i], runs[j] = runs[j], runs[i] })
			rng.Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] })
			if got := words(foldTurns(key, runs, events, nil, Facts{}, at(c.now))); got != c.want {
				t.Errorf("%s: %s; want %s", c.name, got, c.want)
			}
		}
	}
}

// TestNestedRuns: a run a tool started is found by the call that names
// it, in its own trace, at any depth; a Subagent child of a call costs
// the turn, one of a run is in that run's usage already, and a Generate
// costs neither.
func TestNestedRuns(t *testing.T) {
	nested := func(id, parent, caller string, sec int) obsdb.RunRow {
		r := step(id, 1, 0, sec, "final_answer")
		r.ParentRunID, r.CallerRunID, r.Usage = parent, caller, core.Usage{InputTokens: 100}
		return r
	}
	rows := []obsdb.RunRow{
		step("a", 1, 0, 1, "calls_returned"), step("b", 1, 1, 5, "final_answer"),
		nested("m.q/0/q", "m.q", "", 2), nested("deep", "m.q/0/q", "", 3), nested("gen", "", "m.g", 4),
	}
	calls := []Call{{ID: "m.q", TraceID: "trace1", Step: 0}, {ID: "m.g", TraceID: "trace1", Step: 1}, {ID: "m.q", TraceID: "a fork's", Step: 7}}
	ts := foldTurns(key, rows, nil, nil, Facts{Calls: calls}, at(100))
	if len(ts) != 1 || ts[0].Usage.InputTokens != 2+100 || ts[0].Steps != 2 {
		t.Fatalf("turns = %s, usage %+v; want one of two steps and 102 tokens", words(ts), ts[0].Usage)
	}
	var got []string
	for _, n := range ts[0].nested {
		got = append(got, fmt.Sprintf("%s of %s%s at %d", n.ID, n.ParentRunID, n.CallerRunID, n.Step))
	}
	if want := []string{"m.q/0/q of a at 0", "deep of m.q/0/q at 0", "gen of b at 1"}; !slices.Equal(got, want) {
		t.Errorf("nested = %v, want %v", got, want)
	}
}

// source answers LinkSource from rows in hand.
type source struct {
	runs  []obsdb.RunRow
	calls []Call
}

func pick[T any](rows []T, in []string, of func(T) string) (out []T, _ error) {
	for _, r := range rows {
		if slices.Contains(in, of(r)) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s source) Runs(_ context.Context, ids []string) ([]obsdb.RunRow, error) {
	return pick(s.runs, ids, func(r obsdb.RunRow) string { return r.ID })
}

func (s source) TraceRuns(_ context.Context, traces []string) ([]obsdb.RunRow, error) {
	return pick(s.runs, traces, func(r obsdb.RunRow) string { return r.TraceID })
}

func (s source) Calls(_ context.Context, ids []string) ([]Call, error) {
	return pick(s.calls, ids, func(c Call) string { return c.ID })
}

func (s source) TraceCalls(_ context.Context, traces []string) ([]Call, error) {
	return pick(s.calls, traces, func(c Call) string { return c.TraceID })
}

// TestAsked: the calls of a step tried twice are the answered attempt's,
// and a call of the same id in another trace is no one's here.
func TestAsked(t *testing.T) {
	cut := step("cut", 1, 0, 1, "canceled")
	cut.Steps = 0
	src := source{[]obsdb.RunRow{cut, step("a", 1, 0, 2, "calls_returned"), step("b", 1, 1, 3, "final_answer")},
		[]Call{{ID: "m.q", TraceID: "trace1"}, {ID: "m.q", TraceID: "trace1"}, {ID: "m.q", TraceID: "trace2"}}}
	for run, want := range map[string]int{"cut": 0, "a": 1, "b": 0, "": 0, "*": 0} {
		n, err := NamesOf(context.Background(), src, run)
		if err != nil || len(n.Calls) != want || want > 0 && n.Trace != "trace1" {
			t.Errorf("NamesOf(%q) = %+v, %v; want %d calls", run, n, err, want)
		}
	}
}
