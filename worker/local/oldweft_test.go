package local

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/weftbase/weftbase/client/wire"
)

// buffer is an output a child and the test share.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func refusal(s string) bool {
	return strings.Contains(s, "weft v0.28.1") && strings.Contains(s, "rebuild it")
}

// TestABuildOnAnOldWeftIsRefused: a new build made with weft before 0.29
// is refused with a sentence in every place a person looks, and is not
// started again.
func TestABuildOnAnOldWeftIsRefused(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var child, server buffer
	e := newExec(t, Config{Path: exe, Env: []string{fakeChildEnv + "=old-weft"}, Output: &child,
		Logger: slog.New(slog.NewTextHandler(&server, nil))})
	if _, err := e.Register(context.Background()); err == nil || !refusal(err.Error()) {
		t.Errorf("Register = %v, want the refusal", err)
	}
	// The caller closes the executor now, which kills a child that still
	// runs: its log must be written already.
	if e.Running() || !refusal(child.String()) {
		t.Errorf("the worker's own log = %q", child.String())
	}
	if !refusal(server.String()) {
		t.Errorf("the server's log = %q", server.String())
	}
	time.Sleep(700 * time.Millisecond) // past the first restart's backoff
	if n := strings.Count(child.String(), "refused:"); n != 1 || e.Running() {
		t.Errorf("the refused build was started %d times (running %v), want once", n, e.Running())
	}
}

// TestAStoredOldBuildRejectsItsRuns: a build the registry knows starts
// only when a run needs it. Refused then, it can never serve that run or
// a later one: they are rejected with the sentence, not handed back to
// the queue for ever.
func TestAStoredOldBuildRejectsItsRuns(t *testing.T) {
	_, reg := fakeExec(t, "env", Config{}) // the same bytes: the same digest and agents
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var child buffer
	e := newExec(t, Config{Path: exe, Env: []string{fakeChildEnv + "=old-weft"}, Output: &child, Known: &reg})
	for range 2 {
		ack, err := e.Dispatch(context.Background(), command(reg, "hello"))
		if err != nil || ack.State != wire.AckRejected || !refusal(ack.Error) {
			t.Errorf("dispatch = %+v, %v, want it rejected with the refusal", ack, err)
		}
	}
	f := next(t, e, func(f wire.Frame) bool { return f.Event == wire.EventDisconnected })
	var d wire.Disconnected
	if f.Decode(&d) != nil || !refusal(d.Reason) || d.Lost {
		t.Errorf("disconnected = %+v, want the refusal as its reason and no run lost: none was sent", d)
	}
	time.Sleep(700 * time.Millisecond)
	if n := strings.Count(child.String(), "refused:"); n != 1 || e.Running() {
		t.Errorf("the refused build was started %d times (running %v), want once", n, e.Running())
	}
}
