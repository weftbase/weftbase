package clickhouse

// The schema version a fresh database reaches, and the obsdb_migrations
// rows it holds (one per embedded migration): the one place a new
// migration bumps — every test that pins them reads these.
const (
	WantSchemaVersion = 3
	WantSchemaThrough = "0003 usage by the model that answered"
)

// WantMigrationRows is one obsdb_migrations row per embedded migration.
var WantMigrationRows = len(migrations)
