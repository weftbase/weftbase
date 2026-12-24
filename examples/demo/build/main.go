// Command build is the demo's agent build: agents of package shop served
// with client/worker, the way any agent build is. The demo compiles it
// once per release it deploys and hands each binary to the node, which
// runs it as a child process. Each binary has its own bytes, so each is a
// build of its own, and its agents get a new AgentVersion.
//
// A build imports weft and the client module only, never the server.
package main

import (
	"context"
	"log"
	"os"
	"strconv"

	"github.com/weftbase/weft/otel"

	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/client/worker"
	"github.com/weftbase/weftbase/examples/demo/shop"
)

// Set at link time: go build -ldflags "-X main.agents=support -X main.release=2".
var (
	agents  = "support" // support, refunds, extras or labels
	release = "1"
)

func main() {
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}

func serve() error {
	rel, _ := strconv.Atoi(release)
	f, _ := strconv.ParseFloat(os.Getenv("DEMO_SPEED"), 64)
	speed := shop.Speed(f)

	// The build's traces and logs go to the node that runs it: the node
	// sets WEFTBASE_URL and WEFTBASE_TOKEN, and Install reads them.
	defer exporter.Install(otel.Service(agents+"-build"), otel.Slog())()

	opts := []worker.Option{worker.FromEnv()}
	switch agents {
	case "refunds":
		opts = append(opts, worker.Agent(shop.Refunds(rel, speed)))
	case "extras": // one build may serve several agents
		ctx, stop := context.WithCancel(context.Background()) // the MCP server concierge talks to
		defer stop()
		concierge, err := shop.Concierge(ctx, speed)
		if err != nil {
			return err
		}
		opts = append(opts,
			worker.Agent(concierge),
			worker.Agent(shop.Reports(speed), worker.Concurrency(1)),
			worker.Agent(shop.Payouts(speed)),
			worker.Agent(shop.Warehouse(speed)),
			worker.Agent(shop.Stocktake(9_999)))
	case "labels": // alone, since its process does not outlive its run
		opts = append(opts, worker.Agent(shop.Labels(speed, os.Getenv("DEMO_CRASH"))))
	default:
		opts = append(opts, worker.Agent(shop.Support(rel, speed)))
	}
	return worker.Serve(opts...)
}
