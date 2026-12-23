package obsdb_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/thread"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/observe/local"
)

// TestTurnKeyIsWefts: the turn key obsdb works out of a session record,
// which carries a turn's id and no trace, is the trace weft gave that
// turn's spans — over what real sessions emit, with a namespace and
// without. weft keeps its own derivation internal.
func TestTurnKeyIsWefts(t *testing.T) {
	t.Setenv("WEFT_MODEL_REQUESTS", "deny")
	c := &otlpCapture{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	ctx := context.Background()
	p, err := local.Start(ctx, otel.NoGlobal(), otel.NoEnv(), otel.Service("app"), otel.OTLP(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
		wefttest.ToolCalls(callOrder("issue_refund", "r1")), wefttest.Say("Refunded."),
		wefttest.ToolCalls(callOrder("issue_refund", "r1")), wefttest.Say("Refunded.")),
		core.Instructions("You refund."), asks("issue_refund", core.RequireApproval())))
	h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
	for _, ns := range []string{"", "acme"} {
		s := h.Start(ns, "s_same", def)
		h.Ask(s, "refund A-1002")
		h.Must(h.Decide(s, "r1").Approve(ctx))
		h.Idle()
	}
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	tr, lg := c.merged()
	type turn struct {
		key obsdb.SessionKey
		id  string // the turn key
	}
	spans, records := map[turn]int{}, map[turn]int{}
	for _, s := range obsdb.FromOTLPTraces(tr) {
		w := obsdb.DeriveSpan(s)
		if w.TurnKey != s.TraceID {
			t.Errorf("span %s of %s: turn key %q, want its trace %s", s.Name, w.Session(), w.TurnKey, s.TraceID)
		}
		spans[turn{w.Session(), w.TurnKey}]++
	}
	for _, r := range obsdb.FromOTLPLogs(lg) {
		w := obsdb.DeriveRecord(r)
		if w.Record == obsdb.RecordThread {
			records[turn{w.Session(), w.TurnKey}]++
		} else if w.TurnKey != r.TraceID {
			t.Errorf("%s record of %s: turn key %q, want its trace %s", w.Record, w.Session(), w.TurnKey, r.TraceID)
		}
	}
	if len(spans) != 2 || len(records) != 2 {
		t.Errorf("turns = %v by span, %v by session record; want one per session", spans, records)
	}
	for k := range spans {
		if records[k] == 0 {
			t.Errorf("no session record has the turn key of the spans of %+v; records: %v", k, records)
		}
	}
}

// only is the rows of b that keep holds for.
func only(b obsdb.Batch, span func(obsdb.Span) bool, record func(obsdb.Record) bool) (out obsdb.Batch) {
	for _, s := range b.Spans {
		if span(s) {
			out.Spans = append(out.Spans, s)
		}
	}
	for _, r := range b.Records {
		if record(r) {
			out.Records = append(out.Records, r)
		}
	}
	return out
}

// listed is how many runs and sessions db lists.
func listed(t *testing.T, db obsdb.DB) (runs, sessions int) {
	t.Helper()
	rp, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := db.Sessions(context.Background(), obsdb.SessionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return rp.Total, sp.Total
}

func isCall(s obsdb.Span) bool { return s.Attrs["gen_ai.operation.name"] == "execute_tool" }

func isThread(r obsdb.Record) bool { return r.Attrs["weft.record"] == obsdb.RecordThread }

// TestLateAfterDelete: what arrives of a session after it was deleted is
// stored as it comes. A late tool call span and late session records
// list no session and no run; a late run is a session again, of what the
// late batch carried and nothing older; a second delete takes it all.
func TestLateAfterDelete(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(contractDir, "wait_closed")
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		b := readCase(t, dir)
		keys, _ := split(b)
		if len(keys) != 1 {
			t.Fatalf("sessions = %v, want one", keys)
		}
		k := keys[0]
		db, read := open(t)
		empty := read()
		write(t, db, b)
		if err := db.DeleteSession(ctx, k); err != nil {
			t.Fatal(err)
		}
		same(t, "deleted", read(), empty)

		write(t, db, only(b, isCall, isThread))
		if r, s := listed(t, db); r != 0 || s != 0 {
			t.Errorf("late calls and session records list %d runs and %d sessions, want none", r, s)
		}
		first := b.Spans[0]
		for _, s := range b.Spans {
			if s.Attrs["gen_ai.operation.name"] == "invoke_agent" {
				first = s
			}
		}
		write(t, db, obsdb.Batch{Spans: []obsdb.Span{first}})
		page, err := db.Sessions(ctx, obsdb.SessionQuery{})
		if err != nil || len(page.Sessions) != 1 || page.Sessions[0].Turns != 1 {
			t.Errorf("after one late run: sessions = %+v, %v; want one of one run", page.Sessions, err)
		}
		if err := db.DeleteSession(ctx, k); err != nil {
			t.Fatal(err)
		}
		same(t, "deleted again", read(), empty)

		// Late rows no run comes for: a delete finds them too.
		write(t, db, only(b, isCall, isThread))
		if err := db.DeleteSession(ctx, k); err != nil {
			t.Errorf("delete of a session of late rows alone: %v", err)
		}
		same(t, "deleted a third time", read(), empty)
		if err := db.DeleteSession(ctx, k); !errors.Is(err, obsdb.ErrNotFound) {
			t.Errorf("delete of nothing = %v, want ErrNotFound", err)
		}
	})
}

// TestCallSpanMakesNoRun: a tool call's span names the step that asked
// for it, not a run of its own. Alone it lists nothing; its trace has it.
func TestCallSpanMakesNoRun(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, name := range []string{"tool_calls", "wait_closed", "subagent", "session_nested"} {
			db, _ := open(t)
			calls := only(readCase(t, filepath.Join(contractDir, name)), isCall, func(obsdb.Record) bool { return false })
			if len(calls.Spans) == 0 {
				t.Fatalf("%s has no tool call span", name)
			}
			write(t, db, calls)
			if r, s := listed(t, db); r != 0 || s != 0 {
				t.Errorf("%s: its call spans alone list %d runs and %d sessions, want none", name, r, s)
			}
			if got, err := db.Trace(context.Background(), calls.Spans[0].TraceID); err != nil || len(got) == 0 {
				t.Errorf("%s: trace = %d spans, %v; want the call kept", name, len(got), err)
			}
		}
	})
}

// TestOtherFormatNotStored: rows of a weft.record.v this build does not
// read leave no row in any table; a producer that names no version is
// read as this one's.
func TestOtherFormatNotStored(t *testing.T) {
	dir := filepath.Join(contractDir, "wait_closed")
	with := func(b obsdb.Batch, v any) obsdb.Batch {
		resource := func(old map[string]any) map[string]any {
			res := maps.Clone(old)
			delete(res, "weft.record.v")
			if v != nil {
				res["weft.record.v"] = v
			}
			return res
		}
		out := obsdb.Batch{Spans: slices.Clone(b.Spans), Records: slices.Clone(b.Records)}
		for i := range out.Spans {
			out.Spans[i].Resource = resource(out.Spans[i].Resource)
		}
		for i := range out.Records {
			out.Records[i].Resource = resource(out.Records[i].Resource)
		}
		return out
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		b := readCase(t, dir)
		db, read := open(t)
		empty := read()
		for _, v := range []any{int64(1), "1", int64(3), "two"} {
			write(t, db, with(b, v))
			same(t, fmt.Sprintf("format %v", v), read(), empty)
		}
		_, skipped := obsdb.Readable(with(b, int64(1)))
		if len(skipped) != 1 || skipped[0].Reason != obsdb.SkipOlder || skipped[0].Service != "contract-app" || skipped[0].WeftVersion != "v0.0.0-contract" ||
			skipped[0].Rows != int64(len(b.Spans)+len(b.Records)) {
			t.Errorf("format 1 skipped = %+v, want every row, older", skipped)
		}
		dir := filepath.Join(contractDir, "tool_calls")
		write(t, db, with(readCase(t, dir), nil))
		diffJSON(t, "no weft.record.v", dir, observeRuns(t, db), readExpect(t, dir).Runs)
	})
}
