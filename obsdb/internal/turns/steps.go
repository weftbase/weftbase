package turns

import (
	"context"
	"maps"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/weftbase/weftbase/obsdb"
)

// StepSource is what a store reads for DB.StepRecords. Every range is of
// a stored run, one per run.
type StepSource interface {
	LinkSource
	// StepSpans are the spans that name one of the runs and one of its
	// steps, CallSpans those of the calls, each in its trace.
	StepSpans(ctx context.Context, steps []obsdb.RunSteps) ([]obsdb.Span, error)
	CallSpans(ctx context.Context, calls []Call) ([]obsdb.Span, error)
	// StockSpans is DB.RunSpans of a derived run.
	StockSpans(ctx context.Context, run string) ([]obsdb.Span, error)
	StepMessages(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.TranscriptBatch, error)
	// StepEvents are read from the run's start where From is negative.
	StepEvents(ctx context.Context, steps []obsdb.RunSteps) (map[string][]obsdb.PosEvent, error)
	// IssueSpans are the spans that name one of the runs and may say an
	// issue, and those of the attempts beside a failed one. FailedResults
	// are the runs' tool_finish events of an error.
	IssueSpans(ctx context.Context, runs []string) ([]obsdb.Span, error)
	FailedResults(ctx context.Context, runs []string) (map[string][]obsdb.PosEvent, error)
}

// StepRecords is DB.StepRecords.
func StepRecords(ctx context.Context, src StepSource, steps []obsdb.RunSteps) (map[string]obsdb.StepRecords, error) {
	at := make(map[string]obsdb.RunSteps, len(steps))
	ids := make([]string, 0, len(steps))
	for _, s := range steps {
		if _, ok := at[s.Run]; !ok {
			ids = append(ids, s.Run)
		}
		at[s.Run] = s
	}
	out := map[string]obsdb.StepRecords{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := src.Runs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var weft []obsdb.RunSteps
	var fromStart []obsdb.RunSteps
	var asked []obsdb.RunRow
	for _, r := range rows {
		s := at[r.ID]
		if r.Derived { // its spans name no run, and it has no records
			spans, err := src.StockSpans(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			spans = slices.DeleteFunc(spans, func(sp obsdb.Span) bool { return !in(s, obsdb.DeriveSpan(sp).Step) })
			if len(spans) > 0 {
				out[r.ID] = obsdb.StepRecords{Spans: spans}
			}
			continue
		}
		weft = append(weft, s)
		if _, ok := keyOf(r); ok && in(s, r.FirstStep) {
			asked = append(asked, r)
		}
		if s.From <= max(r.FirstStep, 0) {
			s.From = -1
		}
		fromStart = append(fromStart, s)
	}
	if len(weft) == 0 {
		return out, nil
	}
	var spans, called []obsdb.Span
	var calls map[string][]Call
	var messages map[string][]obsdb.TranscriptBatch
	var events map[string][]obsdb.PosEvent
	var g errgroup.Group // a remote store answers in the time of the slowest
	g.Go(func() (err error) { spans, err = src.StepSpans(ctx, weft); return err })
	g.Go(func() (err error) { messages, err = src.StepMessages(ctx, weft); return err })
	g.Go(func() (err error) { events, err = src.StepEvents(ctx, fromStart); return err })
	g.Go(func() (err error) {
		if calls, err = AskedBy(ctx, src, asked); err != nil || len(calls) == 0 {
			return err
		}
		called, err = src.CallSpans(ctx, slices.Concat(slices.Collect(maps.Values(calls))...))
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	of := spansBy(calls, spans, called)
	for _, s := range weft {
		r := obsdb.StepRecords{Spans: of[s.Run], Messages: messages[s.Run], Events: events[s.Run]}
		if len(r.Spans)+len(r.Messages)+len(r.Events) > 0 {
			out[s.Run] = r
		}
	}
	return out, nil
}

// spansBy are the spans by run, each call's under the run that asked for
// it, in start order.
func spansBy(calls map[string][]Call, spans, called []obsdb.Span) map[string][]obsdb.Span {
	by := map[callKey]string{}
	for run, cs := range calls {
		for _, c := range cs {
			by[callKey{c.ID, c.TraceID}] = run
		}
	}
	of := map[string][]obsdb.Span{}
	for _, sp := range slices.Concat(spans, called) {
		id := obsdb.DeriveSpan(sp).RunID
		if run, ok := by[callKey{id, sp.TraceID}]; ok {
			id = run
		}
		of[id] = append(of[id], sp)
	}
	for _, spans := range of {
		slices.SortFunc(spans, obsdb.CompareSpans)
	}
	return of
}

// IssueRecords is DB.IssueRecords.
func IssueRecords(ctx context.Context, src StepSource, ids []string) (map[string]obsdb.StepRecords, error) {
	out := map[string]obsdb.StepRecords{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := src.Runs(ctx, distinct(ids))
	if err != nil {
		return nil, err
	}
	var weft []string
	var asked []obsdb.RunRow
	for _, r := range rows {
		if r.Derived { // its spans name no run
			spans, err := src.StockSpans(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			out[r.ID] = obsdb.StepRecords{Spans: spans}
			continue
		}
		weft = append(weft, r.ID)
		if _, ok := keyOf(r); ok {
			asked = append(asked, r)
		}
	}
	if len(weft) == 0 {
		return out, nil
	}
	var spans, called []obsdb.Span
	var calls map[string][]Call
	var events map[string][]obsdb.PosEvent
	var g errgroup.Group
	g.Go(func() (err error) { spans, err = src.IssueSpans(ctx, weft); return err })
	g.Go(func() (err error) { events, err = src.FailedResults(ctx, weft); return err })
	g.Go(func() (err error) {
		if calls, err = AskedBy(ctx, src, asked); err != nil {
			return err
		}
		all := slices.Concat(slices.Collect(maps.Values(calls))...)
		all = slices.DeleteFunc(all, func(c Call) bool { return len(c.Problems) == 0 && !c.Denied })
		if len(all) > 0 {
			called, err = src.CallSpans(ctx, all)
		}
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	of := spansBy(calls, spans, called)
	for _, id := range weft {
		if len(of[id])+len(events[id]) > 0 {
			out[id] = obsdb.StepRecords{Spans: of[id], Events: events[id]}
		}
	}
	return out, nil
}

func in(s obsdb.RunSteps, step int) bool { return step >= s.From && step < s.To }
