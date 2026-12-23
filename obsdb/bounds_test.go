package obsdb_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
)

func rootSpan(run string, attrs map[string]any) obsdb.Span {
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	m := map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": run, "weft.session.id": "s", "weft.turn": "1", "weft.run.steps": int64(1)}
	for k, v := range attrs {
		m[k] = v
	}
	return obsdb.Span{TraceID: strings.Repeat("4", 32), SpanID: fmt.Sprintf("%016x", len(run)+1), Name: "invoke_agent x", Start: at, End: at.Add(time.Second),
		StatusCode: 1, Service: "app", Attrs: m, Resource: map[string]any{"weft.version": "v0.28.0"}}
}

func finish(body string) obsdb.Record {
	s := rootSpan("r", nil)
	return obsdb.Record{Time: s.End, TraceID: s.TraceID, SpanID: s.SpanID, Service: "app", Body: body, Resource: s.Resource,
		Attrs: map[string]any{"weft.record": "event", "weft.event.type": "run_finish", "weft.event.pos": int64(1), "weft.run.id": "r", "weft.session.id": "s", "weft.turn": "1"}}
}

// TestRefusesOutOfBounds: a row whose id is longer or whose count is
// larger than weft writes is stored nowhere and named by Readable, on
// both stores; the rows beside it are stored, and the reads that listed
// them answer.
func TestRefusesOutOfBounds(t *testing.T) {
	long := strings.Repeat("x", obsdb.MaxIDBytes+1)
	bad := map[string]obsdb.Batch{}
	for _, k := range []string{"weft.run.id", "weft.parent.run.id", "weft.parent.call.id", "weft.caller.run.id", "weft.caller.call.id",
		"weft.forked_from", "weft.resumed_from", "weft.session.public_id", "weft.session.parent"} {
		bad[k] = obsdb.Batch{Spans: []obsdb.Span{rootSpan("bad", map[string]any{k: long})}}
	}
	for _, k := range []string{"weft.session.id", "weft.session.namespace"} {
		bad[k] = obsdb.Batch{Spans: []obsdb.Span{rootSpan("bad", map[string]any{k: long[:obsdb.MaxSessionIDBytes+1]})}}
	}
	for _, k := range []string{"weft.run.steps", "weft.step.index"} {
		for _, v := range []any{int64(obsdb.MaxSteps + 1), int64(1) << 40, "1073741824", 1e300, "99999999999999999999999", int64(-3), math.NaN(), 1.5} {
			bad[fmt.Sprint(k, "=", v)] = obsdb.Batch{Spans: []obsdb.Span{rootSpan("bad", map[string]any{k: v})}}
		}
	}
	for _, k := range []string{"weft.turn", "weft.tool.seq", "weft.run.pending"} {
		bad[k] = obsdb.Batch{Spans: []obsdb.Span{rootSpan("bad", map[string]any{k: int64(math.MaxInt32) + 1})}}
	}
	for _, body := range []string{`{"steps":1073741824}`, `{"steps":1e300}`, `{"steps":-1}`, `{"steps":"1073741824"}`} {
		bad["run_finish "+body] = obsdb.Batch{Records: []obsdb.Record{finish(body)}}
	}
	ctx := context.Background()
	good := obsdb.Batch{Spans: []obsdb.Span{rootSpan("r", nil)}}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, read := open(t)
		write(t, db, good)
		want := read()
		for name, b := range bad {
			_, skipped := obsdb.Readable(b)
			if wanted := []obsdb.Skipped{{Service: "app", WeftVersion: "v0.28.0", Reason: obsdb.SkipBounds, Rows: 1}}; !slices.Equal(skipped, wanted) {
				t.Errorf("%s: skipped = %+v, want %+v", name, skipped, wanted)
			}
			write(t, db, obsdb.Batch{Spans: append(slices.Clone(b.Spans), good.Spans...), Records: b.Records})
			same(t, name, read(), want)
		}
		// What is at the bound is kept as it is.
		edge := rootSpan(long[1:], map[string]any{"weft.session.id": long[:obsdb.MaxSessionIDBytes], "weft.run.steps": int64(obsdb.MaxSteps), "weft.turn": int64(math.MaxInt32)})
		write(t, db, obsdb.Batch{Spans: []obsdb.Span{edge}})
		row, err := db.Run(ctx, long[1:])
		if err != nil || row.Steps != obsdb.MaxSteps || row.Turn != math.MaxInt32 || len(row.SessionID) != obsdb.MaxSessionIDBytes {
			t.Errorf("at the bound = steps %d, turn %d, session of %d bytes, %v", row.Steps, row.Turn, len(row.SessionID), err)
		}
		if p, err := db.Sessions(ctx, obsdb.SessionQuery{}); err != nil || len(p.Sessions) != 2 {
			t.Errorf("sessions = %d, %v; want 2", len(p.Sessions), err)
		}
		if p, err := db.Runs(ctx, obsdb.RunQuery{ParentRunID: "*"}); err != nil || len(p.Runs) != 2 {
			t.Errorf("runs = %d, %v; want 2", len(p.Runs), err)
		}
	})
}

// TestReadsAlike: what a foreign producer spells otherwise reads one
// way on both stores: an integer session id is its text, and a
// run_finish without a count takes nothing from the root span's.
func TestReadsAlike(t *testing.T) {
	ctx := context.Background()
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, _ := open(t)
		write(t, db, obsdb.Batch{Spans: []obsdb.Span{rootSpan("r", map[string]any{"weft.session.id": int64(5)})}})
		row, err := db.Run(ctx, "r")
		if err != nil || row.SessionID != "5" {
			t.Errorf("an integer weft.session.id reads %q, %v; want 5", row.SessionID, err)
		}
		if _, err := db.Session(ctx, obsdb.SessionKey{ID: "5"}); err != nil {
			t.Errorf("Session(5) = %v", err)
		}
		if err := db.DeleteSession(ctx, obsdb.SessionKey{ID: "5"}); err != nil {
			t.Errorf("DeleteSession(5) = %v", err)
		}
		for _, body := range []string{`null`, `{}`, `{"steps":0,"usage":{}}`} {
			for _, finishFirst := range []bool{false, true} {
				db, _ := open(t)
				root := obsdb.Batch{Spans: []obsdb.Span{rootSpan("r", map[string]any{"gen_ai.usage.input_tokens": int64(7)})}}
				end := obsdb.Batch{Records: []obsdb.Record{finish(body)}}
				if finishFirst {
					root, end = end, root
				}
				write(t, db, root, end)
				row, err := db.Run(ctx, "r")
				if err != nil || row.Steps != 1 || row.Usage.InputTokens != 7 {
					t.Errorf("run_finish %s (first %v): steps %d, input tokens %d, %v; want the span's 1 and 7", body, finishFirst, row.Steps, row.Usage.InputTokens, err)
				}
			}
		}
	})
}

// longTurn is one turn of n steps, each a run that asked for one call.
func longTurn(n int) (b obsdb.Batch) {
	at := time.Now().Add(-time.Hour)
	for i := range n {
		for j, op := range []string{"invoke_agent", "chat", "execute_tool"} {
			run := fmt.Sprintf("r%05d", i)
			attrs := map[string]any{"gen_ai.operation.name": op, "weft.session.id": "big", "weft.turn": "1"}
			if op == "execute_tool" {
				run = fmt.Sprintf("m%05d.q", i)
			}
			if op == "invoke_agent" {
				attrs["weft.run.steps"], attrs["weft.run.stopped_by"] = int64(1), "calls_returned"
			} else {
				attrs["weft.step.index"] = int64(i)
			}
			attrs["weft.run.id"] = run
			b.Spans = append(b.Spans, obsdb.Span{TraceID: strings.Repeat("5", 32), SpanID: fmt.Sprintf("%x%015x", j+1, i), Name: op, Start: at, End: at, StatusCode: 1, Attrs: attrs, Resource: map[string]any{}})
		}
	}
	return b
}

// TestWriteLongTurn: a batch of many steps of one turn costs what its
// rows cost, not its steps times the turn's calls: eight times the steps
// took some forty times as long on SQLite when each run row published
// was read alone.
func TestWriteLongTurn(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		took := func(steps int) time.Duration {
			db, _ := open(t)
			b := longTurn(steps)
			start := time.Now()
			write(t, db, b)
			return time.Since(start)
		}
		took(10) // what only a first write pays
		if short, long := took(250), took(2000); long > 24*short {
			t.Errorf("250 steps took %v, 2000 took %v: more than the rows account for", short, long)
		}
	})
}
