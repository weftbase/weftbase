package turns

import (
	"cmp"
	"context"
	"encoding/json"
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
		FirstStep: index, Steps: 1, AnsweredSteps: 1, StoppedBy: stopped, Status: obsdb.StatusSucceeded, Started: at(sec), LastSeen: at(sec),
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
	request := `{"wait_id":"w1","at":"2026-12-23T09:00:01Z","expiry":"2026-12-23T10:00:00Z"}`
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
		{"interrupted while it waited", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2),
			event("1", "interrupt", `{"target":"boundary"}`, 3)}, 10, "1 ended a@0"},
		{"canceled while it waited", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2),
			event("1", "approval.decision", `{"wait_id":"w1","outcome":"canceled","via":"cancel"}`, 3)}, 10, "1 cancelled a@0"},
		{"interrupted by a message", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "interrupt", `{"target":"run"}`, 2)}, 10, "1 ended a@0"},
		{"waiting", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2)}, 100, "1 waiting a@0"},
		{"its approval expired", []obsdb.RunRow{step("a", 1, 0, 1, called)}, []obsdb.SessionEvent{event("1", "approval.request", request, 2)}, 7200, "1 unknown a@0"},
		{"a parked run", []obsdb.RunRow{parked}, nil, 100, "1 waiting r1@0"},
		{"canceled, then answered",
			[]obsdb.RunRow{with(step("a", 1, 0, 1, "canceled"), func(r *obsdb.RunRow) { r.Status, r.ErrorType, r.AnsweredSteps = obsdb.StatusFailed, "cancelled", 0 }),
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

// TestApprovals: what the records of a step's calls say of each
// approval, in whatever order they are read, and what the turn waits
// for.
func TestApprovals(t *testing.T) {
	const (
		w1     = `{"wait_id":"w1","call_id":"c1","tool":"pay","at":"2026-12-23T09:00:01Z","expiry":"2026-12-23T10:00:00Z"}`
		quorum = `{"wait_id":"w1","call_id":"c1","tool":"pay","quorum":2,"at":"2026-12-23T09:00:01Z","expiry":"2026-12-23T10:00:00Z"}`
		next   = `{"wait_id":"w2","revision_of":"w1","call_id":"c1","tool":"pay","at":"2026-12-23T09:00:03Z"}`
		next2  = `{"wait_id":"w2","revision_of":"w1","call_id":"c1","tool":"pay","quorum":2,"at":"2026-12-23T09:00:03Z"}`
		mint   = `{"grant_id":"g1","tool":"pay"}`
		ban    = `{"grant_id":"g1","tool":"pay","deny":true}`
		use    = `{"call_id":"c1","grant_id":"g1","outcome":"approved"}`
	)
	decide := func(outcome, more string) string {
		return `{"wait_id":"w1","call_id":"c1","outcome":"` + outcome + `"` + more + `}`
	}
	for _, c := range []struct {
		name   string
		events [][2]string
		runs   []obsdb.RunRow // after the step that asked
		now    int
		want   string
	}{
		{"open", [][2]string{{"request", w1}}, nil, 10, "waiting: w1 waiting 0/1"},
		{"past its expiry", [][2]string{{"request", w1}}, nil, 7200, "unknown: w1 no_decision 0/1"},
		{"refused", [][2]string{{"request", w1}, {"decision", decide("approve", `,"refused":"bad_signature"`)}}, nil, 10, "waiting: w1 waiting 0/1"},
		{"a rule without a verdict", [][2]string{{"request", w1}, {"decision", decide("declined", `,"via":"rule"`)}, {"decision", decide("timeout", "")}}, nil, 10,
			"waiting: w1 waiting 0/1"},
		{"one of two", [][2]string{{"request", quorum}, {"decision", decide("approve", `,"key_id":"a"`)}}, nil, 10, "waiting: w1 waiting 1/2"},
		{"two of two", [][2]string{{"request", quorum}, {"decision", decide("approve", `,"key_id":"a"`)}, {"decision", decide("approve", `,"key_id":"b"`)}}, nil, 10,
			"running: w1 approved 2/2"},
		{"one no of two", [][2]string{{"request", quorum}, {"decision", decide("approve", "")}, {"decision", decide("deny", "")}}, nil, 10, "running: w1 denied 1/2"},
		{"denied", [][2]string{{"request", w1}, {"decision", decide("deny", "")}}, nil, 10, "running: w1 denied 0/1"},
		{"resolved", [][2]string{{"request", w1}, {"decision", decide("resolve", "")}}, nil, 10, "running: w1 resolved 0/1"},
		{"resolved with an error", [][2]string{{"request", w1}, {"decision", decide("resolve_error", "")}}, nil, 10, "running: w1 resolve_error 0/1"},
		{"expired", [][2]string{{"request", w1}, {"decision", decide("expired", `,"via":"deadline"`)}}, nil, 7200, "unknown: w1 expired 0/1"},
		{"edited", [][2]string{{"request", w1}, {"decision", decide("edit", "")}, {"request", next}}, nil, 10, "running: w1 edited 0/1, w2 approved 1/1"},
		{"edited under a quorum", [][2]string{{"request", quorum}, {"decision", decide("edit", "")}, {"request", next2}}, nil, 10,
			"waiting: w1 edited 0/2, w2 waiting 1/2"},
		{"edited into what a grant denies", [][2]string{{"request", w1}, {"decision", decide("edit", "")}}, nil, 10, "running: w1 denied 0/1"},
		{"an outcome of a later weft", [][2]string{{"request", w1}, {"decision", decide("handed_over", "")}}, nil, 10, "waiting: w1 waiting 0/1"},
		{"a later turn", [][2]string{{"request", w1}}, []obsdb.RunRow{step("z", 2, 0, 5, "final_answer")}, 10, "ended: w1 ended 0/1"},
		{"interrupted", [][2]string{{"request", w1}, {"interrupt", `{"target":"boundary"}`}}, nil, 10, "ended: w1 ended 0/1"},
		{"the turn went on", [][2]string{{"request", w1}}, []obsdb.RunRow{step("b", 1, 1, 5, "final_answer")}, 10, "succeeded: w1 no_decision 0/1"},
		{"declined, then granted", [][2]string{{"grant.mint", mint}, {"request", w1}, {"decision", decide("declined", "")}, {"grant.use", use}}, nil, 10,
			"running: w1 approved 1/1"},
		// Its step granted the id to another call before.
		{"asked after the use of a grant", [][2]string{{"grant.mint", mint}, {"grant.use", use}, {"request", `{"wait_id":"w3","call_id":"c1","tool":"pay"}`}}, nil, 10,
			"waiting: w3 waiting 0/1, c1 approved 0/0"},
		{"granted", [][2]string{{"grant.mint", mint}, {"grant.use", use}}, nil, 10, "running: c1 approved 0/0"},
		// The gap: weft 0.28.0 writes "approved" for a deny grant too.
		{"banned", [][2]string{{"grant.mint", ban}, {"grant.use", use}}, nil, 10, "running: c1 denied 0/0"},
		{"banned by a grant whose mint is not stored", [][2]string{{"grant.use", strings.Replace(use, "approved", "denied", 1)}}, nil, 10, "running: c1 denied 0/0"},
		{"a grant of another session", [][2]string{{"grant.use", use}}, nil, 10, "running: c1 not_recorded 0/0"},
	} {
		for seed := range uint64(4) {
			var events []obsdb.SessionEvent
			for i, e := range c.events {
				kind := map[string]string{"request": "approval.request", "decision": "approval.decision"}[e[0]]
				events = append(events, event("1", cmp.Or(kind, e[0]), e[1], i+2))
			}
			rand.New(rand.NewPCG(seed, 28)).Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] }) //nolint:gosec // a fixed order, not a secret
			tn := foldTurns(key, append([]obsdb.RunRow{step("a", 1, 0, 1, "calls_returned")}, c.runs...), events, nil, Facts{}, at(c.now))[0]
			var as []string
			for _, a := range tn.Approvals {
				as = append(as, fmt.Sprintf("%s %s %d/%d", cmp.Or(a.ID, a.CallID), a.State, a.Approved, a.Needed))
			}
			if got := string(tn.Status) + ": " + strings.Join(as, ", "); got != c.want {
				t.Errorf("%s: %s; want %s", c.name, got, c.want)
			}
			if (tn.Waiting != nil) != (tn.Status == obsdb.TurnWaiting) {
				t.Errorf("%s: %s waits for %+v", c.name, tn.Status, tn.Waiting)
			}
		}
	}
}

// TestPlaceCalls: an approval is of the step that asked for its call,
// also when two steps used one id, and of none when the records do not
// say.
func TestPlaceCalls(t *testing.T) {
	said := func(ids ...string) []obsdb.TranscriptBatch {
		m := core.Message{Role: core.RoleAssistant}
		for _, id := range ids {
			m.Content = append(m.Content, core.ToolCallPart{ID: id, Name: "pay", Args: []byte(`{}`)})
		}
		b, err := json.Marshal([]core.Message{m})
		if err != nil {
			t.Fatal(err)
		}
		return []obsdb.TranscriptBatch{{Messages: b}}
	}
	ap := func(id, call, revises string, state obsdb.ApprovalState) obsdb.Approval {
		return obsdb.Approval{ID: id, CallID: call, Revises: revises, State: state, Step: -1}
	}
	when := func(a obsdb.Approval, sec int) obsdb.Approval { a.Requested = at(sec); return a }
	granted := func(call string, sec int) obsdb.Approval { // a grant answered: nobody was asked
		return obsdb.Approval{CallID: call, State: obsdb.ApprovalApproved, Closed: at(sec), Step: -1}
	}
	const done = obsdb.ApprovalApproved
	for _, c := range []struct {
		name string
		said map[string][]obsdb.TranscriptBatch
		as   []obsdb.Approval
		want string
	}{
		{"by id", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c2")},
			[]obsdb.Approval{ap("w2", "c2", "", done), ap("w1", "c1", "", done)}, "w2@1 w1@0"},
		{"an id used twice", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c1")},
			[]obsdb.Approval{when(ap("w1", "c1", "", obsdb.ApprovalEdited), 1), when(ap("w2", "c1", "w1", done), 1), when(ap("w3", "c1", "", done), 2)}, "w1@0 w2@0 w3@1"},
		{"an id used twice, asked about in the first", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c1")},
			[]obsdb.Approval{when(ap("w1", "c1", "", done), 1)}, "w1@0"},
		{"an id used twice, asked about in the second", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c1")},
			[]obsdb.Approval{when(ap("w1", "c1", "", done), 2)}, "w1@1"},
		{"an id used twice, granted and then asked about", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c1")},
			[]obsdb.Approval{when(ap("w1", "c1", "", done), 2), granted("c1", 1)}, "w1@1 @0"},
		{"an id used twice, one step's calls not recorded", map[string][]obsdb.TranscriptBatch{"a": said("c1")},
			[]obsdb.Approval{when(ap("w1", "c1", "", done), 2), when(ap("w2", "c1", "", done), 2)}, "w1@-1 w2@-1"},
		{"it still waits", map[string][]obsdb.TranscriptBatch{"a": said("c1"), "b": said("c1")},
			[]obsdb.Approval{ap("w1", "c1", "", obsdb.ApprovalWaiting)}, "w1@1"},
		{"no content, it ran", nil, []obsdb.Approval{ap("w1", "ran", "", done)}, "w1@0"},
		{"no content, it did not run", nil, []obsdb.Approval{ap("w1", "c1", "", obsdb.ApprovalDenied)}, "w1@-1"},
	} {
		tn := &turn{Turn: obsdb.Turn{Runs: []obsdb.RunRow{step("a", 1, 0, 1, "calls_returned"), step("b", 1, 1, 2, "calls_returned")}, Approvals: c.as}}
		tn.placeCalls(c.said, byStep([]Call{{TraceID: "trace1", CallID: "ran", Tool: "pay"}}))
		var got []string
		for _, a := range tn.Approvals {
			got = append(got, fmt.Sprintf("%s@%d", a.ID, a.Step))
		}
		if g := strings.Join(got, " "); g != c.want {
			t.Errorf("%s: %s, want %s", c.name, g, c.want)
		}
	}
}

// TestStepsAreBounded: a session of weft holds at most obsdb.MaxSteps
// records, and what claims more costs no more to read.
func TestStepsAreBounded(t *testing.T) {
	var rows []obsdb.RunRow
	for i := range 2000 {
		r := step(fmt.Sprint("r", i), 1, i%3, i, "calls_returned")
		r.Steps = obsdb.MaxSteps
		rows = append(rows, r)
	}
	ts := foldTurns(key, rows, nil, nil, Facts{}, at(3000))
	if len(ts) != 1 || ts[0].Steps != obsdb.MaxSteps+2 {
		t.Fatalf("%d turns, the first of %d steps; want one of %d", len(ts), ts[0].Steps, obsdb.MaxSteps+2)
	}
	n := 0
	for _, s := range ts[0].steps() {
		n += len(s.Runs)
	}
	if n != obsdb.MaxSteps {
		t.Errorf("the steps list %d runs, want %d", n, obsdb.MaxSteps)
	}
}

// TestNestedRuns: a run a tool started is found by the call that names
// it, in its own trace, at any depth; a Subagent child of a call costs
// the turn, one of a run is in that run's usage already, and a Generate
// costs neither.
func TestNestedRuns(t *testing.T) {
	nested := func(id, parent, caller string, sec int) obsdb.RunRow {
		r := step(id, 1, 0, sec, "final_answer")
		end := at(sec + 1)
		r.ParentRunID, r.CallerRunID, r.Usage, r.Finished = parent, caller, core.Usage{InputTokens: 100}, &end
		return r
	}
	rows := []obsdb.RunRow{
		step("a", 1, 0, 1, "calls_returned"), step("b", 1, 1, 5, "final_answer"),
		nested("m.q/0/q", "m.q", "", 2), nested("m.q/0/q/0/d", "m.q/0/q", "", 3), nested("gen", "", "m.g", 4),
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
	if want := []string{"m.q/0/q of a at 0", "m.q/0/q/0/d of m.q/0/q at 0", "gen of b at 1"}; !slices.Equal(got, want) {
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

func (s source) TraceRuns(_ context.Context, steps []Steps) (out []obsdb.RunRow, err error) {
	for _, r := range s.runs {
		if slices.ContainsFunc(steps, func(s Steps) bool { return s.Has(r.TraceID, r.FirstStep) }) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s source) Calls(_ context.Context, ids []string) ([]Call, error) {
	return pick(s.calls, ids, func(c Call) string { return c.ID })
}

func (s source) TraceCalls(_ context.Context, steps []Steps) (out []Call, err error) {
	for _, c := range s.calls {
		if slices.ContainsFunc(steps, func(s Steps) bool { return s.Has(c.TraceID, c.Step) }) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s source) ProblemCalls(ctx context.Context, steps []Steps) ([]Call, error) {
	return s.TraceCalls(ctx, steps)
}

func (s source) Answered(context.Context, []string) (map[string][]obsdb.ModelUsage, error) {
	return nil, nil
}
func (s source) Unspanned(context.Context, []string) (map[string][]obsdb.ModelUsage, error) {
	return nil, nil
}
func (s source) Held(context.Context, []string) (map[string]core.Usage, error) { return nil, nil }

// TestAsked: the calls of a step tried twice are the answered attempt's,
// and a call of the same id in another trace is no one's here.
func TestAsked(t *testing.T) {
	cut := step("cut", 1, 0, 1, "canceled")
	cut.AnsweredSteps = 0
	src := source{[]obsdb.RunRow{cut, step("a", 1, 0, 2, "calls_returned"), step("b", 1, 1, 3, "final_answer")},
		[]Call{{ID: "m.q", TraceID: "trace1"}, {ID: "m.q", TraceID: "trace1"}, {ID: "m.q", TraceID: "trace2"}}}
	for run, want := range map[string]int{"cut": 0, "a": 1, "b": 0, "": 0, "*": 0} {
		n, err := NamesOf(context.Background(), src, run)
		if err != nil || len(n.Calls) != want || want > 0 && n.Trace != "trace1" {
			t.Errorf("NamesOf(%q) = %+v, %v; want %d calls", run, n, err, want)
		}
	}
}
