package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The example's output is pinned: the model is scripted and every
// printed value is deterministic, so every line is known.
func TestRunOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	var buf bytes.Buffer
	if err := run(&buf, dir); err != nil {
		t.Fatal(err)
	}
	want := `== a session's gated call waits for a person
waiting: deploy as call_1
== the process restarts; the waiting approval survived
unsigned refused: true
== the UI signs a decision
answered: Deployed. The change is live.
== a redelivered decision is a no-op; another one comes too late
redelivered: ok
too late: true
== the audit trail
requested: deploy
decision: approve by k1 signed true
closed: approve
`
	if buf.String() != want {
		t.Errorf("output =\n%s\nwant\n%s", buf.String(), want)
	}
	// Nothing on disk holds the approver's secret.
	files, err := os.ReadDir(dir)
	if err != nil || len(files) == 0 {
		t.Fatalf("session files: %v, %v", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, approver.Secret) {
			t.Errorf("%s leaks the approver's secret", f.Name())
		}
	}
}
