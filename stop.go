package weftbase

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/weftbase/weftbase/internal/httpx"
)

// Stopping a node (R12: bounded). The order is the point: a local build
// sends its last traces to this node over HTTP as it exits, so the
// builds end first, while the handler still takes them, and the stores
// close last. Shutdown is that whole order; the app closes its
// http.Server after it, never before.

// requestGrace is how long Shutdown waits for the requests being served
// once their contexts are cancelled.
const requestGrace = 2 * time.Second

// StopRuns ends the node's work and leaves it answering: from its first
// moment new work is refused (a write over the API is 503
// shutting_down, no queued run starts, /readyz fails) while reads and
// ingest go on. Run stops; the running runs get Drain's time to finish
// and are then cancelled (cause shutdown); each local build sends its
// last traces and exits, or is killed 5 s past that time (sooner when
// ctx ends), which the log says.
//
// Shutdown does this itself. Call StopRuns first only when this process
// has traces of its own to send to this node (App.Agent's runs under
// client/exporter): stop the runs, flush the exporter, then Shutdown.
func (a *App) StopRuns(ctx context.Context) error {
	a.stopOnce.Do(func() { a.stopErr = a.stopRuns(ctx) })
	return a.stopErr
}

func (a *App) stopRuns(ctx context.Context) error {
	a.mu.Lock()
	a.stopping = true
	cancel, done := a.cancel, a.done
	a.mu.Unlock()
	defer a.revokeBuildKeys()
	defer a.closeLocals()
	if cancel != nil {
		cancel()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	a.warnUnserved(ctx)
	return a.hub.Close(ctx, time.Now().Add(a.cfg.drainTimeout()))
}

// warnUnserved says that the running builds' last traces have nowhere to
// go: the app closed its HTTP server before it stopped the node.
func (a *App) warnUnserved(ctx context.Context) {
	a.mu.Lock()
	url, running := a.url, false
	for _, b := range a.locals {
		running = running || b.ex.Running()
	}
	a.mu.Unlock()
	if url == "" || !running || !a.roles.has(RoleIngest) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/healthz", nil)
	if err != nil {
		return
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.log.Warn("weftbase: the node no longer answers at its URL, so its builds' last traces are lost; call App.Shutdown before closing the HTTP server", "url", url, "err", err)
		return
	}
	_ = resp.Body.Close()
}

// Shutdown stops the node: StopRuns, then the requests being served are
// ended (a live stream too), the stores the node opened close and the
// data-dir locks are released. Call it while the app's http.Server still
// serves Handler, and close that server after: a server closed first
// loses the last traces of the local builds. Handler answers 503 from
// then on. Unhurried by ctx it takes at most Drain's time plus some ten
// seconds. A later call returns the first one's result.
func (a *App) Shutdown(ctx context.Context) error {
	a.shutdownOnce.Do(func() { a.shutdownErr = a.shutdown(ctx) })
	return a.shutdownErr
}

func (a *App) shutdown(ctx context.Context) error {
	err := a.StopRuns(ctx)
	a.mu.Lock()
	a.closed = true
	done := a.done
	a.mu.Unlock()
	a.endRequests()
	served := make(chan struct{})
	go func() { a.requests.Wait(); close(served) }()
	select {
	case <-served:
	case <-time.After(requestGrace):
		a.log.Warn("weftbase: requests still being served as the stores close")
	}
	if done != nil {
		select {
		case <-done:
		default:
			return err // Run outlived ctx and still uses the stores
		}
	}
	return errors.Join(err, a.closeStores())
}

// serve is Handler: the router, for as long as the node is up. A
// stopping node takes no write but ingest's, a closed one nothing.
func (a *App) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	refuse := a.closed || a.stopping && !readOrIngest(r)
	if !refuse {
		a.requests.Add(1)
	}
	a.mu.Unlock()
	if refuse {
		httpx.WriteError(w, r, http.StatusServiceUnavailable, "shutting_down", "the server is shutting down")
		return
	}
	defer a.requests.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(a.serving, cancel)()
	a.router.ServeHTTP(w, r.WithContext(ctx))
}

func readOrIngest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/otlp/")
}
