package obsdb_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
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
	"github.com/weftbase/weftbase/obsdb/sqlite"
)

// tables is every row of every table a store holds, a line per row, by
// table: what a deletion is held to, whatever a read would answer.
type tables map[string][]string

// eachStore runs f once per backend: open is a fresh store and what
// reads its tables.
func eachStore(t *testing.T, f func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables))) {
	t.Run("sqlite", func(t *testing.T) {
		f(t, func(t *testing.T) (obsdb.DB, func() tables) {
			path := filepath.Join(t.TempDir(), "traces.db")
			db, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			h, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = h.Close(); _ = db.Close() })
			return db, func() tables { return sqliteTables(t, h) }
		})
	})
	t.Run("clickhouse", func(t *testing.T) {
		if os.Getenv("WEFT_CLICKHOUSE_DSN") == "" {
			t.Skip("WEFT_CLICKHOUSE_DSN not set")
		}
		f(t, func(t *testing.T) (obsdb.DB, func() tables) {
			db, conn := freshClickHouse(t)
			return db, func() tables {
				return readTables(t, func(q string) ([]string, error) {
					rs, err := conn.Query(context.Background(), q)
					if err != nil {
						return nil, err
					}
					defer func() { _ = rs.Close() }()
					var out []string
					for rs.Next() {
						var row string
						if err := rs.Scan(&row); err != nil {
							return nil, err
						}
						// The driver writes a map's keys in no order.
						var v any
						if json.Unmarshal([]byte(row), &v) == nil {
							b, _ := json.Marshal(v)
							row = string(b)
						}
						out = append(out, row)
					}
					return out, rs.Err()
				}, `SELECT name FROM system.tables WHERE database = currentDatabase() AND engine LIKE '%MergeTree' AND name NOT IN ('obsdb_migrations', 'weft_swept') ORDER BY name`,
					func(table string) string {
						final := " FINAL"
						if table == "otel_traces" || table == "otel_logs" {
							final = ""
						}
						return `SELECT DISTINCT toJSONString(tuple(* EXCEPT (InsertTime, Ver))) FROM ` + table + final
					})
			}
		})
	})
}

// readTables reads the tables of what was recorded: not the store's own
// marks, its migrations and how far back it was swept.
func readTables(t *testing.T, read func(q string) ([]string, error), names string, row func(table string) string) tables {
	t.Helper()
	list, err := read(names)
	if err != nil || len(list) < 6 {
		t.Fatalf("tables = %v, %v", list, err)
	}
	out := tables{}
	for _, name := range list {
		rows, err := read(row(name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		slices.Sort(rows)
		out[name] = rows
	}
	return out
}

// sqliteTables leaves out the rowids run_search and runs_fts share, the
// one thing in a row that says when it was written.
func sqliteTables(t *testing.T, h *sql.DB) tables {
	read := func(q string) (out []string, err error) {
		rs, err := h.Query(q)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rs.Close() }()
		cols, err := rs.Columns()
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			row, dest := make([]any, len(cols)), make([]any, len(cols))
			for i := range row {
				dest[i] = &row[i]
			}
			if err := rs.Scan(dest...); err != nil {
				return nil, err
			}
			var parts []string
			for i, c := range cols {
				if len(cols) == 1 {
					parts = append(parts, fmt.Sprint(row[i]))
				} else if c != "id" && c != "seq" {
					parts = append(parts, fmt.Sprintf("%s=%v", c, row[i]))
				}
			}
			out = append(out, strings.Join(parts, " "))
		}
		return out, rs.Err()
	}
	return readTables(t, read, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'runs_fts_%' AND name NOT LIKE 'sqlite_%' AND name NOT IN ('obsdb_migrations', 'swept') ORDER BY name`,
		func(table string) string { return `SELECT * FROM ` + table })
}

// same fails t for every table whose rows differ.
func same(t *testing.T, what string, got, want tables) {
	t.Helper()
	for name, rows := range want {
		if slices.Equal(got[name], rows) {
			continue
		}
		for _, r := range got[name] {
			if !slices.Contains(rows, r) {
				t.Errorf("%s: %s holds a row it must not:\n  %.600s", what, name, r)
			}
		}
		for _, r := range rows {
			if !slices.Contains(got[name], r) {
				t.Errorf("%s: %s lost a row:\n  %.600s", what, name, r)
			}
		}
	}
}

// caseDirs is every contract case, and withApp its input with what an
// app adds under each tool call: a span of its own that names no run,
// and a log line under each of the two.
func caseDirs(t *testing.T) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(contractDir, "*"))
	if err != nil || len(dirs) < 10 {
		t.Fatalf("cases = %d, %v", len(dirs), err)
	}
	return dirs
}

func withApp(b obsdb.Batch) obsdb.Batch {
	out := b
	for _, s := range b.Spans {
		if s.Attrs["gen_ai.operation.name"] != "execute_tool" {
			continue
		}
		first := "a"
		if s.SpanID[:1] == first {
			first = "b"
		}
		app := obsdb.Span{TraceID: s.TraceID, SpanID: first + s.SpanID[1:], ParentSpanID: s.SpanID, Name: "db query", Kind: 3,
			Start: s.Start, End: s.End, Service: s.Service, Attrs: map[string]any{"db.system": "postgresql"}, Resource: map[string]any{}}
		out.Spans = append(out.Spans, app)
		for _, id := range []string{s.SpanID, app.SpanID} {
			out.Records = append(out.Records, obsdb.Record{Time: s.Start, TraceID: s.TraceID, SpanID: id, Severity: 9,
				Body: "app line under " + id, Service: s.Service, Attrs: map[string]any{}, Resource: map[string]any{}})
		}
	}
	return out
}

func keyOf(attrs map[string]any) obsdb.SessionKey {
	id, _ := attrs["weft.session.id"].(string)
	if id == "" {
		return obsdb.SessionKey{}
	}
	ns, _ := attrs["weft.session.namespace"].(string)
	return obsdb.SessionKey{Namespace: ns, ID: id}
}

// split is b's sessions, and part the rows of one of them: those that
// name it, and those that name none in a trace that is its alone.
func split(b obsdb.Batch) (keys []obsdb.SessionKey, part func(obsdb.SessionKey) (its, rest obsdb.Batch)) {
	traces := map[string]obsdb.SessionKey{}
	see := func(trace string, k obsdb.SessionKey) {
		if k.IsZero() {
			return
		}
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
		if _, ok := traces[trace]; !ok && trace != "" {
			traces[trace] = k
		}
	}
	for _, s := range b.Spans {
		see(s.TraceID, keyOf(s.Attrs))
	}
	for _, r := range b.Records {
		see(r.TraceID, keyOf(r.Attrs))
	}
	slices.SortFunc(keys, obsdb.SessionKey.Compare)
	return keys, func(k obsdb.SessionKey) (its, rest obsdb.Batch) {
		owns := func(trace string, attrs map[string]any) bool {
			of := keyOf(attrs)
			if of.IsZero() {
				of = traces[trace]
			}
			return of == k
		}
		for _, s := range b.Spans {
			if owns(s.TraceID, s.Attrs) {
				its.Spans = append(its.Spans, s)
			} else {
				rest.Spans = append(rest.Spans, s)
			}
		}
		for _, r := range b.Records {
			if owns(r.TraceID, r.Attrs) {
				its.Records = append(its.Records, r)
			} else {
				rest.Records = append(rest.Records, r)
			}
		}
		return its, rest
	}
}

func write(t *testing.T, db obsdb.DB, bs ...obsdb.Batch) {
	t.Helper()
	for _, b := range bs {
		if err := db.Write(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDeleteSessionTables: of every contract case, deleting a session
// leaves each table as if the session had never been written — no row
// of it anywhere, search and rollup rows, spans and records with no run
// row included, and every other session's rows (one of the same id in
// another namespace, a fork that repeats its turn ids, a subagent's child)
// untouched, with the stored agent configuration they share.
func TestDeleteSessionTables(t *testing.T) {
	ctx := context.Background()
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		n := 0
		for _, dir := range caseDirs(t) {
			b := withApp(readCase(t, dir))
			keys, part := split(b)
			if len(keys) == 0 {
				continue
			}
			n += len(keys)
			t.Run(filepath.Base(dir), func(t *testing.T) {
				t.Parallel()
				body := []byte(`{"name":"shared"}`)
				shared := obsdb.StoredManifest{Hash: obsdb.ManifestHash(body), Body: body, FirstSeen: time.Unix(1, 0)}
				putShared := func(db obsdb.DB) {
					if err := db.(obsdb.ManifestStore).PutManifest(ctx, shared); err != nil {
						t.Fatal(err)
					}
				}
				for _, k := range keys {
					_, rest := part(k)
					db, read := open(t)
					putShared(db)
					write(t, db, b)
					if err := db.DeleteSession(ctx, k); err != nil {
						t.Fatalf("delete %s: %v", k, err)
					}
					never, readNever := open(t)
					putShared(never)
					write(t, never, rest)
					same(t, "deleted "+k.String(), read(), readNever())
					if err := db.DeleteSession(ctx, k); !errors.Is(err, obsdb.ErrNotFound) {
						t.Errorf("a second delete of %s = %v, want ErrNotFound", k, err)
					}
				}
			})
		}
		if n < 20 {
			t.Errorf("%d sessions deleted over the cases, want at least 20", n)
		}
	})
}

// TestSweepTables: once retention is past everything a case wrote, no
// table holds a row of it, what no run row stands for included, but for
// every row of a session that waits for a person.
func TestSweepTables(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, dir := range caseDirs(t) {
			b := withApp(readCase(t, dir))
			keys, part := split(b)
			if len(keys) == 0 {
				continue
			}
			t.Run(filepath.Base(dir), func(t *testing.T) {
				t.Parallel()
				db, read := open(t)
				write(t, db, b)
				waits, err := db.Sessions(context.Background(), obsdb.SessionQuery{Awaiting: true})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Sweep(context.Background(), time.Now(), nil); err != nil {
					t.Fatal(err)
				}
				kept, readKept := open(t)
				for _, s := range waits.Sessions {
					its, _ := part(s.Key())
					write(t, kept, its)
				}
				if len(waits.Sessions) > 0 != slices.Contains([]string{"wait_open", "wait_quorum"}, filepath.Base(dir)) {
					t.Errorf("sessions that wait = %v", waits.Sessions)
				}
				same(t, "swept", read(), readKept())
			})
		}
	})
}

// TestSweepKeepsNewerSessions: retention takes the sessions older than
// it and leaves a newer one whole, though they share an id (another
// namespace) or turn ids (a fork): each table is as if only the newer
// one had been written.
func TestSweepKeepsNewerSessions(t *testing.T) {
	const later = 240 * time.Hour
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, name := range []string{"session_namespaces", "session_forked", "subagent_child"} {
			b := withApp(readCase(t, filepath.Join(contractDir, name)))
			keys, part := split(b)
			if len(keys) < 2 {
				t.Fatalf("%s: sessions = %v, want two", name, keys)
			}
			for _, k := range keys {
				newer, older := part(k)
				for i := range newer.Spans {
					newer.Spans[i].Start, newer.Spans[i].End = newer.Spans[i].Start.Add(later), newer.Spans[i].End.Add(later)
				}
				for i := range newer.Records {
					newer.Records[i].Time = newer.Records[i].Time.Add(later)
				}
				db, read := open(t)
				write(t, db, older, newer)
				if _, err := db.Sweep(context.Background(), fixtureEpoch.Add(later/2), nil); err != nil {
					t.Fatal(err)
				}
				alone, readAlone := open(t)
				write(t, alone, newer)
				same(t, name+": swept all but "+k.String(), read(), readAlone())
			}
		}
	})
}

// TestContractAnyOrder: every case reads the same whatever order its
// spans and records arrive in, in batches of any size and each row
// twice, as a retried export sends it.
func TestContractAnyOrder(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, dir := range caseDirs(t) {
			t.Run(filepath.Base(dir), func(t *testing.T) {
				t.Parallel()
				want := readExpect(t, dir)
				b := readCase(t, dir)
				for seed := range uint64(2) {
					db, _ := open(t)
					write(t, db, shuffled(b, seed)...)
					what := fmt.Sprintf("seed %d", seed)
					diffJSON(t, what, dir, observeRuns(t, db), want.Runs)
					diffJSON(t, what, dir, observeSessions(t, db), want.Sessions)
					if want.Sessions != nil {
						diffJSON(t, what, dir, observeTurns(t, db), want.Turns)
					}
					checkSessionEvents(t, what, dir, db, threadRecordsOf(t, dir))
					obsdbtest.CheckTurnFactFilters(t, db)
				}
			})
		}
	})
}

// shuffled is every row of b twice, in an order and in batches seed picks.
func shuffled(b obsdb.Batch, seed uint64) (out []obsdb.Batch) {
	rng := rand.New(rand.NewPCG(seed, 28)) //nolint:gosec // a fixed order, not a secret
	var rows []obsdb.Batch
	for range 2 {
		for _, s := range b.Spans {
			rows = append(rows, obsdb.Batch{Spans: []obsdb.Span{s}})
		}
		for _, r := range b.Records {
			rows = append(rows, obsdb.Batch{Records: []obsdb.Record{r}})
		}
	}
	rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	for len(rows) > 0 {
		var one obsdb.Batch
		n := min(1+rng.IntN(12), len(rows))
		for _, r := range rows[:n] {
			one.Spans = append(one.Spans, r.Spans...)
			one.Records = append(one.Records, r.Records...)
		}
		out, rows = append(out, one), rows[n:]
	}
	return out
}

// TestSweepTurnWhole: a turn goes when all of it is past retention, and
// loses none of its early steps, their calls or a Subagent child before.
func TestSweepTurnWhole(t *testing.T) {
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		helper := pipelineAgent(p, "helper", wefttest.Script(wefttest.Say("yes")))
		def := obsdbtest.Define(t, "asker", pipelineAgent(p, "asker", wefttest.Script(
			wefttest.ToolCalls(wefttest.Call{Name: "ask", ID: "c1", Args: `{"prompt":"p"}`}), wefttest.Say("done")),
			core.Subagent("ask", "Ask the helper.", helper, core.NoApproval())))
		h := obsdbtest.NewIdleThreads(t, []*thread.Definition{def})
		h.Run()
		h.Send(h.Start("", "s_long", def), "go")
		h.Idle()
	})
	var last time.Time
	for _, s := range b.Spans {
		if s.Start.After(last) && strings.HasPrefix(s.Name, "invoke_agent asker") {
			last = s.Start
		}
	}
	b = cloned(b)
	for i, s := range b.Spans { // the last step comes two hours after the rest
		if !s.Start.Before(last) {
			b.Spans[i].Start, b.Spans[i].End = s.Start.Add(2*time.Hour), s.End.Add(2*time.Hour)
		}
	}
	for i, r := range b.Records {
		if !r.Time.Before(last) {
			b.Records[i].Time = r.Time.Add(2 * time.Hour)
		}
	}
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, read := open(t)
		write(t, db, b)
		before := read()
		if n, err := db.Sweep(context.Background(), last.Add(time.Hour), nil); err != nil || n != 0 {
			t.Errorf("a sweep in the middle of the turn took %d runs, %v", n, err)
		}
		same(t, "in the middle of the turn", read(), before)
		if n, err := db.Sweep(context.Background(), last.Add(3*time.Hour), nil); err != nil || n != 3 {
			t.Errorf("a sweep after the turn took %d runs, %v; want 3", n, err)
		}
		empty(t, "after the turn", read())
	})
}

// TestDeleteRunsOneByOne: the last run of a session takes the rest of the
// session along.
func TestDeleteRunsOneByOne(t *testing.T) {
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		for _, name := range []string{"subagent_child", "session_nested"} {
			db, read := open(t)
			write(t, db, withApp(readCase(t, contractDir+"/"+name)))
			for {
				page, err := db.Runs(context.Background(), obsdb.RunQuery{ParentRunID: "*", Limit: 1})
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Runs) == 0 {
					break
				}
				if err := db.DeleteRun(context.Background(), page.Runs[0].ID); err != nil {
					t.Fatal(err)
				}
			}
			empty(t, name, read())
		}
	})
}

// TestSweepWaitingSubagent: a session whose subagent waits for a person stays
// with it.
func TestSweepWaitingSubagent(t *testing.T) {
	b := captured(t, func(ctx context.Context, p *otel.Pipeline) {
		clerk := obsdbtest.Define(t, "clerk", pipelineAgent(p, "clerk", wefttest.Script(wefttest.ToolCalls(callOrder("issue_refund", "r1"))), asks("issue_refund", core.RequireApproval())))
		boss := obsdbtest.Define(t, "boss", pipelineAgent(p, "boss", wefttest.Script(
			wefttest.ToolCalls(wefttest.Call{Name: "delegate", ID: "d1", Args: `{"prompt":"refund"}`}))), thread.Subagent("delegate", "Ask the clerk.", clerk, thread.ToolPolicy(core.NoApproval())))
		h := obsdbtest.NewIdleThreads(t, []*thread.Definition{boss})
		h.Run()
		h.Send(h.Start("", "s_boss", boss), "go")
		h.Idle()
	})
	eachStore(t, func(t *testing.T, open func(t *testing.T) (obsdb.DB, func() tables)) {
		db, read := open(t)
		write(t, db, b)
		before := read()
		if n, err := db.Sweep(context.Background(), time.Now().Add(time.Hour), nil); err != nil || n != 0 {
			t.Errorf("a sweep took %d runs, %v", n, err)
		}
		same(t, "both", read(), before)
	})
}
