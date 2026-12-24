package clickhouse

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	ch "github.com/ClickHouse/clickhouse-go/v2"
)

// The migrations are embedded SQL applied in order on Open, tracked in
// obsdb_migrations — the same table name and numbering rule as the
// SQLite backend, so one ClickHouse database's schema is
// versioned exactly like one SQLite file's. A database whose recorded
// version is ahead of this binary's highest fails Open with
// ErrNewerSchema: never run nothing and say nothing. A database whose
// epoch is an older one fails Open with ErrOlderSchema.

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrations maps version → file name; derived from the embedded
// directory so a new .sql file is picked up by adding it.
var migrations = func() map[int]string {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		panic("clickhouse: embedded migrations unreadable: " + err.Error())
	}
	out := map[int]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			panic("clickhouse: migration " + name + " must start with its numeric version")
		}
		out[v] = name
	}
	return out
}()

func sortedVersions() []int {
	versions := make([]int, 0, len(migrations))
	for v := range migrations {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	return versions
}

func highestMigration() int {
	v := sortedVersions()
	if len(v) == 0 {
		return 0
	}
	return v[len(v)-1]
}

// schemaEpoch names the history 0001 starts, stored on every
// obsdb_migrations row (obsdb/sqlite's rule and value).
const schemaEpoch = "weft-0.29"

// olderEpochs are the ones before it; "" is a table without the column.
var olderEpochs = []string{"", "rebuild", "weft-0.28"}

// ErrNewerSchema is returned by Open when the database's
// obsdb_migrations is ahead of this binary's highest migration: a
// database written by a newer weftbase fails loudly instead of silently
// ignoring tables it does not know.
var ErrNewerSchema = errors.New("clickhouse: database schema is newer than this obsdb")

// ErrOlderSchema is returned by Open for a trace database an earlier
// Weftbase wrote: there is no migration from it. The database is not
// touched, and the error says what to do with it.
var ErrOlderSchema = errors.New("this trace database was written by an earlier Weftbase and this one cannot read it")

// olderSchema is ErrOlderSchema for the named database.
func olderSchema(name string) error {
	return fmt.Errorf("clickhouse: %s: %w: drop that database, or name another in the DSN, and Weftbase starts a new one (the runs and sessions recorded in it are not carried over)", name, ErrOlderSchema)
}

// migrate creates obsdb_migrations when missing, refuses a schema ahead
// of this binary or of an older epoch, and applies pending
// migrations in order. Every statement changes nothing the second time
// (CREATE ... IF NOT EXISTS, a view's whole query, a row its table merges
// with itself), so two racing Opens, and one that starts a migration over,
// converge without the re-read dance the SQLite runner needs.
func migrate(ctx context.Context, conn ch.Conn) error {
	name, epoch, versioned, err := readEpoch(ctx, conn)
	switch {
	case err != nil:
		return err
	case versioned && slices.Contains(olderEpochs, epoch):
		return olderSchema(name)
	case versioned && epoch != schemaEpoch:
		return fmt.Errorf("%w: database %s is of schema %q, this binary's is %q", ErrNewerSchema, name, epoch, schemaEpoch)
	}
	if err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS obsdb_migrations (
		version UInt32,
		name String,
		epoch String,
		applied_at DateTime DEFAULT now()
	) ENGINE = MergeTree ORDER BY version`); err != nil {
		return err
	}
	var current *uint32
	if err := conn.QueryRow(ctx, `SELECT max(version) FROM obsdb_migrations`).Scan(&current); err != nil {
		return err
	}
	if current != nil && int(*current) > highestMigration() {
		return fmt.Errorf("%w: database has migration %d, this binary knows up to %d",
			ErrNewerSchema, *current, highestMigration())
	}
	for _, v := range sortedVersions() {
		if current != nil && int(*current) >= v {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + migrations[v])
		if err != nil {
			return err
		}
		for _, stmt := range splitStatements(string(body)) {
			if err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("clickhouse: migration %s: %w", migrations[v], err)
			}
		}
		if err := conn.Exec(ctx, `INSERT INTO obsdb_migrations (version, name, epoch) VALUES (?, ?, ?)`,
			uint32(v), migrations[v], schemaEpoch); err != nil {
			return err
		}
	}
	return nil
}

// readEpoch is the connection's database and the epoch of its applied
// migrations; versioned is false for a database with none.
func readEpoch(ctx context.Context, conn ch.Conn) (name, epoch string, versioned bool, err error) {
	var tables, epochs uint64
	if err := conn.QueryRow(ctx, `SELECT currentDatabase(), countIf(name = 'version'), countIf(name = 'epoch') FROM system.columns
		WHERE database = currentDatabase() AND table = 'obsdb_migrations'`).Scan(&name, &tables, &epochs); err != nil || tables == 0 {
		return name, "", false, err
	}
	if epochs == 0 {
		return name, "", true, nil
	}
	var rows uint64
	err = conn.QueryRow(ctx, `SELECT argMax(epoch, version), count() FROM obsdb_migrations`).Scan(&epoch, &rows)
	return name, epoch, rows > 0, err
}

// splitStatements splits a migration body into single statements: the
// runner sends one query per Exec. Only whole-line `--` comments are
// stripped (the migration files carry no inline comment markers), then
// semicolons separate statements; the OTLP shapes contain no string
// literals with semicolons.
func splitStatements(body string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		for {
			idx := strings.Index(line, ";")
			if idx < 0 {
				cur.WriteString(line)
				cur.WriteString("\n")
				break
			}
			cur.WriteString(line[:idx])
			if stmt := strings.TrimSpace(cur.String()); stmt != "" {
				out = append(out, stmt)
			}
			cur.Reset()
			line = line[idx+1:]
		}
	}
	if stmt := strings.TrimSpace(cur.String()); stmt != "" {
		out = append(out, stmt)
	}
	return out
}
