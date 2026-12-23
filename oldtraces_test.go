package weftbase

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/obsdb/sqlite"
	"github.com/weftbase/weftbase/tenant"
)

// TestOldTraceStore: a data directory an earlier Weftbase wrote does not
// start: the error names the trace database alone and says what to do,
// and neither file changes. That done, the server starts on a fresh
// trace database with what control.db holds — here an API key.
func TestOldTraceStore(t *testing.T) {
	dir := t.TempDir()
	app, err := New(DataDir(dir), BootstrapKey(bootstrap))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Keys().Import(context.Background(), tenant.Default(), "kept", "wb_sk_test_keptkeptkeptkeptkeptkeptkept2345", events.System); err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	traces, control := filepath.Join(dir, "traces.db"), filepath.Join(dir, "control.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(traces + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	// The trace database commit 63c91f1d wrote.
	gz, err := os.ReadFile("obsdb/sqlite/testdata/traces-63c91f1d.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(traces, old, 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := read(control)

	_, err = New(DataDir(dir), BootstrapKey(bootstrap))
	want := "weftbase: sqlite: " + traces + ": this trace database was written by an earlier Weftbase and this one cannot read it: " +
		"move or delete that file, and Weftbase starts a new one (the runs and sessions recorded in it are not carried over)"
	if !errors.Is(err, sqlite.ErrOlderSchema) || err.Error() != want {
		t.Fatalf("New = %v\nwant  %s", err, want)
	}
	if strings.Contains(err.Error(), "control") {
		t.Errorf("the refusal names the control store: %v", err)
	}
	if !bytes.Equal(read(control), before) || !bytes.Equal(read(traces), old) {
		t.Error("a refused start changed a file")
	}

	if err := os.Rename(traces, traces+".old"); err != nil {
		t.Fatal(err)
	}
	app, err = New(DataDir(dir), BootstrapKey(bootstrap))
	if err != nil {
		t.Fatalf("New once the old trace database is moved: %v", err)
	}
	defer func() { _ = app.Shutdown(context.Background()) }()
	keys, err := app.Keys().List(context.Background(), tenant.Default())
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, k := range keys {
		kept = kept || k.Name == "kept"
	}
	if !kept {
		t.Errorf("keys = %+v, want the control store's kept", keys)
	}
}
