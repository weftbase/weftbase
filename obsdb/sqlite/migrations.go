package sqlite

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	msqlite "modernc.org/sqlite"
)

// The migrations are embedded SQL applied in order on Open, tracked in
// obsdb_migrations — the schema's own table, so one SQLite file can also
// hold thread's sessions (each module owns its migrations table). A file
// whose recorded version is ahead of this binary's highest fails Open
// with ErrNewerSchema: never run nothing and say nothing. A file whose
// epoch is an older one fails Open with ErrOlderSchema.

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrations maps version → file name; the list is derived from the
// embedded directory so a new .sql file is picked up by adding it.
var migrations = func() map[int]string {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		panic("sqlite: embedded migrations unreadable: " + err.Error())
	}
	out := map[int]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		v, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			panic("sqlite: migration " + name + " must start with its numeric version")
		}
		out[v] = name
	}
	return out
}()

// schemaEpoch names the history 0001 starts, stored on every
// obsdb_migrations row. 0001 is edited in place and the epoch changed
// when a schema cannot be reached from the one before: this one stores
// weft 0.29's records.
const schemaEpoch = "weft-0.29"

// olderEpochs are the ones before it; "" is a table without the column.
var olderEpochs = []string{"", "rebuild", "weft-0.28"}

func highestMigration() int {
	versions := sortedVersions()
	if len(versions) == 0 {
		return 0
	}
	return versions[len(versions)-1]
}

func sortedVersions() []int {
	versions := make([]int, 0, len(migrations))
	for v := range migrations {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	return versions
}

// ErrNewerSchema is returned by Open when the file's obsdb_migrations
// is ahead of this binary's highest migration: a database written by a
// newer weftbase fails loudly instead of silently ignoring tables it does
// not know.
var ErrNewerSchema = errors.New("sqlite: database schema is newer than this obsdb")

// ErrOlderSchema is returned by Open for a trace database an earlier
// Weftbase wrote: there is no migration from it. The file is not
// touched, and the error says what to do with it.
var ErrOlderSchema = errors.New("this trace database was written by an earlier Weftbase and this one cannot read it")

// olderSchema is ErrOlderSchema for the file at path.
func olderSchema(path string) error {
	return fmt.Errorf("sqlite: %s: %w: move or delete that file, and Weftbase starts a new one (the runs and sessions recorded in it are not carried over)", path, ErrOlderSchema)
}

// ErrNotTraces is returned by Open for a file that is no trace database
// and none can be started in: the file is not touched.
var ErrNotTraces = errors.New("this file is not a Weftbase trace database")

// ownTables are the tables 0001 creates.
var ownTables = func() (names []any) {
	body, err := migrationsFS.ReadFile("migrations/" + migrations[1])
	if err != nil {
		panic("sqlite: embedded migrations unreadable: " + err.Error())
	}
	for _, m := range regexp.MustCompile(`(?m)^CREATE (?:VIRTUAL )?TABLE (\w+)`).FindAllSubmatch(body, -1) {
		names = append(names, string(m[1]))
	}
	return names
}()

// checkFile is checkSchema of the file at path, over a handle that
// cannot write: a file Open refuses does not change by a byte. A file
// that is missing or empty is a new one.
func checkFile(path string) error {
	if fi, err := os.Stat(path); path == ":memory:" || err != nil || fi.Size() == 0 {
		return nil // what is wrong with the path, opening it says
	}
	db, err := sql.Open("sqlite", fileURI(path)+"?mode=ro&_pragma=busy_timeout(30000)")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	err = checkSchema(db, path)
	var serr *msqlite.Error
	if errors.As(err, &serr) && slices.Contains([]int{11, 26}, serr.Code()&0xff) { // SQLITE_CORRUPT, SQLITE_NOTADB
		return fmt.Errorf("sqlite: %s: %w: it cannot be read as one (%w)", path, ErrNotTraces, err)
	}
	return err
}

// checkSchema refuses a schema ahead of this binary, one of an older
// epoch, and tables of this schema's names no migration of it made.
func checkSchema(db *sql.DB, path string) error {
	epoch, versioned, err := readEpoch(db)
	switch {
	case err != nil:
		return err
	case versioned && slices.Contains(olderEpochs, epoch):
		return olderSchema(path)
	case versioned && epoch != schemaEpoch:
		return fmt.Errorf("%w: file is of schema %q, this binary's is %q", ErrNewerSchema, epoch, schemaEpoch)
	case versioned:
		var current int64
		if err := db.QueryRow(`SELECT MAX(version) FROM obsdb_migrations`).Scan(&current); err != nil {
			return err
		}
		if int(current) > highestMigration() {
			return fmt.Errorf("%w: file has migration %d, this binary knows up to %d", ErrNewerSchema, current, highestMigration())
		}
		return nil
	}
	var table string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(ownTables))+`) ORDER BY name LIMIT 1`, ownTables...).Scan(&table)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("sqlite: %s: %w: it already holds a table %q that no trace database made (Weftbase's control database, or another program's file); name another file for the traces", path, ErrNotTraces, table)
}

// migrate applies pending migrations, each in its own transaction, to a
// file checkSchema passes: Open checked it, but another process may have
// written it since.
func migrate(db *sql.DB, path string) error {
	if err := checkSchema(db, path); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS obsdb_migrations (
			version INTEGER PRIMARY KEY, epoch TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		return err
	}
	var current sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(version) FROM obsdb_migrations`).Scan(&current); err != nil {
		return err
	}
	for _, v := range sortedVersions() {
		if current.Valid && int(current.Int64) >= v {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + migrations[v])
		if err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		// Re-read the applied version inside the transaction: another
		// process may have migrated this file between the read above and
		// the write lock this Begin took (two first Opens on a fresh
		// file). The loser skips what the winner applied.
		var applied sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(version) FROM obsdb_migrations`).Scan(&applied); err != nil {
			_ = tx.Rollback()
			return err
		}
		if applied.Valid && int(applied.Int64) >= v {
			_ = tx.Rollback()
			continue
		}
		if _, err := tx.Exec(string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("sqlite: migration %s: %w", migrations[v], err)
		}
		if _, err := tx.Exec(`INSERT INTO obsdb_migrations (version, epoch, applied_at) VALUES (?, ?, ?)`,
			v, schemaEpoch, time.Now().UTC().Format(time.RFC3339)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// readEpoch is the epoch of a file's applied migrations; versioned is
// false for a file with none (a fresh one, or thread's alone).
func readEpoch(db *sql.DB) (epoch string, versioned bool, err error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('obsdb_migrations') WHERE name IN ('version', 'epoch')`).Scan(&n); err != nil || n == 0 {
		return "", false, err
	}
	if n == 1 { // no epoch column
		return "", true, nil
	}
	err = db.QueryRow(`SELECT epoch FROM obsdb_migrations ORDER BY version DESC LIMIT 1`).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return epoch, err == nil, err
}
