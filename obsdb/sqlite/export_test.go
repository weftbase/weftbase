package sqlite

// The schema version a fresh file reaches: the one place a new migration
// bumps — every test that pins the version reads it.
const (
	WantSchemaVersion = 3
	WantSchemaThrough = "0003 usage by the model that answered"
)
