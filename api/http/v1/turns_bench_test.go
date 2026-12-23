package v1

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// BenchmarkSessionPage: a page of 50 turns out of 50 and out of 2,000,
// on both stores. The turns of the page carry their messages, the input
// of each run the 100 messages before it. And one turn of 500 steps.
//
//	WEFT_CLICKHOUSE_DSN=… go test ./api/http/v1 -run '^$' -bench SessionPage -benchtime 10x
func BenchmarkSessionPage(b *testing.B) {
	sqliteDB := func(b *testing.B) obsdb.DB {
		db, err := sqlite.Open(b.TempDir() + "/bench.db")
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = db.Close() })
		return db
	}
	clickhouseDB := func(b *testing.B) obsdb.DB {
		if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
			b.Skip("WEFT_CLICKHOUSE_DSN not set")
		}
		return freshClickHouse(b)
	}
	for name, open := range map[string]func(*testing.B) obsdb.DB{"sqlite": sqliteDB, "clickhouse": clickhouseDB} {
		b.Run(name, func(b *testing.B) {
			db := open(b)
			srv := New(DB(db))
			b.Cleanup(func() { _ = srv.Close() })
			h := srv.Handler()
			for _, n := range []int{50, 2000} {
				id := fmt.Sprintf("s_%d", n)
				longSession(b, db, id, n, 2)
				for _, path := range []string{"turns", "timeline", "conversation"} {
					b.Run(fmt.Sprintf("%s 50 of %d", path, n), func(b *testing.B) {
						for b.Loop() {
							code, _, body := get(b, h, "/weftbase/v1/sessions/"+id+"/"+path+"?tail=1&limit=50")
							if code != http.StatusOK || strings.Count(body, `"turn_key"`)+strings.Count(body, `"key"`) < 50 {
								b.Fatalf("%d %.200s", code, body)
							}
							b.ReportMetric(float64(len(body))/1024, "KB")
						}
					})
				}
			}
			longSession(b, db, "s_steps", 1, 500)
			b.Run("conversation 1 of 500 steps", func(b *testing.B) {
				for b.Loop() {
					if code, _, body := get(b, h, "/weftbase/v1/sessions/s_steps/conversation"); code != http.StatusOK || !strings.Contains(body, `"reply":"answer 1"`) {
						b.Fatalf("%d %.200s", code, body)
					}
				}
			})
		})
	}
}

// longSession writes a weft session of n turns of steps model steps.
func longSession(b *testing.B, db obsdb.DB, id string, n, steps int) {
	b.Helper()
	key, at := obsdb.SessionKey{ID: id}, time.Now().UTC().Add(-time.Hour)
	said := func(role, text string) string {
		return `{"role":"` + role + `","content":[{"type":"text","text":"` + text + `"}]}`
	}
	history := strings.TrimSuffix(strings.Repeat(said("user", strings.Repeat("words ", 20))+","+said("assistant", strings.Repeat("words ", 40))+",", 50), ",")
	var batch obsdb.Batch
	for i := 1; i <= n; i++ {
		turn := fmt.Sprintf("t:%s-%d", id, i)
		trace, start := obsdb.TurnTrace(key, turn), at.Add(time.Duration(i)*time.Second)
		for k := range steps {
			stopped := "calls_returned"
			if k == steps-1 {
				stopped = "final_answer"
			}
			run, t := fmt.Sprintf("%s%03x", trace[:29], k), start.Add(time.Duration(k)*100*time.Millisecond)
			attrs := func(extra map[string]any) map[string]any {
				m := map[string]any{"weft.run.id": run, "weft.session.id": id, "weft.turn": int64(i), "gen_ai.agent.name": "bench"}
				for k, v := range extra {
					m[k] = v
				}
				return m
			}
			root := fmt.Sprintf("%s%03x", trace[:13], k*2)
			batch.Spans = append(batch.Spans,
				obsdb.Span{TraceID: trace, SpanID: root, Name: "invoke_agent bench", Kind: 1, Start: t, End: t.Add(50 * time.Millisecond), Service: "bench",
					Attrs: attrs(map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.steps": int64(1), "weft.run.stopped_by": stopped, "gen_ai.usage.input_tokens": int64(10)})},
				obsdb.Span{TraceID: trace, SpanID: fmt.Sprintf("%s%03x", trace[:13], k*2+1), ParentSpanID: root, Name: "chat script", Kind: 1, Start: t, End: t.Add(40 * time.Millisecond), Service: "bench",
					Attrs: attrs(map[string]any{"gen_ai.operation.name": "chat", "weft.step.index": int64(k)})})
			if i <= n-50 {
				continue // off the page: no answer reads its messages
			}
			for m, body := range []string{"[" + history + "," + said("user", fmt.Sprintf("question %d", i)) + "]", "[" + said("assistant", fmt.Sprintf("answer %d", i)) + "]"} {
				batch.Records = append(batch.Records, obsdb.Record{Time: t.Add(time.Duration(m) * time.Millisecond), EventName: "weft.messages", Severity: 9, Service: "bench", Body: body,
					Attrs: attrs(map[string]any{"weft.record": "messages", "weft.step.index": int64(k), "weft.messages.index": int64(m), "weft.messages.input": m == 0})})
			}
		}
	}
	if err := db.Write(context.Background(), batch); err != nil {
		b.Fatal(err)
	}
}
