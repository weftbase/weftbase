package sqlite

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The file holds prompts and answers: other users of the machine cannot
// read it, in a directory they can read too.
func TestANewFileIsItsOwnersAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := Open(filepath.Join(dir, "traces.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	es, err := os.ReadDir(dir)
	if err != nil || len(es) == 0 {
		t.Fatal(es, err)
	}
	for _, e := range es {
		if fi, err := e.Info(); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", e.Name(), fi.Mode(), err)
		}
	}
}
