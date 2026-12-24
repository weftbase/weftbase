package clickhouse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestMigrationsCarryTheData: a database the first schema's views filled,
// brought to the newest at once, again, or broken off after each statement,
// holds what one started new does. One column does not: the records stored
// before 0003 name no model (weft_records.Model), which is read from
// their spans.
func TestMigrationsCarryTheData(t *testing.T) {
	base := os.Getenv("WEFT_CLICKHOUSE_DSN")
	if base == "" {
		t.Skip("WEFT_CLICKHOUSE_DSN not set")
	}
	ctx := t.Context()
	admin := rawConn(t, base)
	t.Cleanup(func() { _ = admin.Close() })
	create := func() (name, dsn string) {
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		name = "weft_mig_" + hex.EncodeToString(b)
		if err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name) })
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		return name, u.String()
	}
	open := func(dsn string) *DB {
		db, err := Open(dsn, KeepDeltas(), TTL(100*365*24*time.Hour, 100*365*24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return db.(*DB)
	}

	fresh, dsn := create()
	db := open(dsn)
	defer func() { _ = db.Close() }()
	for _, b := range obsdbtest.Stored(t, "../testdata/contract") {
		if err := db.Write(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	want := tables(t, admin, fresh)

	// first is a database of the first schema with the same records.
	first := func() (string, string) {
		name, dsn := create()
		conn := rawConn(t, dsn)
		defer func() { _ = conn.Close() }()
		run := func(q string) {
			t.Helper()
			if err := conn.Exec(ctx, q); err != nil {
				t.Fatalf("%.200s: %v", q, err)
			}
		}
		for _, stmt := range statements(t, 1) {
			run(stmt)
		}
		run(`CREATE TABLE obsdb_migrations (version UInt32, name String, epoch String, applied_at DateTime DEFAULT now()) ENGINE = MergeTree ORDER BY version`)
		run(`INSERT INTO obsdb_migrations (version, name, epoch) VALUES (1, '` + migrations[1] + `', '` + schemaEpoch + `')`)
		run(`ALTER TABLE otel_traces REMOVE TTL`)
		run(`ALTER TABLE otel_logs REMOVE TTL`)
		run(`ALTER TABLE weft_records REMOVE TTL`)
		run(`ALTER TABLE weft_deltas REMOVE TTL`)
		run(`ALTER TABLE weft_runs REMOVE TTL`)
		run(`ALTER TABLE weft_session_events REMOVE TTL`)
		// What the writer inserts itself; the views make the rest.
		for table, where := range map[string]string{"otel_traces": "1", "otel_logs": "1", "weft_deltas": "1", "weft_runs": "Derived = 1"} {
			cols := strings.Join(columns(t, admin, name, table), ", ")
			run(fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s.%s WHERE %s`, table, cols, cols, fresh, table, where))
		}
		return name, dsn
	}

	name, dsn := first()
	if got := tables(t, admin, name); slices.Equal(got["weft_runs"], want["weft_runs"]) {
		t.Fatal("the records give the migrations nothing to change")
	}
	for _, again := range []string{"migrated at once", "opened again"} {
		_ = open(dsn).Close()
		same(t, again, tables(t, admin, name), want)
	}

	// The process dies after each statement, and starts over.
	name, dsn = first()
	conn := rawConn(t, dsn)
	defer func() { _ = conn.Close() }()
	for v := 2; v <= highestMigration(); v++ {
		stmts := statements(t, v)
		for n := range stmts {
			for _, stmt := range stmts[:n+1] {
				if err := conn.Exec(ctx, stmt); err != nil {
					t.Fatalf("%s, statement %d again: %v", migrations[v], n, err)
				}
			}
		}
	}
	_ = open(dsn).Close()
	same(t, "broken off after each statement", tables(t, admin, name), want)
}

func statements(t *testing.T, v int) []string {
	t.Helper()
	b, err := migrationsFS.ReadFile("migrations/" + migrations[v])
	if err != nil {
		t.Fatal(err)
	}
	return splitStatements(string(b))
}

// columns are the table's, but for when a row was inserted.
func columns(t *testing.T, conn ch.Conn, name, table string) []string {
	return strs(t, conn, `SELECT name FROM system.columns WHERE database = '`+name+`' AND table = '`+table+`' AND name != 'InsertTime' AND default_kind NOT IN ('MATERIALIZED', 'ALIAS') ORDER BY position`)
}

// tables is every row of the database by table, as FINAL leaves it, and
// its columns, indexes and views.
func tables(t *testing.T, conn ch.Conn, name string) map[string][]string {
	t.Helper()
	out := map[string][]string{"schema": strs(t, conn, `SELECT replaceAll(create_table_query, '`+name+`.', '') FROM system.tables WHERE database = '`+name+`' AND name NOT IN ('obsdb_migrations') AND engine LIKE '%View' ORDER BY name`),
		"columns": strs(t, conn, `SELECT concat(table, ' ', name, ' ', type) FROM system.columns WHERE database = '`+name+`' ORDER BY 1`)}
	for table, final := range map[string]string{"otel_traces": "", "otel_logs": "", "weft_records": "FINAL", "weft_deltas": "FINAL", "weft_runs": "FINAL", "weft_session_events": "FINAL"} {
		cols := slices.DeleteFunc(columns(t, conn, name, table), func(c string) bool { return table == "weft_records" && c == "Model" })
		for i, c := range cols {
			switch c {
			case "Problems":
				c = "arraySort(Problems)"
			}
			cols[i] = "'" + cols[i] + "=', ifNull(toString(" + c + "), 'NULL')"
		}
		out[table] = strs(t, conn, fmt.Sprintf(`SELECT concat(%s) AS r FROM %s.%s %s ORDER BY r`, strings.Join(cols, ", ' ', "), name, table, final))
	}
	return out
}

func same(t *testing.T, name string, got, want map[string][]string) {
	t.Helper()
	at := func(rows []string, i int) string {
		if i < len(rows) {
			return rows[i]
		}
		return "(none)"
	}
	for table, rows := range want {
		if len(rows) == 0 {
			t.Errorf("%s has no row: nothing is compared", table)
		}
		for i := range max(len(rows), len(got[table])) {
			if at(got[table], i) != at(rows, i) {
				t.Errorf("%s: %s has %d rows, a new database %d; row %d is\n%s\nwant\n%s", name, table, len(got[table]), len(rows), i, at(got[table], i), at(rows, i))
				break
			}
		}
	}
}

func strs(t *testing.T, conn ch.Conn, q string) (out []string) {
	t.Helper()
	rs, err := conn.Query(t.Context(), q)
	if err != nil {
		t.Fatalf("%.300s: %v", q, err)
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatalf("%.300s: %v", q, err)
		}
		out = append(out, s)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
