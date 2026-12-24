package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb"
	"github.com/weftbase/weftbase/obsdb/obsdbtest"
	"github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/sessions"
	"github.com/weftbase/weftbase/store"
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

// longShapes are three sessions of 10,000 steps.
var longShapes = []obsdbtest.Steps{
	{Session: "s_runs", Turns: 1, Runs: 10_000, Steps: 1, Inputs: 300},
	{Session: "s_turns", Turns: 2000, Runs: 5, Steps: 1, Inputs: 300},
	{Session: "s_run", Turns: 1, Runs: 1, Steps: 10_000},
}

// BenchmarkLongSteps: the reads a session's page makes, over 10,000
// steps in one turn's runs, in 2,000 turns, and in one run, on both
// stores.
//
//	WEFT_CLICKHOUSE_DSN=… go test ./api/http/v1 -run '^$' -bench LongSteps -benchtime 5x
func BenchmarkLongSteps(b *testing.B) {
	for _, name := range []string{"sqlite", "clickhouse"} {
		b.Run(name, func(b *testing.B) {
			var db obsdb.DB
			if name == "sqlite" {
				f, err := sqlite.Open(b.TempDir() + "/bench.db")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = f.Close() })
				db = f
			} else if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
				b.Skip("WEFT_CLICKHOUSE_DSN not set")
			} else {
				db = freshClickHouse(b)
			}
			h := New(DB(db)).Handler()
			for _, s := range longShapes {
				s.Write(b, db)
				turn := "/v1/sessions/" + s.Session + "/turns/" + s.Key(s.Turns-1)
				last := s.Runs*s.Steps - 2
				for _, read := range []struct{ name, path string }{
					{"session", "/v1/sessions/" + s.Session},
					{"turns", "/v1/sessions/" + s.Session + "/turns?tail=1&limit=50"},
					{"conversation", "/v1/sessions/" + s.Session + "/conversation?tail=1"},
					{"turn", turn},
					{"first steps", turn + "/steps?limit=100"},
					{"last steps", turn + "/steps?tail=1&limit=100"},
					{"steps and spans", turn + "/steps?tail=1&limit=100&include=spans"},
					{"steps of a tool", turn + "/steps?tail=1&limit=100&tool=look"},
					{"issues", "/v1/sessions/" + s.Session + "/issues"},
					{"family", "/v1/sessions/" + s.Session + "/family"},
					{"one step", fmt.Sprintf("%s/steps/%d", turn, last)},
				} {
					b.Run(s.Session+"/"+read.name, func(b *testing.B) {
						for b.Loop() {
							code, _, body := get(b, h, "/weftbase"+read.path)
							if code != http.StatusOK {
								b.Fatalf("%d %.200s", code, body)
							}
							b.ReportMetric(float64(len(body))/1024, "KB")
						}
					})
				}
			}
		})
	}
}

// BenchmarkApprovals: opening an approval of a turn of 10,000 steps, and
// listing the apps' waits among 10,000 sessions that asked once and were
// answered, and 200 that wait.
//
//	TMPDIR=$HOME/.cache WEFT_CLICKHOUSE_DSN=… go test ./api/http/v1 -run '^$' -bench Approvals -benchtime 5x -timeout 30m
func BenchmarkApprovals(b *testing.B) {
	for _, name := range []string{"sqlite", "clickhouse"} {
		b.Run(name, func(b *testing.B) {
			var db obsdb.DB
			if name == "sqlite" {
				f, err := sqlite.Open(b.TempDir() + "/bench.db")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = f.Close() })
				db = f
			} else if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
				b.Skip("WEFT_CLICKHOUSE_DSN not set")
			} else {
				db = freshClickHouse(b)
			}
			f := ledgerOver(b, db)
			read := func(name, path, has string, n int) {
				b.Run(name, func(b *testing.B) {
					for b.Loop() {
						rec := httptest.NewRecorder()
						f.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
						if got := strings.Count(rec.Body.String(), has); rec.Code != http.StatusOK || got != n {
							b.Fatalf("%d, %d of %d: %.300s", rec.Code, got, n, rec.Body)
						}
					}
				})
			}
			for _, s := range []obsdbtest.Steps{longShapes[0], longShapes[2]} {
				s.Write(b, db)
				// The ledger's run is the trace's last that asked.
				run, call := s.Run(0, max(s.Runs-2, 0)), fmt.Sprintf("c0_%d", s.Runs*s.Steps-2)
				f.admit(b, "", "go on", 0)
				held := f.run(b, wire.Ack{Status: wire.StatusParked, Checkpoint: json.RawMessage(`{}`),
					Pending: []wire.PendingCall{{CallID: call, Tool: "lookup", Args: json.RawMessage(`{}`)}}})
				as, err := f.ledger.RunApprovals(context.Background(), f.s, held)
				if err != nil {
					b.Fatal(err)
				}
				if err := f.control.InTx(context.Background(), func(tx store.Tx) error {
					for _, q := range []string{`PRAGMA defer_foreign_keys = ON`, `UPDATE approvals SET run_id = '` + run + `' WHERE run_id = '` + held + `'`,
						`UPDATE runs SET id = '` + run + `', chain_id = '` + run + `' WHERE id = '` + held + `'`} {
						if _, err := store.Exec(tx, q); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					b.Fatal(err)
				}
				read("an approval of "+s.Session, "/v1/approvals/"+as[held][0].ID, `"result_line"`, 20)
			}
			answered(b, db, time.Now().UTC().Add(-time.Hour), 10_000, 0)
			read("app waits, none of 10000", "/v1/approvals?include=app", `"wait_id"`, 0)
			answered(b, db, time.Now().UTC().Add(-time.Minute), 200, 200)
			read("app waits, 200 of 10200", "/v1/approvals?include=app", `"wait_id"`, 100)
		})
	}
}

// answered writes n sessions of a step that asked for a call; the last
// open of them still wait for its answer.
func answered(b *testing.B, db obsdb.DB, at time.Time, n, open int) {
	b.Helper()
	var batch obsdb.Batch
	for i := range n {
		id := fmt.Sprintf("s_asked%d_%05d", open, i)
		trace, start := obsdb.TurnTrace(obsdb.SessionKey{ID: id}, "t:"+id), at.Add(time.Duration(i)*time.Millisecond)
		batch.Spans = append(batch.Spans, obsdb.Span{TraceID: trace, SpanID: trace[:16], Name: "invoke_agent bench", Kind: 1,
			Start: start, End: start.Add(time.Millisecond), StatusCode: 1, Service: "bench",
			Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": trace[:31], "weft.session.id": id, "weft.turn": int64(1),
				"gen_ai.agent.name": "bench", "weft.run.steps": int64(1), "weft.run.stopped_by": "calls_returned"}})
		body := fmt.Sprintf(`{"wait_id":"w_%s","call_id":"c1","tool":"pay","at":%q`, id, start.Format(time.RFC3339Nano))
		record := func(kind, body string) {
			batch.Records = append(batch.Records, obsdb.Record{Time: start.Add(time.Millisecond), EventName: "weft.thread." + kind, Severity: 9, Service: "bench",
				TraceID: trace, Body: body, Attrs: map[string]any{"weft.record": obsdb.RecordThread, "weft.session.id": id, "weft.run.id": "t:" + id, "weft.turn": int64(1)}})
		}
		record("approval.request", body+"}")
		if i < n-open {
			record("approval.decision", body+`,"outcome":"approve","via":"user"}`)
		}
		if len(batch.Spans) >= 5000 || i == n-1 {
			if err := db.Write(context.Background(), batch); err != nil {
				b.Fatal(err)
			}
			batch = obsdb.Batch{}
		}
	}
}

// BenchmarkSessionCost: what the priced session reads cost, on both
// stores: a session of 2,000 turns, a page of 50 sessions of 1,000 runs
// each, and a page out of 100,000 sessions the ledger holds too, plain
// and with a status filter, and the statistics over them. The files go
// under TMPDIR.
//
//	TMPDIR=$HOME/.cache WEFT_CLICKHOUSE_DSN=… go test ./api/http/v1 -run '^$' -bench SessionCost -benchtime 5x -timeout 30m
func BenchmarkSessionCost(b *testing.B) {
	for _, name := range []string{"sqlite", "clickhouse"} {
		b.Run(name, func(b *testing.B) {
			var db obsdb.DB
			if name == "sqlite" {
				f, err := sqlite.Open(b.TempDir() + "/bench.db")
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = f.Close() })
				db = f
			} else if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
				b.Skip("WEFT_CLICKHOUSE_DSN not set")
			} else {
				db = freshClickHouse(b)
			}
			f := ledgerOver(b, db)
			read := func(name, path, has string, n int) {
				b.Run(name, func(b *testing.B) {
					for b.Loop() {
						rec := httptest.NewRecorder()
						f.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
						if got := strings.Count(rec.Body.String(), has); rec.Code != http.StatusOK || got != n {
							b.Fatalf("%d, %d of %d: %.300s", rec.Code, got, n, rec.Body)
						}
					}
				})
			}
			at := time.Now().UTC().Add(-time.Hour)
			shortTurns(b, db, at, 2000, func(i int) (string, int) { return "s_long", i + 1 })
			read("session of 2000 turns", "/v1/sessions/s_long", `"turns":2000,`, 1)
			manySessions(b, f, at, 100_000)
			read("list 50 of 100000", "/v1/sessions?limit=50", `"session_id"`, 50)
			read("list 50 succeeded of 100000", "/v1/sessions?limit=50&status=succeeded", `"session_id"`, 50)
			for _, by := range []string{"total", "agent", "tool"} {
				read("stats by "+by+" of 100000", "/v1/stats?since=24h&by="+by, `"by":"`+by, 1)
			}
			shortTurns(b, db, at.Add(30*time.Minute), 25_000, func(i int) (string, int) { return fmt.Sprintf("s_wide%02d", i%50), i/50 + 1 })
			read("list 50 of 1000 runs each", "/v1/sessions?limit=50", `"session_id":"s_wide`, 50)
		})
	}
}

// manySessions writes n sessions of one turn, each held by the ledger
// too.
func manySessions(b *testing.B, f *ledgerFixture, at time.Time, n int) {
	b.Helper()
	shortTurns(b, f.traces.DB, at, n, func(i int) (string, int) { return fmt.Sprintf("s_%06d", i+1), 1 })
	run, err := f.ledger.Admit(context.Background(), f.s, events.System,
		sessions.AdmitRequest{Agent: "support", SessionID: "s_000000", TraceTurn: 1, Input: wire.Input{Prompt: "hi"}})
	if err != nil {
		b.Fatal(err)
	}
	if err := f.control.InTx(context.Background(), func(tx store.Tx) error {
		if _, err := store.Exec(tx, `CREATE TEMP TABLE one AS SELECT * FROM runs WHERE id = ?`, run.ID); err != nil {
			return err
		}
		rows, err := store.Query(tx, `SELECT name FROM pragma_table_info('one')`)
		if err != nil {
			return err
		}
		var from []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				return err
			}
			switch c {
			case "id", "chain_id":
				c = `printf('run_%06d', n)`
			case "session_id":
				c = `printf('s_%06d', n)`
			case "status":
				c = `'succeeded'`
			case "updated_at": // the traces are heard of later
				c = `'2026-01-01T00:00:00.000000000Z'`
			}
			from = append(from, c)
		}
		_ = rows.Close()
		if _, err = store.Exec(tx, `WITH RECURSIVE k(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM k WHERE n < ?)
			INSERT INTO runs SELECT `+strings.Join(from, ", ")+` FROM k, one`, n); err != nil {
			return err
		}
		_, err = store.Exec(tx, `UPDATE runs SET status = 'succeeded', updated_at = '2026-01-01T00:00:00.000000000Z' WHERE id = ?`, run.ID)
		return err
	}); err != nil {
		b.Fatal(err)
	}
}

// shortTurns writes n turns of two model steps, each a run.
func shortTurns(b *testing.B, db obsdb.DB, at time.Time, n int, session func(i int) (id string, turn int)) {
	b.Helper()
	var batch obsdb.Batch
	for i := range n {
		id, turn := session(i)
		key := obsdb.SessionKey{ID: id}
		trace, start := obsdb.TurnTrace(key, fmt.Sprintf("t:%s-%d", id, turn)), at.Add(time.Duration(i)*10*time.Millisecond)
		for k, stopped := range []string{"calls_returned", "final_answer"} {
			batch.Spans = append(batch.Spans, obsdb.Span{TraceID: trace, SpanID: fmt.Sprintf("%s%d", trace[:15], k), Name: "invoke_agent bench", Kind: 1,
				Start: start.Add(time.Duration(k) * time.Millisecond), End: start.Add(time.Duration(k+1) * time.Millisecond), StatusCode: 1, Service: "bench",
				Attrs: map[string]any{"gen_ai.operation.name": "invoke_agent", "weft.run.id": fmt.Sprintf("%s%d", trace[:31], k), "weft.session.id": id,
					"weft.turn": int64(turn), "gen_ai.agent.name": "bench", "gen_ai.provider.name": "anthropic", "gen_ai.request.model": "claude-fable-5",
					"weft.run.steps": int64(1), "weft.run.stopped_by": stopped, "gen_ai.usage.input_tokens": int64(10), "gen_ai.usage.output_tokens": int64(5)}})
		}
		if len(batch.Spans) >= 5000 || i == n-1 {
			if err := db.Write(context.Background(), batch); err != nil {
				b.Fatal(err)
			}
			batch = obsdb.Batch{}
		}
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
