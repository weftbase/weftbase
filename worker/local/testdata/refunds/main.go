// Command refunds is the local placement's test build: a weft agent
// over wefttest scripted models, served with client/worker. Built twice
// with a different -X main.build, it is two builds (two digests) of one
// agent definition (one manifest).
//
// The model answers by the transcript, so a fresh process can resume a
// run another one parked:
//   - a prompt "refund <n>" calls refund (it needs approval: the run
//     parks); once the call has its result, it says "refunded on
//     <build>";
//   - "wait" calls wait, which holds until its context ends or 300 ms
//     pass; afterwards the last user message is echoed back (a steer
//     lands there);
//   - "hold" calls hold, which holds until its context ends;
//   - "crash" calls crash, which exits the process.
//
// Its traces and log lines go to the node that supervises it, when that
// node hands it a URL and a key.
//
// The refund tool appends "<build> <order>" to $REFUND_LOG.
//
// With $REFUNDS_WEFT the build registers as one made with that weft
// version, which the server is to refuse: it appends "<build> refused"
// to $REFUND_LOG and exits as Serve does.
package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/weftbase/weft/core"
	"github.com/weftbase/weft/core/wefttest"
	"github.com/weftbase/weft/otel"

	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/client/wire"
	"github.com/weftbase/weftbase/client/worker"
)

var build = "dev"

type orderIn struct {
	Order int `json:"order"`
}

type model struct{}

func (model) Info() core.ModelInfo { return wefttest.Script().Info() }

func (model) Stream(ctx context.Context, req core.ModelRequest) iter.Seq2[core.ModelEvent, error] {
	last := req.Messages[len(req.Messages)-1]
	var lastUser string
	for _, m := range req.Messages {
		if m.Role == core.RoleUser {
			lastUser = m.Text()
		}
	}
	first := req.Messages[0].Text()
	var turn wefttest.Step
	switch {
	case last.Role == core.RoleTool && strings.HasPrefix(first, "refund"):
		turn = wefttest.Say("refunded on " + build)
	case last.Role == core.RoleTool:
		turn = wefttest.Say("last user message: " + lastUser)
	case strings.HasPrefix(first, "refund"):
		var n int
		_, _ = fmt.Sscanf(first, "refund %d", &n)
		turn = wefttest.ToolCalls(wefttest.Call{Name: "refund", Args: fmt.Sprintf(`{"order":%d}`, n)})
	case first == "wait":
		turn = wefttest.ToolCalls(wefttest.Call{Name: "wait"})
	case first == "hold":
		turn = wefttest.ToolCalls(wefttest.Call{Name: "hold"})
	case first == "crash":
		turn = wefttest.ToolCalls(wefttest.Call{Name: "crash"})
	default:
		turn = wefttest.Say("hello from " + build)
	}
	return wefttest.Script(turn).Stream(ctx, req)
}

func logLine(line string) error {
	p := os.Getenv("REFUND_LOG")
	if p == "" {
		return nil
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = fmt.Fprintln(f, line)
	return err
}

// registerAs registers the build as made with weft version v and returns
// the server's refusal.
func registerAs(v string, agent *core.Agent) error {
	r, err := worker.NewRunner(wire.Build{Digest: os.Getenv(worker.EnvBuildDigest), WeftVersion: v}, []worker.AgentSpec{worker.Spec(agent)})
	if err != nil {
		return err
	}
	conn, err := net.Dial("unix", os.Getenv(worker.EnvSocket))
	if err != nil {
		return err
	}
	hello, err := wire.NewFrame(wire.EventRegister, "", wire.Hello{Token: os.Getenv(worker.EnvWorkerToken), Registration: r.Registration(wire.PlacementLocal)})
	if err != nil {
		return err
	}
	if err := wire.WriteFrame(conn, hello); err != nil {
		return err
	}
	f, err := wire.NewFrameReader(conn).Read()
	if err != nil {
		return err
	}
	var w wire.Welcome
	if err := f.Decode(&w); err != nil || w.Error == "" {
		return fmt.Errorf("weft %s was not refused: %+v, %v", v, w, err)
	}
	if err := logLine(build + " refused"); err != nil {
		return err
	}
	return errors.New(w.Error)
}

func main() {
	refund := core.Tool("refund", "Refund an order.", func(_ context.Context, in orderIn) (string, error) {
		if err := logLine(fmt.Sprintf("%s %d", build, in.Order)); err != nil {
			return "", err
		}
		return fmt.Sprintf("refunded %d", in.Order), nil
	}, core.RequireApproval())
	wait := core.Tool("wait", "Wait a little.", func(ctx context.Context, _ struct{}) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
			return "waited", nil
		}
	}, core.NoApproval())
	hold := core.Tool("hold", "Hold until told to stop.", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}, core.NoApproval())
	crash := core.Tool("crash", "Exit the process.", func(context.Context, struct{}) (string, error) {
		os.Exit(3)
		return "", nil
	}, core.NoApproval())
	agent := core.New(model{}, core.Name("refunds"), core.Instructions("Refund orders."), refund, wait, hold, crash)
	// What the link does and why the process ends goes to stderr: the
	// tests show it when one fails.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
	flush := exporter.Install(exporter.NoDiscovery(), otel.Service("refunds"), otel.Slog())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for s := range sigs {
			fmt.Fprintf(os.Stderr, "refunds %s (pid %d, ppid %d): got %v\n", build, os.Getpid(), os.Getppid(), s)
		}
	}()
	if v := os.Getenv("REFUNDS_WEFT"); v != "" {
		log.Fatal(registerAs(v, agent))
	}
	err := worker.Serve(worker.FromEnv(), worker.Agent(agent), worker.Heartbeat(200*time.Millisecond))
	flush()
	fmt.Fprintf(os.Stderr, "refunds %s (pid %d): serve returned %v\n", build, os.Getpid(), err)
	if err != nil {
		log.Fatal(err)
	}
}
