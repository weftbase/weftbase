// Package turns is the one place where runs become turns and turns a
// session: which runs a turn has, in what order, what it cost and how it
// stands. Both stores read rows and hand them over (Source); neither
// holds a rule of its own.
package turns

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weftbase/obsdb"
)

// A tool call of a weft session is a step of its own, not a run: its
// span names the call's step id where a run's spans name the run, and so
// does the link of a run the tool started (a Subagent child's parent, a
// nested Generate's caller). The run that asked for the call is the one
// of the same trace at the call's step index.

// Call is a stored tool-call span: the step id of the call it names as
// its run, the id the model gave the call, its trace, its tool, the turn's step that asked for it,
// whether it ended in an error, and what went wrong in it
// (obsdb.SpanProblems).
type Call struct {
	ID, CallID, TraceID, Tool string
	Step                      int
	Failed, Denied            bool
	Problems                  []string
}

// CallOf makes a Call of its span's columns: failed for an error status,
// errorType its error.type, and the three weft.tool.* it names.
func CallOf(id, call, trace, tool string, step int, spanID string, failed bool, errorType string, denied bool, truncated string, repaired bool) Call {
	s := obsdb.Span{SpanID: spanID, Attrs: map[string]any{"gen_ai.operation.name": "execute_tool", "error.type": errorType,
		"weft.tool.denied": denied, "weft.tool.truncated_bytes": truncated, "weft.tool.args_repaired": repaired}}
	if failed {
		s.StatusCode = 2
	}
	return Call{ID: id, CallID: call, TraceID: trace, Tool: tool, Step: step, Failed: failed || errorType != "" || denied, Denied: denied, Problems: obsdb.SpanProblems(s)}
}

// LinkSource is what a store reads to follow such a link. The runs come
// as Facts.Runs do.
type LinkSource interface {
	// Runs are the stored runs among ids.
	Runs(ctx context.Context, ids []string) ([]obsdb.RunRow, error)
	// TraceRuns are the runs whose first step is one of the steps.
	TraceRuns(ctx context.Context, steps []Steps) ([]obsdb.RunRow, error)
	// Calls are the call spans naming one of the ids, TraceCalls those of
	// the steps; neither has a span that names a stored run. ProblemCalls
	// are TraceCalls without those that have no Problems, or with some of
	// them.
	Calls(ctx context.Context, ids []string) ([]Call, error)
	TraceCalls(ctx context.Context, steps []Steps) ([]Call, error)
	ProblemCalls(ctx context.Context, steps []Steps) ([]Call, error)
	// Answered is what the runs' own steps used, by the model that
	// answered, from the spans of their model calls. Unspanned is the same
	// of the steps that have no such span, from the event a step ends with;
	// it knows no provider, nor always the model.
	Answered(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error)
	Unspanned(ctx context.Context, ids []string) (map[string][]obsdb.ModelUsage, error)
	// Held is what the stored Subagent children the runs hold
	// (obsdb.OwnUsage) reported.
	Held(ctx context.Context, ids []string) (map[string]core.Usage, error)
}

// Steps are the steps [From, To) of a trace.
type Steps struct {
	Trace    string
	From, To int
}

func (s Steps) Has(trace string, step int) bool {
	return s.Trace == trace && step >= s.From && step < s.To
}

// stepsOf are the steps at, neighbours joined.
func stepsOf(at []traceStep) []Steps {
	slices.SortFunc(at, func(a, b traceStep) int {
		return cmp.Or(strings.Compare(a.trace, b.trace), cmp.Compare(a.step, b.step))
	})
	var out []Steps
	for _, s := range at {
		if n := len(out); n > 0 && out[n-1].Trace == s.trace && s.step <= out[n-1].To {
			out[n-1].To = s.step + 1
		} else {
			out = append(out, Steps{s.trace, s.step, s.step + 1})
		}
	}
	return out
}

// Own is whether no run started r: it is a turn's own run.
func Own(r obsdb.RunRow) bool { return r.ParentRunID == "" && r.CallerRunID == "" }

// linker follows the links that name a call.
type linker struct {
	stored map[string]bool           // the runs: a link that names one is followed already
	calls  map[callKey]int           // a call's step
	runs   map[stepKey]*obsdb.RunRow // a step's run
}

type callKey struct{ id, trace string }

type stepKey struct {
	session obsdb.SessionKey
	trace   string
	step    int
}

type traceStep struct {
	trace string
	step  int
}

// byStep is calls by the step that asked for them.
func byStep(calls []Call) map[traceStep][]Call {
	out := make(map[traceStep][]Call, len(calls))
	for _, c := range calls {
		k := traceStep{c.TraceID, c.Step}
		out[k] = append(out[k], c)
	}
	return out
}

// keyOf is the step r is the run of; ok is false for a run that cannot
// be a session's step.
func keyOf(r obsdb.RunRow) (k stepKey, ok bool) {
	return stepKey{r.Session(), r.TraceID, r.FirstStep},
		r.SessionID != "" && r.Turn > 0 && r.TraceID != "" && r.FirstStep >= 0 && Own(r)
}

// newLinker indexes calls and the runs their steps may be. The run of a
// step is the one of its trace that began at it; of a step tried twice,
// the attempt that was answered.
func newLinker(stored map[string]bool, calls []Call, runs []obsdb.RunRow) linker {
	l := linker{stored: stored, calls: make(map[callKey]int, len(calls)), runs: make(map[stepKey]*obsdb.RunRow, len(runs))}
	for _, c := range calls {
		l.calls[callKey{c.ID, c.TraceID}] = c.Step
	}
	for i := range runs {
		r := &runs[i]
		k, ok := keyOf(*r)
		if !ok {
			continue
		}
		if best := l.runs[k]; best == nil || r.AnsweredSteps > 0 && best.AnsweredSteps == 0 ||
			(r.AnsweredSteps > 0) == (best.AnsweredSteps > 0) && byStart(*r, *best) > 0 {
			l.runs[k] = r
		}
	}
	return l
}

// link points r's links that name a call at the run that asked for it.
// One whose call or run is not stored stays as recorded.
func (l linker) link(r *obsdb.RunRow) {
	for _, id := range []*string{&r.ParentRunID, &r.CallerRunID} {
		if *id == "" || l.stored[*id] {
			continue
		}
		if step, ok := l.calls[callKey{*id, r.TraceID}]; ok {
			if by := l.runs[stepKey{r.Session(), r.TraceID, step}]; by != nil {
				*id = by.ID
			}
		}
	}
}

// asking are the steps that asked for the calls.
func asking(calls []Call) []traceStep {
	out := make([]traceStep, len(calls))
	for i, c := range calls {
		out[i] = traceStep{c.TraceID, c.Step}
	}
	return out
}

func byStart(a, b obsdb.RunRow) int {
	if c := a.Started.Compare(b.Started); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// Link points the links of rows that name a call at the run that asked
// for it (linker.link).
func Link(ctx context.Context, src LinkSource, rows []*obsdb.RunRow) error {
	var ids []string
	for _, r := range rows {
		for _, id := range []string{r.ParentRunID, r.CallerRunID} {
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	if ids = distinct(ids); len(ids) == 0 {
		return nil
	}
	found, err := src.Runs(ctx, ids)
	if err != nil {
		return err
	}
	stored := make(map[string]bool, len(found))
	for _, r := range found {
		stored[r.ID] = true
	}
	if ids = slices.DeleteFunc(ids, func(id string) bool { return stored[id] }); len(ids) == 0 {
		return nil
	}
	calls, err := src.Calls(ctx, ids)
	if err != nil || len(calls) == 0 {
		return err
	}
	runs, err := src.TraceRuns(ctx, stepsOf(asking(calls)))
	if err != nil {
		return err
	}
	l := newLinker(stored, calls, runs)
	for _, r := range rows {
		l.link(r)
	}
	return nil
}

// CallProblems adds to each run what went wrong in the calls it asked
// for: a session runs them after the run, so their spans are none of its
// own.
func CallProblems(ctx context.Context, src LinkSource, rows []*obsdb.RunRow) error {
	var steps []traceStep
	for _, r := range rows {
		if _, ok := keyOf(*r); ok && r.StoppedBy == callsReturned {
			steps = append(steps, traceStep{r.TraceID, r.FirstStep})
		}
	}
	if len(steps) == 0 {
		return nil
	}
	calls, err := src.ProblemCalls(ctx, stepsOf(steps))
	if err != nil {
		return err
	}
	calls = slices.DeleteFunc(calls, func(c Call) bool { return len(c.Problems) == 0 })
	if len(calls) == 0 {
		return nil
	}
	runs, err := src.TraceRuns(ctx, stepsOf(asking(calls)))
	if err != nil {
		return err
	}
	l, at := newLinker(nil, nil, runs), byStep(calls)
	for _, r := range rows {
		k, ok := keyOf(*r)
		if by := l.runs[k]; !ok || by == nil || by.ID != r.ID {
			continue
		}
		var tokens []string
		for _, c := range at[traceStep{r.TraceID, r.FirstStep}] {
			tokens = append(tokens, c.Problems...)
		}
		p := obsdb.CountProblems(tokens)
		r.Problems.ToolErrors += p.ToolErrors
		r.Problems.Denied += p.Denied
		r.Problems.Truncated += p.Truncated
		r.Problems.Repaired += p.Repaired
	}
	return nil
}

// Spend sets what the rows' runs spent as their steps recorded it:
// Answered, the Usage of a run that has not reported its own, and
// LostUsage. Only a run that called a Subagent can have lost a child: any
// other's usage is its own, its calls' spans stored or not. A run of stock
// spans has no steps of its own.
func Spend(ctx context.Context, src LinkSource, rows []*obsdb.RunRow) error {
	var ids, holding []string
	for _, r := range rows {
		if r.Derived {
			continue
		}
		ids = append(ids, r.ID)
		if r.CalledSubagent || r.Finished == nil {
			holding = append(holding, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	answered, err := src.Answered(ctx, distinct(ids))
	if err != nil {
		return err
	}
	held := map[string]core.Usage{}
	if len(holding) > 0 {
		if held, err = src.Held(ctx, distinct(holding)); err != nil {
			return err
		}
	}
	spent := func(r *obsdb.RunRow) core.Usage {
		u, _ := obsdb.SumModelUsage(answered[r.ID])
		return u.Add(held[r.ID])
	}
	var short []string
	for _, r := range rows {
		if !r.Derived && (r.Finished == nil || r.Usage.Total() > spent(r).Total()) {
			short = append(short, r.ID)
		}
	}
	if len(short) > 0 {
		rest, err := src.Unspanned(ctx, distinct(short))
		if err != nil {
			return err
		}
		for id, parts := range rest {
			answered[id] = append(answered[id], parts...)
		}
	}
	for _, r := range rows {
		if r.Derived {
			continue
		}
		parts := slices.Clone(answered[r.ID])
		for i := range parts {
			if m := &parts[i]; m.Provider == "" && m.Model == "" {
				m.Provider, m.Model = r.Provider, r.Model
			} else if m.Provider == "" {
				m.Provider = r.Provider
			}
		}
		s := spent(r)
		_, r.Answered = obsdb.SumModelUsage(parts)
		switch {
		case r.Finished == nil:
			r.Usage = s
		case r.CalledSubagent && r.Usage.Total() > s.Total():
			r.LostUsage = obsdb.LessUsage(r.Usage, s)
		}
	}
	return nil
}

// Asked is the calls the runs asked for: what the links of the runs
// their tools started name, and those calls' spans. A call's id says
// nothing outside its trace: a fork may repeat its origin's. A run that
// is no step of a session has none: its tools name the run itself.
func Asked(ctx context.Context, src LinkSource, ids []string) ([]Call, error) {
	rows, err := src.Runs(ctx, ids)
	if err != nil {
		return nil, err
	}
	by, err := AskedBy(ctx, src, rows)
	if err != nil {
		return nil, err
	}
	var out []Call
	for _, r := range rows {
		out = append(out, by[r.ID]...)
	}
	slices.SortFunc(out, func(a, b Call) int { return strings.Compare(a.ID, b.ID) })
	// A call run twice has two spans.
	return slices.CompactFunc(out, func(a, b Call) bool { return a.ID == b.ID && a.TraceID == b.TraceID }), nil
}

// AskedBy is the calls each of the stored runs rows asked for, by its id.
func AskedBy(ctx context.Context, src LinkSource, rows []obsdb.RunRow) (map[string][]Call, error) {
	var steps []traceStep
	for _, r := range rows {
		if _, ok := keyOf(r); ok {
			steps = append(steps, traceStep{r.TraceID, r.FirstStep})
		}
	}
	if len(steps) == 0 {
		return nil, nil
	}
	calls, err := src.TraceCalls(ctx, stepsOf(steps))
	if err != nil || len(calls) == 0 {
		return nil, err
	}
	runs, err := src.TraceRuns(ctx, stepsOf(asking(calls)))
	if err != nil {
		return nil, err
	}
	l, at := newLinker(nil, nil, runs), byStep(calls)
	out := map[string][]Call{}
	for _, r := range rows {
		k, ok := keyOf(r)
		if by := l.runs[k]; !ok || by == nil || by.ID != r.ID {
			continue // of a step tried twice, the answered attempt asked
		}
		out[r.ID] = at[traceStep{r.TraceID, r.FirstStep}]
	}
	return out, nil
}

// Names is what a link to Run may name: the run itself or, in the run's
// own trace, one of the Calls it asked for.
type Names struct {
	Run, Trace string
	Calls      []string
}

// NamesOf reads a run's Names. "" and "*" name no run and have no calls.
func NamesOf(ctx context.Context, src LinkSource, run string) (Names, error) {
	n := Names{Run: run}
	if run == "" || run == "*" {
		return n, nil
	}
	calls, err := Asked(ctx, src, []string{run})
	for _, c := range calls {
		n.Trace, n.Calls = c.TraceID, append(n.Calls, c.ID)
	}
	return n, err
}

// Linked is the SQL condition of a run row whose link in column is to
// n.Run, with its binds; trace is the row's trace column.
func (n Names) Linked(column, trace string) (string, []any) {
	if len(n.Calls) == 0 {
		return column + " = ?", []any{n.Run}
	}
	args := []any{n.Run}
	for _, c := range n.Calls {
		args = append(args, c)
	}
	return column + " IN (?" + strings.Repeat(", ?", len(n.Calls)) + ") AND (" + column + " = ? OR " + trace + " = ?)",
		append(args, n.Run, n.Trace)
}

func distinct(ids []string) []string {
	slices.Sort(ids)
	return slices.Compact(ids)
}
