package obsdb_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// stepTurns writes turns of weft sessions as weft exports them: a step
// that asks for a call, the call, the step that answers, and the
// message's receipt.
func stepTurns(tb testing.TB, db obsdb.DB, at time.Time, session func(i int) (id string, turn int), n int) {
	tb.Helper()
	var b obsdb.Batch
	for i := range n {
		sid, number := session(i)
		key := obsdb.SessionKey{ID: sid}
		turn := fmt.Sprintf("t:%s-%d", sid, number)
		trace, start := obsdb.TurnTrace(key, turn), at.Add(time.Duration(i)*time.Millisecond)
		span := func(k int, name, op, run, parent string, attrs map[string]any) {
			attrs["gen_ai.operation.name"], attrs["weft.run.id"], attrs["weft.session.id"] = op, run, sid
			attrs["weft.turn"], attrs["gen_ai.agent.name"] = int64(number), "bench"
			t := start.Add(time.Duration(k) * 10 * time.Microsecond)
			b.Spans = append(b.Spans, obsdb.Span{TraceID: trace, SpanID: fmt.Sprintf("%s%012x", trace[:3], i<<4|k), ParentSpanID: parent,
				Name: name, Kind: 1, Start: t, End: t.Add(time.Microsecond), StatusCode: 1, Service: "bench", Attrs: attrs})
		}
		for k, stopped := range []string{"calls_returned", "final_answer"} {
			run := fmt.Sprintf("%s%x", trace[:31], k)
			root := fmt.Sprintf("%s%012x", trace[:3], i<<4|k*4)
			span(k*4, "invoke_agent bench", "invoke_agent", run, "", map[string]any{"weft.run.steps": int64(1), "weft.run.stopped_by": stopped,
				"gen_ai.usage.input_tokens": int64(10), "gen_ai.usage.output_tokens": int64(5)})
			span(k*4+1, "chat script", "chat", run, root, map[string]any{"weft.step.index": int64(k)})
			if k == 0 {
				span(2, "execute_tool lookup", "execute_tool", fmt.Sprintf("m%s.c1", trace[:26]), root, map[string]any{"weft.step.index": int64(0)})
			}
		}
		b.Records = append(b.Records, obsdb.Record{Time: start, EventName: "weft.thread.receipt", Severity: 9, Service: "bench",
			Body:  `{"kind":"receipt","state":"accepted"}`,
			Attrs: map[string]any{"weft.record": obsdb.RecordThread, "weft.run.id": turn, "weft.session.id": sid, "weft.turn": int64(number)}})
		if len(b.Spans) >= 5000 || i == n-1 {
			if err := db.Write(context.Background(), b); err != nil {
				tb.Fatal(err)
			}
			b = obsdb.Batch{}
		}
	}
}

// BenchmarkTurns: the reads behind the session pages, over 20,000
// sessions of one turn, a session of 2,000 turns, and 50 sessions of
// 1,000 — the list's newest page — on both stores.
//
//	WEFT_CLICKHOUSE_DSN=… go test ./obsdb -run '^$' -bench Turns -benchtime 10x
func BenchmarkTurns(b *testing.B) {
	for _, store := range []struct {
		name string
		open func(b *testing.B) obsdb.DB
	}{
		{"sqlite", func(b *testing.B) obsdb.DB {
			db, err := sqlite.Open(b.TempDir() + "/bench.db")
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = db.Close() })
			return db
		}},
		{"clickhouse", func(b *testing.B) obsdb.DB {
			if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
				b.Skip("WEFT_CLICKHOUSE_DSN not set")
			}
			db, _ := freshClickHouse(b)
			return db
		}},
	} {
		b.Run(store.name, func(b *testing.B) {
			db, ctx := store.open(b), context.Background()
			at := time.Now().UTC().Add(-5 * time.Hour)
			long := obsdb.SessionKey{ID: "s_long"}
			stepTurns(b, db, at, func(i int) (string, int) { return long.ID, i + 1 }, 2000)
			stepTurns(b, db, at.Add(time.Hour), func(i int) (string, int) { return fmt.Sprintf("s_%05d", i), 1 }, 20000)
			page, err := db.Turns(ctx, obsdb.TurnQuery{Session: long, Newest: true, Limit: 1})
			if err != nil || page.Total != 2000 {
				b.Fatalf("Turns = %d of %d, %v; want the last of 2000", len(page.Turns), page.Total, err)
			}
			bench := func(name string, read func() (int, error), want int) {
				b.Run(name, func(b *testing.B) {
					for b.Loop() {
						if n, err := read(); err != nil || n != want {
							b.Fatalf("%d, %v; want %d", n, err, want)
						}
					}
				})
			}
			sessions := func(q obsdb.SessionQuery) func() (int, error) {
				return func() (int, error) {
					p, err := db.Sessions(ctx, q)
					return len(p.Sessions), err
				}
			}
			bench("list 50 of 20000", sessions(obsdb.SessionQuery{Limit: 50}), 50)
			bench("list succeeded 50 of 20000", sessions(obsdb.SessionQuery{Limit: 50, Status: obsdb.TurnSucceeded}), 50)
			bench("session of 2000 turns", func() (int, error) { r, err := db.Session(ctx, long); return r.Turns, err }, 2000)
			bench("50 turns of 2000", func() (int, error) {
				p, err := db.Turns(ctx, obsdb.TurnQuery{Session: long, Newest: true})
				return len(p.Turns), err
			}, 50)
			bench("one turn of 2000", func() (int, error) {
				d, err := db.Turn(ctx, long, page.Turns[0].Key)
				return len(d.Runs), err
			}, 2)
			bench("a step's run", func() (int, error) { d, err := db.Run(ctx, page.Turns[0].Runs[0].ID); return d.Steps, err }, 1)
			stepTurns(b, db, at.Add(2*time.Hour), func(i int) (string, int) { return fmt.Sprintf("s_wide%02d", i%50), i/50 + 1 }, 50000)
			bench("list 50 of 1000 turns each", sessions(obsdb.SessionQuery{Limit: 50}), 50)
		})
	}
}
