package clickhouse

// The schema version a fresh database reaches, and the obsdb_migrations
// rows it holds (one per embedded migration): the one place a new
// migration bumps — every test that pins them reads these.
const (
	WantSchemaVersion = 4
	WantSchemaThrough = "0004 steps begun"
)

// WantMigrationRows is one obsdb_migrations row per embedded migration.
var WantMigrationRows = len(migrations)
