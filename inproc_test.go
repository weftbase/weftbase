package weftbase

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/weftbase/weft/core"

	"github.com/weftbase/weftbase/client/wire"
	buildworker "github.com/weftbase/weftbase/client/worker"
	"github.com/weftbase/weftbase/registry"
	"github.com/weftbase/weftbase/worker"
)

// inproc is these tests' executor: it runs agents in the test's own
// process, on the engine every build runs on (client/worker.Runner), so
// a test need not compile and start a build to look at what the node
// does. It is in a test file, so that nothing else can use it. What only
// a real child shows is in builds_test.go and worker/local.
type inproc struct{ r *buildworker.Runner }

var _ worker.Executor = (*inproc)(nil)

// serveAgents serves agents on app as the build with digest.
func serveAgents(t *testing.T, app *App, digest string, agents ...*core.Agent) []registry.Version {
	t.Helper()
	specs := make([]buildworker.AgentSpec, len(agents))
	for i, a := range agents {
		specs[i] = buildworker.Spec(a)
	}
	r, err := buildworker.NewRunner(wire.Build{Digest: digest, Kind: wire.BuildBinary}, specs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	versions, err := app.attach(&inproc{r: r})
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func (e *inproc) Register(context.Context) (wire.Registration, error) {
	return e.r.Registration(wire.PlacementLocal), nil
}

func (e *inproc) Dispatch(_ context.Context, cmd wire.Command) (wire.Ack, error) {
	ack, run := e.r.Admit(cmd)
	if run != nil {
		run(true)
	}
	return ack, nil
}

func (e *inproc) Cancel(_ context.Context, c wire.Cancel) error {
	e.r.Cancel(c)
	return nil
}

func (e *inproc) Steer(_ context.Context, s wire.Steer) (wire.Ack, error) { return e.r.Steer(s), nil }

func (e *inproc) Events(ctx context.Context) iter.Seq2[wire.Frame, error] {
	return func(yield func(wire.Frame, error) bool) {
		for {
			select {
			case <-ctx.Done():
				return
			case a := <-e.r.Acks():
				if !yield(wire.AckFrame(a)) {
					return
				}
			}
		}
	}
}

func (e *inproc) Drain(ctx context.Context, deadline time.Time) error {
	return e.r.Drain(ctx, deadline)
}
