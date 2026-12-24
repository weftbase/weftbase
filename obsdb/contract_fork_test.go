package obsdb_test

import (
	"context"
	"errors"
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

// forkedWhileWaiting is a session forked while its Subagent call waits
// for an approval, the call then approved in both or denied in the
// fork: weft gives the call, and the child it starts, one id in the two
// (TestForkRepeatsStepIDs). child is the child's.
func forkedWhileWaiting(t *testing.T, approveFork bool) (b obsdb.Batch, child string) {
	b = withApp(captured(t, func(ctx context.Context, p *otel.Pipeline) {
		answer := func() *wefttest.Model {
			return wefttest.Script(wefttest.Say("Monday.").WithUsage(core.Usage{InputTokens: 100, OutputTokens: 7}),
				wefttest.Say("Last Monday, it seems.").WithUsage(core.Usage{InputTokens: 90, OutputTokens: 9}))
		}
		research := pipelineAgent(p, "researcher", answer(), core.Instructions("You research orders."))
		def := obsdbtest.Define(t, "support", pipelineAgent(p, "support", wefttest.Script(
			wefttest.ToolCalls(wefttest.Call{Name: "research", ID: "q1", Args: `{"prompt":"When did A-1002 ship?"}`}),
			wefttest.Say("On Monday."), wefttest.Say("On Monday.")),
			core.Instructions("You are a support agent."), core.Subagent("research", "Research an order.", research, core.RequireApproval())))
		h := newSessions(t, ctx, fixtureEpoch, []*thread.Definition{def})
		s := h.Start("", "s_origin", def)
		h.Send(s, "When did A-1002 ship?")
		h.Idle()
		f, err := s.Fork(ctx, h.leaf(t, s), thread.IdempotencyKey("fork"))
		h.Must(err)
		h.Idle()
		h.Must(h.Decide(s, "q1").Approve(ctx))
		h.Idle()
		if approveFork {
			h.Must(h.Decide(f, "q1").Approve(ctx))
		} else {
			h.Must(h.Decide(f, "q1").Deny(ctx, "no"))
		}
		h.Idle()
	}))
	halves := map[string]bool{}
	for _, s := range b.Spans {
		if p, _ := s.Attrs["weft.parent.run.id"].(string); p != "" {
			child, _ = s.Attrs["weft.run.id"].(string)
			halves[s.TraceID] = true
			// A record that is heard and not stored, one per half.
			at := s.End.Add(time.Duration(len(halves)) * time.Millisecond)
			b.Records = append(b.Records, obsdb.Record{Time: at, TraceID: s.TraceID, SpanID: s.SpanID, Service: s.Service, Resource: map[string]any{},
				Attrs: map[string]any{"weft.record": "heartbeat", "weft.run.id": child, "weft.session.id": s.Attrs["weft.session.id"], "weft.turn": s.Attrs["weft.turn"]}})
		}
	}
	if want := map[bool]int{true: 2, false: 1}[approveFork]; len(halves) != want {
		t.Fatalf("the child %q ran in %d traces, want %d", child, len(halves), want)
	}
	return b, child
}

func forkCases(t *testing.T, f func(t *testing.T, b obsdb.Batch, child string)) {
	approved, child := forkedWhileWaiting(t, true)
	t.Run("both approved", func(t *testing.T) { f(t, approved, child) })
	t.Run("fork denied", func(t *testing.T) {
		b, child := forkedWhileWaiting(t, false)
		f(t, b, child)
	})
	// A child whose rows name no session is its trace's.
	t.Run("child names no session", func(t *testing.T) {
		b := cloned(approved)
		strip := func(attrs map[string]any) {
			if attrs["weft.run.id"] == child {
				delete(attrs, "weft.session.id")
			}
		}
		for _, s := range b.Spans {
			strip(s.Attrs)
		}
		for _, r := range b.Records {
			strip(r.Attrs)
		}
		f(t, b, child)
	})
}

// cloned is b with attribute maps of its own.
func cloned(b obsdb.Batch) obsdb.Batch {
	out := obsdb.Batch{Spans: slices.Clone(b.Spans), Records: slices.Clone(b.Records)}
	for i := range out.Spans {
		out.Spans[i].Attrs = with(out.Spans[i].Attrs, "", nil)
	}
	for i := range out.Records {
		out.Records[i].Attrs = with(out.Records[i].Attrs, "", nil)
	}
	return out
}

// with is a copy of m with one more pair ("" for none).
func with(m map[string]any, k string, v any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	if k != "" {
		out[k] = v
	}
	return out
}

func empty(t *testing.T, what string, got tables) {
	t.Helper()
	none := tables{}
	for name := range got {
		none[name] = nil
	}
	same(t, what, got, none)
}

// TestDeleteForkSharesChildRun: deleting one of two sessions that share
// a Subagent child's run id leaves every table as if only the other had
// been written, the child's merged row included, whichever goes first;
// deleting the other then leaves nothing.
func TestDeleteForkSharesChildRun(t *testing.T) {
	ctx := context.Background()
	forkCases(t, func(t *testing.T, b obsdb.Batch, child string) {
		keys, part := split(b)
		if len(keys) != 2 {
			t.Fatalf("sessions = %v, want two", keys)
		}
		eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
			for i, k := range keys {
				db, read := open(t)
				write(t, db, b)
				if err := db.DeleteSession(ctx, k); err != nil {
					t.Fatal(err)
				}
				_, rest := part(k)
				alone, readAlone := open(t)
				write(t, alone, rest)
				same(t, "deleted "+k.String(), read(), readAlone())
				got, err := db.Run(ctx, child)
				want, wantErr := alone.Run(ctx, child)
				if (err == nil) != (wantErr == nil) || got.TraceID != want.TraceID || got.SessionID != want.SessionID || got.Usage != want.Usage {
					t.Errorf("the child after deleting %s = %+v, %v\nwant %+v, %v", k, got, err, want, wantErr)
				}
				if err := db.DeleteSession(ctx, keys[1-i]); err != nil {
					t.Fatal(err)
				}
				empty(t, "deleted both, "+k.String()+" first", read())
			}
		})
	})
}

// TestDeleteRunForkSharesChildRun: deleting the run that asked takes the
// child of its own session's call alone; deleting the child by the id
// the two share takes both halves.
func TestDeleteRunForkSharesChildRun(t *testing.T) {
	ctx := context.Background()
	b, child := forkedWhileWaiting(t, true)
	call, _, _ := strings.Cut(child, "/")
	// The run that asked: the step the fork copied, in the origin's trace.
	var asked, trace string
	for _, s := range b.Spans {
		if s.Attrs["gen_ai.operation.name"] == "execute_tool" && s.Attrs["weft.session.id"] == "s_origin" {
			trace = s.TraceID
		}
	}
	for _, s := range b.Spans {
		if s.TraceID == trace && s.Attrs["gen_ai.agent.name"] == "support" && s.Attrs["weft.run.stopped_by"] == "calls_returned" {
			asked, _ = s.Attrs["weft.run.id"].(string)
		}
	}
	if asked == "" {
		t.Fatal("no run asked for the call")
	}
	// without is b less the rows of the runs in one trace ("" any), and
	// the app's rows under them.
	without := func(trace string, runs ...string) (rest obsdb.Batch) {
		gone := map[string]bool{}
		for range 2 {
			for _, s := range b.Spans {
				id, _ := s.Attrs["weft.run.id"].(string)
				if (trace == "" || s.TraceID == trace) && (slices.Contains(runs, id) || id == "" && gone[s.TraceID+s.ParentSpanID]) {
					gone[s.TraceID+s.SpanID] = true
				}
			}
		}
		for _, s := range b.Spans {
			if !gone[s.TraceID+s.SpanID] {
				rest.Spans = append(rest.Spans, s)
			}
		}
		for _, r := range b.Records {
			id, _ := r.Attrs["weft.run.id"].(string)
			if (trace == "" || r.TraceID == trace) && slices.Contains(runs, id) || id == "" && gone[r.TraceID+r.SpanID] {
				continue
			}
			rest.Records = append(rest.Records, r)
		}
		return rest
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, c := range []struct {
			id   string
			rest obsdb.Batch
		}{{asked, without(trace, asked, call, child)}, {child, without("", child)}} {
			db, read := open(t)
			write(t, db, b)
			if err := db.DeleteRun(ctx, c.id); err != nil {
				t.Fatal(err)
			}
			alone, readAlone := open(t)
			write(t, alone, c.rest)
			same(t, "deleted run "+c.id, read(), readAlone())
		}
	})
}

// TestSweepForkSharesChildRun: retention takes the older of two sessions
// that share a run id and leaves the newer whole.
func TestSweepForkSharesChildRun(t *testing.T) {
	const later = 240 * time.Hour
	forkCases(t, func(t *testing.T, b obsdb.Batch, child string) {
		keys, part := split(b)
		eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
			for _, k := range keys {
				newer, older := part(k)
				newer = cloned(newer)
				for i := range newer.Spans {
					newer.Spans[i].Start, newer.Spans[i].End = newer.Spans[i].Start.Add(later), newer.Spans[i].End.Add(later)
				}
				var end time.Time
				for i := range newer.Records {
					newer.Records[i].Time = newer.Records[i].Time.Add(later)
				}
				for _, s := range older.Spans {
					if s.End.After(end) {
						end = s.End
					}
				}
				db, read := open(t)
				write(t, db, older, newer)
				if _, err := db.Sweep(context.Background(), end.Add(later/2), nil); err != nil {
					t.Fatal(err)
				}
				alone, readAlone := open(t)
				write(t, alone, newer)
				same(t, "swept all but "+k.String(), read(), readAlone())
			}
		})
	})
}

// TestSweepTakesWhatNoRunStandsFor: rows no stored run or session stands
// for go by their own age, on both stores, and a younger one stays.
func TestSweepTakesWhatNoRunStandsFor(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	span := func(at time.Time, attrs map[string]any) obsdb.Batch {
		return obsdb.Batch{Spans: []obsdb.Span{{TraceID: strings.Repeat("1", 32), SpanID: "2222222222222222", Name: "GET /", Start: at, End: at, Attrs: attrs, Resource: map[string]any{}}}}
	}
	record := func(at time.Time, attrs map[string]any) obsdb.Batch {
		return obsdb.Batch{Records: []obsdb.Record{{Time: at, Body: "{}", Attrs: attrs, Resource: map[string]any{}}}}
	}
	session := map[string]any{"weft.session.id": "s1", "weft.session.namespace": "n"}
	cases := map[string]func(at time.Time) obsdb.Batch{
		"span":                  func(at time.Time) obsdb.Batch { return span(at, map[string]any{}) },
		"span of a session":     func(at time.Time) obsdb.Batch { return span(at, session) },
		"log line":              func(at time.Time) obsdb.Batch { return record(at, map[string]any{}) },
		"log line of a session": func(at time.Time) obsdb.Batch { return record(at, session) },
		"thread record, run, no session": func(at time.Time) obsdb.Batch {
			return record(at, map[string]any{"weft.record": "thread", "weft.run.id": "t:1"})
		},
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for name, of := range cases {
			db, read := open(t)
			write(t, db, of(now.Add(-48*time.Hour)))
			if _, err := db.Sweep(ctx, now.Add(-24*time.Hour), nil); err != nil {
				t.Fatal(err)
			}
			empty(t, name+", swept", read())
			write(t, db, of(now))
			kept := read()
			if _, err := db.Sweep(ctx, now.Add(-24*time.Hour), nil); err != nil {
				t.Fatal(err)
			}
			same(t, name+", young", read(), kept)
		}
		// What lands after its session was deleted.
		db, read := open(t)
		b := withApp(readCase(t, contractDir+"/session_nested"))
		k := obsdb.SessionKey{ID: "s_nested"}
		write(t, db, b)
		if err := db.DeleteSession(ctx, k); err != nil {
			t.Fatal(err)
		}
		var late obsdb.Batch
		for _, s := range b.Spans {
			if s.Attrs["weft.run.id"] == nil {
				late.Spans = append(late.Spans, s)
			}
		}
		for _, r := range b.Records {
			if r.Attrs["weft.run.id"] == nil {
				late.Records = append(late.Records, r)
			}
		}
		write(t, db, late)
		if err := db.DeleteSession(ctx, k); !errors.Is(err, obsdb.ErrNotFound) {
			t.Errorf("a second delete = %v, want ErrNotFound: the late rows do not name the session", err)
		}
		if _, err := db.Sweep(ctx, now, nil); err != nil {
			t.Fatal(err)
		}
		empty(t, "late rows of a deleted session, swept", read())
	})
}
