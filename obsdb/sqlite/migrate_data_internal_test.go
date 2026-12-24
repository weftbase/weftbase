package sqlite

import (
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/obsdb/obsdbtest"
)

// TestMigrationsCarryTheData: a file the first schema's writer wrote,
// brought to the newest at once, again, or broken off in each migration,
// holds what one started new does.
func TestMigrationsCarryTheData(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "fresh.db")
	db, err := Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range obsdbtest.Stored(t, "../testdata/contract") {
		if err := db.Write(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "first.db")
	asFirstSchema(t, first, fresh)
	want := tables(t, fresh)

	open := func(path string) {
		t.Helper()
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	once := copyFile(t, first, "once.db")
	open(once)
	same(t, "migrated at once", tables(t, once), want)
	open(once)
	same(t, "opened again", tables(t, once), want)

	broken := copyFile(t, first, "broken.db")
	all := maps.Clone(migrations)
	defer func() { migrations = all }()
	for v := 2; v <= len(all); v++ {
		// The process dies before the migration's commit.
		raw := openFile(t, broken)
		tx, err := raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, tx, migration(t, all[v]))
		_ = tx.Rollback()
		_ = raw.Close()
		// And, the next time, after it.
		migrations = maps.Clone(all)
		maps.DeleteFunc(migrations, func(n int, _ string) bool { return n > v })
		open(broken)
	}
	same(t, "broken off in each migration", tables(t, broken), want)
}

// asFirstSchema makes the file at path what the writer of migration 0001
// made of the records in fresh.
func asFirstSchema(t *testing.T, path, fresh string) {
	t.Helper()
	db := openFile(t, path)
	defer func() { _ = db.Close() }()
	mustExec(t, db, migration(t, migrations[1]))
	mustExec(t, db, `CREATE TABLE obsdb_migrations (version INTEGER PRIMARY KEY, epoch TEXT NOT NULL, applied_at TEXT NOT NULL)`)
	mustExec(t, db, `INSERT INTO obsdb_migrations VALUES (1, '`+schemaEpoch+`', '')`)
	mustExec(t, db, `ATTACH '`+fresh+`' AS fresh`)
	for _, table := range ownTables {
		cols := strings.Join(strs(t, db, fmt.Sprintf(`SELECT name FROM pragma_table_info('%s')`, table)), ", ")
		if table == "runs_fts" {
			cols = "rowid, " + cols
		}
		mustExec(t, db, fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM fresh.%s`, table, cols, cols, table))
	}
	// It took a run's steps from its end alone, a call's model from what
	// was asked for, and a call that was cut off for no problem.
	mustExec(t, db, `UPDATE runs SET problems = (SELECT json_group_array(value) FROM (SELECT value FROM json_each(runs.problems)
		WHERE value NOT IN (SELECT 'tool_failed:' || span_id FROM spans WHERE json_extract(attrs, '$."error.type"') IN ('context.Canceled', 'context.DeadlineExceeded')) ORDER BY 1))
		WHERE problems LIKE '%tool_failed:%'`)
	mustExec(t, db, `UPDATE runs SET steps = max(
		coalesce((SELECT max(CAST(json_extract(attrs, '$."weft.run.steps"') AS INTEGER)) FROM spans WHERE spans.run_id = runs.run_id), 0),
		coalesce((SELECT max(CAST(json_extract(body, '$.steps') AS INTEGER)) FROM records WHERE records.run_id = runs.run_id AND event_type = 'run_finish'), 0)) WHERE derived = 0`)
	mustExec(t, db, `UPDATE span_stats SET (provider, model) = (SELECT coalesce(json_extract(attrs, '$."gen_ai.provider.name"'), ''), coalesce(json_extract(attrs, '$."gen_ai.request.model"'), '')
		FROM spans WHERE spans.trace_id = span_stats.trace_id AND spans.span_id = span_stats.span_id) WHERE op = 'chat'`)
	if n := strs(t, db, `SELECT count(*) FROM runs JOIN fresh.runs AS f USING (run_id) WHERE runs.steps <> f.steps UNION ALL
		SELECT count(*) FROM span_stats AS s JOIN fresh.span_stats AS f USING (trace_id, span_id) WHERE s.model <> f.model UNION ALL
		SELECT count(*) FROM runs JOIN fresh.runs AS f USING (run_id) WHERE runs.problems <> f.problems`); slices.Contains(n, "0") {
		t.Fatalf("the records give the migrations nothing to change: %v", n)
	}
}

// tables is every row of the file, by table, and its schema.
func tables(t *testing.T, path string) map[string][]string {
	t.Helper()
	db := openFile(t, path)
	defer func() { _ = db.Close() }()
	out := map[string][]string{"schema": strs(t, db, `SELECT name || ' ' || sql FROM sqlite_master WHERE sql <> '' AND name <> 'obsdb_migrations' ORDER BY 1`)}
	for _, table := range ownTables {
		cols := strs(t, db, fmt.Sprintf(`SELECT name || '=' || char(39) || ' || quote(' || name || ')' FROM pragma_table_info('%s')`, table))
		out[table.(string)] = strs(t, db, fmt.Sprintf(`SELECT '%s FROM %s ORDER BY 1`, strings.Join(cols, ` || ' `), table))
	}
	return out
}

func same(t *testing.T, name string, got, want map[string][]string) {
	t.Helper()
	for table, rows := range want {
		if len(rows) == 0 && table != "manifests" {
			t.Errorf("%s has no row: nothing is compared", table)
		}
		if slices.Equal(got[table], rows) {
			continue
		}
		for i := range max(len(rows), len(got[table])) {
			if i >= len(rows) || i >= len(got[table]) || got[table][i] != rows[i] {
				t.Errorf("%s: %s has %d rows, a new file %d; row %d is\n%s\nwant\n%s", name, table, len(got[table]), len(rows), i, at(got[table], i), at(rows, i))
				break
			}
		}
	}
}

func at(rows []string, i int) string {
	if i < len(rows) {
		return rows[i]
	}
	return "(none)"
}

func openFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func copyFile(t *testing.T, path, name string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(filepath.Dir(path), name)
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return to
}

func migration(t *testing.T, name string) string {
	t.Helper()
	b, err := migrationsFS.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustExec(t *testing.T, db interface {
	Exec(string, ...any) (sql.Result, error)
}, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%.200s: %v", q, err)
	}
}

func strs(t *testing.T, db *sql.DB, q string) (out []string) {
	t.Helper()
	rs, err := db.Query(q)
	if err != nil {
		t.Fatalf("%.300s: %v", q, err)
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
