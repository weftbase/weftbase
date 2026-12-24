# weftbase

The backend for agents built with
[weft](https://github.com/weftbase/weft). Agents are versioned,
deployable units; their runs are placed on workers through a durable
queue; a call that needs a person waits for one; and every run is
recorded and shown. One binary, `weftbase`, serves the `/v1` API, OTLP
ingest and the Console.

**weft runs agents; weftbase stores, places and governs them.** weftbase
imports weft; weft never imports weftbase.

> **v0.2.0 is the first release.** It is built on weft v0.29.0. Before
> 1.0 a minor release may change the API and the data folder. What it can
> do and its known limits: [`CHANGELOG.md`](CHANGELOG.md). The words (run,
> turn, session, status, cost) and the design:
> [`docs/architecture.md`](docs/architecture.md). The command line:
> [`docs/cli.md`](docs/cli.md).

**Do not give a customer a key.** Weftbase does not keep your customers'
data apart yet, and every secret key and every person signed in to the
Console may see and do everything.

## Quick start: the demo

It needs Go 1.26 and Git:

```sh
git clone https://github.com/weftbase/weftbase && cd weftbase
go run ./examples/demo
```

It starts a node on `http://127.0.0.1:7331` over a throwaway data
directory and compiles the agents of a make-believe kitchenware store
into six programs, which the node runs as child processes. It deploys
two of the agents twice, so two versions of each serve side by side. It
plays a first batch of runs, moves the live label of `support` from
version 1 to version 2 and back, and then starts a new run every few
seconds. It prints an API key and a sign-in link for the Console: open
the link.

Every model in the demo is scripted (weft's `wefttest`): **no model
provider is called and no key is needed.** What you see is real
otherwise: the runs go through the public API, the queue, the workers
and OTLP ingest.

```sh
go run ./examples/demo -every 0          # the first batch only
go run ./examples/demo -speed 0          # no scripted latency
go run ./examples/demo -pending-every 3  # leave every third refund for you to approve
go run ./examples/demo -large            # also two sessions of some 10,000 steps (takes minutes)
```

Press Enter in its terminal for a fresh sign-in link.

## Your first agent

An agent is a Go program of its own. You write it with weft and hand it
to `worker.Serve`; Weftbase starts it, sends it runs, restarts it when it
crashes and keeps every version you deploy. This guide needs Go and no
model key.

**1. Install the command.**

```sh
go install github.com/weftbase/weftbase/cmd/weftbase@v0.2.0   # into $(go env GOPATH)/bin: have it on your PATH
```

**2. Write the agent.**

```sh
mkdir support && cd support
go mod init example.com/support
go get github.com/weftbase/weft@v0.29.0
go get github.com/weftbase/weftbase/client@v0.2.0
```

Put this in `main.go`:

```go
package main

import (
	"context"
	"iter"
	"log"

	"github.com/weftbase/weft"
	"github.com/weftbase/weft/otel"
	"github.com/weftbase/weft/wefttest"
	"github.com/weftbase/weftbase/client/exporter"
	"github.com/weftbase/weftbase/client/worker"
)

type order struct {
	ID string `json:"id" jsonschema:"the order number"`
}

func lookup(ctx context.Context, in order) (string, error) {
	return "order " + in.ID + " left the warehouse this morning", nil
}

// model stands in for a real one, so that you need no key yet: it asks
// for the order, then repeats what the tool said.
type model struct{}

// Info names the model. This one costs nothing; the cost of a model
// without a name is unknown.
func (model) Info() weft.ModelInfo { return wefttest.Script().Info() }

func (model) Stream(ctx context.Context, req weft.ModelRequest) iter.Seq2[weft.ModelEvent, error] {
	turn := wefttest.ToolCalls(wefttest.Call{Name: "lookup_order", Args: `{"id":"1042"}`})
	if last := req.Messages[len(req.Messages)-1]; last.Role == weft.RoleTool {
		turn = wefttest.Say("Good news: it left the warehouse this morning.")
	}
	return wefttest.Script(turn).Stream(ctx, req)
}

func main() {
	flush := exporter.Install(otel.Service("support")) // traces and logs go to the node that runs this program
	support := weft.New(model{}, weft.Name("support"),
		weft.Instructions("You answer questions about orders."),
		weft.Tool("lookup_order", "Look up an order by its number.", lookup, weft.NoApproval())) // a lookup asks nobody
	err := worker.Serve(worker.FromEnv(), worker.Agent(support))
	flush()
	if err != nil {
		log.Fatal(err)
	}
}
```

For a real model, replace `model{}` with one of weft's adapters, for
example `anthropic.Model("claude-sonnet-5")` from
`github.com/weftbase/weft/anthropic`, and set its key in the terminal that
starts the node: your program inherits the node's environment.

**3. Build it and start a node that runs it.**

```sh
go mod tidy
go build -o support .
weftbase dev --build ./support
```

`weftbase dev` keeps its data in `./.weftbase`, prints the version it
registered (`support agv_… (#1)`) and opens the Console in your browser,
or prints a sign-in link.

**4. Send it a message**, from a second terminal in the same directory:

```sh
AUTH="Authorization: Bearer $(cat .weftbase/bootstrap.key)"
API=http://127.0.0.1:7331/v1
curl -H "$AUTH" $API/runs -d '{"agent":"support","input":{"prompt":"Where is order 1042?"}}'
```

**5. See it.** The answer to `curl` has the run's `id`. In the Console the
run is under Runs: open it for its steps, its tool call and what
the model read and wrote. From the terminal:

```sh
weftbase runs              # the newest runs
weftbase open run_…        # the run's page in the Console
```

**6. Deploy a change.** Edit `main.go` (another tool, other instructions),
build it again and restart the node:

```sh
go build -o support .
weftbase dev --build ./support        # after Ctrl-C in its terminal
curl -H "$AUTH" $API/agents/support/versions
curl -H "$AUTH" $API/agents/support/labels/prod -d '{"version":"agv_…","expected":""}'
```

A new binary is a new version. A run that names none goes to the version
the label `prod` is on, and while there is no such label, to the newest.
Moving `prod` is how you release and roll back (`expected` is the version
it is on now, `""` for a label that does not exist yet). The older version
stays: the node starts it again for a run that names it or waits on it.

`weftbase serve --build ./support` is the same node for a server: every
role, no bootstrap key file (it imports the one in
`WEFTBASE_BOOTSTRAP_KEY`, a `wb_sk_test_…` key you choose). [`docs/cli.md`](docs/cli.md) has every flag.

### Calls that wait for a person

A tool with `weft.RequireApproval()` does not run until somebody decides.
The Console shows the call, and so does the API:

```sh
curl -H "$AUTH" "$API/approvals?status=pending"      # id and args_sha256
curl -H "$AUTH" $API/approvals/appr_…/decision -d '{"decision":"approve","args_sha256":"…"}'
```

The first answer counts. When no reply came to yours, send the same one
again: it is no error if it counted already.

### Only the traces

You can start with less: an app that runs its agents itself, or any app
that uses OpenTelemetry, can report to a node and be looked at in the
Console. A weft app needs one line, from the client module:

```go
import "github.com/weftbase/weftbase/client/exporter"

defer exporter.Install()() // WEFTBASE_URL + WEFTBASE_TOKEN, else the `weftbase dev` started in this folder
```

Any other app sets the standard OpenTelemetry variables:

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:7331/otlp
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer%20$(cat .weftbase/bootstrap.key)"
```

`weftbase dev` sets all of these for a command it starts, and starts it
again when you save a `.go` file:

```sh
weftbase dev -- go run ./cmd/app
```

A call that waits in such an app is shown in Weftbase and answered in the
app.

`api/openapi/v1.yaml` is the whole contract.

## The Console

Served by the node at `/`. A sign-in link works once and for 15
minutes; a session lasts 12 hours from its last use. For a fresh link
from a running node:

```sh
weftbase signin                                               # in the folder of a running `weftbase dev`
weftbase signin --url http://127.0.0.1:7331 --token wb_sk_…   # any node, with a secret key
weftbase signout --all                                        # end every Console session and unused link
```

A link minted from a signed-in Console belongs to that session: the
session it is traded for ends when that one signs out, and never
outlives its 30-day cap.

## Modules

| Module | What |
|---|---|
| `github.com/weftbase/weftbase` | the server: kernel, domains, stores, `/v1`, the Console, the CLI |
| `github.com/weftbase/weftbase/client` | what your app imports: `exporter` (send traces), `worker` (serve agents as a build), `rest` (call `/v1`), `wire` (the worker protocol), `discovery`, `ulid` |

An agent build never compiles the server.

## Layout

See [`docs/architecture.md`](docs/architecture.md) for the layers and
the rules; `make layering` enforces them.

```
api/http/v1   the /v1 API: runs, sessions, approvals, agents, stats, streams, OTLP ingest
api/mcp       the MCP tool set behind `weftbase mcp`
console       the Console as built into the binary (console/app is the Bun project)
observe/      ingest (OTLP), cost (pricing), local (an in-process sink)
obsdb/        the trace store: sqlite, clickhouse, the conformance suite
store, tenant the control store contract and the tenant Scope
registry, queue, sessions   agents and versions, the durable queue and timers, the run ledger and approvals
worker/       the worker hub, the router, and worker/local, which runs a build as a child process
cmd/weftbase  the CLI (docs/cli.md)
client/       the client module
examples/     demo (the tour), approvals (signed decisions in a weft session, without Weftbase)
```

## Development

Both modules require weft at its published version (v0.29.0), which the
module proxy serves. The committed `go.work` joins `.` and `./client`
only; to build against a weft checkout beside this repository, add it
locally and do not commit it (`go work use ../weft ../weft/core`). In
the workspace the server uses `./client`; without it (`GOWORK=off`) it
uses the client tag its `go.mod` requires.

```sh
make build vet test    # both modules, race tests
make check             # those plus the layering, client-deps and vocabulary checks
make tenancy           # the cross-tenant tests
make api-check         # the OpenAPI contract against the route table
make mcp-check         # `weftbase mcp` end to end against a real server
make demo              # go run ./examples/demo
make tidy              # both modules; never commit a replace
```

Tests never call a model. Every gate, ClickHouse's and the release's
steps are in [`docs/testing.md`](docs/testing.md); the Console has a
README of its own ([`console/app`](console/app/README.md)).

## License

See [LICENSE](LICENSE).
