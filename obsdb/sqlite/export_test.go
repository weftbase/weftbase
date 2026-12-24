package sqlite

// The schema version a fresh file reaches: the one place a new migration
// bumps — every test that pins the version reads it.
const (
	WantSchemaVersion = 2
	WantSchemaThrough = "0002 the indexes a step is read by, and where the ended steps end"
)
