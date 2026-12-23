package weftbase

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"

	"github.com/weftbase/weftbase/sessions"
)

// logBuffer is a log two goroutines may share.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestShutdownAnswersWhileTheRunsEnd: from its first moment a stopping
// node takes no new work, and until its last run ended it answers reads
// and ingest. Then it ends the live streams and answers 503.
func TestShutdownAnswersWhileTheRunsEnd(t *testing.T) {
	app, ts, _ := startApp(t, t.TempDir(), Drain(time.Minute), BuildDigest(digestA))
	release := make(chan struct{})
	hold := core.Tool("hold", "Hold.", func(ctx context.Context, _ struct{}) (string, error) {
		select {
		case <-release:
			return "held", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	if err := app.Agent(core.New(wefttest.Script(wefttest.ToolCalls(wefttest.Call{Name: "hold"}), wefttest.Say("done")), core.Name("slow"), hold)); err != nil {
		t.Fatal(err)
	}
	start := map[string]any{"agent": "slow", "input": map[string]any{"prompt": "go"}}
	_, run := postJSON(t, ts.URL+"/v1/runs", start)
	id := run["id"].(string)
	waitRun(t, app, id, sessions.StatusRunning)

	req, _ := http.NewRequest("GET", ts.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+bootstrap)
	stream, err := http.DefaultClient.Do(req)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("the events stream: %v %v", stream, err)
	}
	defer func() { _ = stream.Body.Close() }()
	streamed := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, stream.Body); close(streamed) }()

	down := make(chan error, 1)
	go func() { down <- app.Shutdown(context.Background()) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if code, _ := getJSON(t, ts.URL+"/readyz"); code == 503 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("/readyz never failed")
		}
	}
	if code, body := postJSON(t, ts.URL+"/v1/runs", start); code != 503 {
		t.Errorf("a new run while stopping = %d %v, want 503", code, body)
	}
	if _, err := app.Local(fixture(t, "A")); err == nil {
		t.Error("a stopping node took a build")
	}
	if code, body := getJSON(t, ts.URL+"/v1/runs/"+id+"/status"); code != 200 || body["status"] != "running" {
		t.Errorf("a read while stopping = %d %v", code, body)
	}
	if code, body := call(t, "POST", ts.URL+"/otlp/v1/traces", bootstrap, "application/json", []byte("{}")); code != 200 {
		t.Errorf("ingest while stopping = %d %s", code, body)
	}

	close(release)
	select {
	case err := <-down:
		if err != nil {
			t.Fatalf("Shutdown = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	select {
	case <-streamed:
	case <-time.After(5 * time.Second):
		t.Error("the live stream outlived the node")
	}
	if code, body := getJSON(t, ts.URL+"/v1/runs"); code != 503 {
		t.Errorf("a read after Shutdown = %d %v, want 503", code, body)
	}
}

// TestShutdownAfterTheServerSaysWhatIsLost: an app that closes its HTTP
// server first is told that its builds' last traces are lost; one that
// keeps the order is not.
func TestShutdownAfterTheServerSaysWhatIsLost(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		var log logBuffer
		app, ts, _ := startApp(t, t.TempDir(), Logger(slog.New(slog.NewTextHandler(&log, nil))))
		app.Serving(ts.URL)
		if _, err := app.Local(fixture(t, "A"), LocalOutput(io.Discard)); err != nil {
			t.Fatal(err)
		}
		if wrong {
			ts.Close()
		}
		if err := app.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if said := strings.Contains(log.String(), "call App.Shutdown before closing the HTTP server"); said != wrong {
			t.Errorf("server closed first %v: said %v: %s", wrong, said, log.String())
		}
	}
}
