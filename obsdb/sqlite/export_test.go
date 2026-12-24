package sqlite

// The schema version a fresh file reaches: the one place a new migration
// bumps — every test that pins the version reads it.
const (
	WantSchemaVersion = 4
	WantSchemaThrough = "0004 steps begun open waits"
)
