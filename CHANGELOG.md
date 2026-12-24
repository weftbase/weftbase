# Changelog

Notable changes to Weftbase, newest first. Weftbase is before 1.0: a minor
release may change the API, the wire formats and the data folder, and its
entry says so. It has its own version line, independent of weft's
(`weftbase version` prints both).

## v0.2.0 (RELEASE DATE)

The first release of the Weftbase server, with a new version of its client
module. Both are built on weft v0.29.0.

**Weftbase runs, stores and shows AI agents built with
[weft](https://github.com/weftbase/weft), the Go agent framework.** It is
one binary, `weftbase`, that you host yourself: an API, a durable queue, the
programs of your agents and a web Console. weft is the library you write an
agent with; Weftbase is where it runs.

### Install

```sh
go install github.com/weftbase/weftbase/cmd/weftbase@v0.2.0   # needs Go 1.26
go get github.com/weftbase/weftbase/client@v0.2.0             # in your agent's or app's module
```

Or look at it first, with scripted models and no key:

```sh
git clone --branch v0.2.0 https://github.com/weftbase/weftbase && cd weftbase
go run ./examples/demo
```

The [README](https://github.com/weftbase/weftbase/blob/v0.2.0/README.md)
builds a first agent;
[`docs/`](https://github.com/weftbase/weftbase/tree/v0.2.0/docs) has the
command line, the MCP server and the design.

### What it can do

- **Run agents.** An agent is a Go program of its own. The node starts it,
  sends it runs through a durable queue, and restarts it when it crashes.
  Runs are started, cancelled and steered over the API or from the Console.
  A `session_id` makes a run the next turn of a conversation.
- **Versions and labels.** Every build of an agent is a numbered version,
  and each run records the one it ran on. Moving the label `prod` releases a
  version or goes back. A run that waited goes on with the version that
  asked.
- **Approvals.** Every tool says whether it needs a person
  (`weft.RequireApproval()`, `weft.NoApproval()` or a rule of yours); an
  agent with a tool that does not say does not start. A call that needs one
  waits until somebody approves it, refuses it or gives the result by hand. The decision
  counts for exactly the arguments that person saw, and it is recorded:
  under a key's name, or as the operator's when made in the Console.
- **Show the runs of your own apps.** A weft app reports its runs and
  sessions with one line of Go, any other app over OpenTelemetry (OTLP over
  HTTP).
- **The Console.** Sessions as conversations, with what failed and why; the
  timeline; the agents that worked below an agent; approvals; versions; an
  overview of runs, failures and cost. It is built into the binary, works
  with the keyboard alone and fits a phone.
- **Costs** at the price of the model that answered. A cost that cannot be
  known is shown as unknown, never as 0.
- **The API.** `/v1` is the one door for the Console, the command line and
  your own code; its contract is
  [`api/openapi/v1.yaml`](https://github.com/weftbase/weftbase/blob/v0.2.0/api/openapi/v1.yaml).
  It has search, statistics, live streams and exports.
- **The command line**: `serve`, `dev`, `runs`, `open`, `signin`, `signout`,
  `export`, `doctor`, `vacuum`, and `mcp`, which lets a coding agent read
  your runs
  ([`docs/cli.md`](https://github.com/weftbase/weftbase/blob/v0.2.0/docs/cli.md)).
- **Storage.** SQLite files in one folder, or ClickHouse for the traces.
  Nothing is deleted by itself unless you set `--retain`.

### Known limits

**Access**

- **Your customers are not kept apart: do not give a customer a key.** The
  trace store is not divided by tenant. A key made for one tenant reads every
  tenant's runs, prompts, transcripts, logs, sessions and statistics; a turn
  it sends into another tenant's session is given that conversation. Only
  queued runs, cancel, steer, approvals, deletes, labels and sign-in are kept
  apart. No command and no route makes a tenant's key; a Go program that
  embeds the node can, and should not.
- **There are no user accounts and no roles.** Every person signed in to the
  Console is the same operator, in the records too, and every one of them and
  every secret key may do everything.
- **An app that reports its runs needs a full secret key.** There is no key
  that may only report.
- A node serves one project and one environment, named `test`.

**Approvals**

- **A call that waits in a weft session of your own app is answered only in
  that app.** Weftbase shows it.
- **An approval without an expiry waits for ever**, and expiry is off by
  default. A Go program that embeds the node sets it (`ApprovalExpiry`,
  `AgentApprovalExpiry`); the `weftbase` command has no flag for it.
- One person decides. An agent with a tool that needs several approvers
  (`weft.RequireApprovers`) is refused.
- There are no rules for who is asked, no webhooks, no pages for customers
  and no way to decide many calls at once.

**Runs**

- **`POST /v1/runs` takes no idempotency key.** When a request timed out,
  look at the list of runs before you send it again: it may have started one.
- **A run that was lost is not sent again.** When an agent's program or the
  node dies during a run, the run fails with `worker_lost`, and a tool it
  had called may have taken effect.
- After a power cut the last writes to the run database can be missing.
- Agents run on the node's machine only, one node for a data folder. There
  are no remote workers and no containers.
- Every agent's program gets the node's environment. There are no settings or
  secrets for one build.
- Weftbase does not run weft's durable sessions (`weft/thread`); it shows
  those your apps report.

**Data**

- **The export of a session holds at most its first 200 turns and 64 MiB.** A
  turn that does not fit is left out whole, and the end of the file says what
  is missing; its runs can be exported one by one. A session of some 10,000
  runs can take a minute.
- The run database is SQLite only. There is no Postgres.
- Audited events are written, but there is no page and no API for them alone,
  and they are not chained.
- There are no budgets and no webhooks.

### If you ran Weftbase from its source

There was no release of the server before this one. Do not count on the data
of a development build.

1. With the old node, decide or cancel every run that waits, and export what
   you want to keep (`weftbase export`). A run that waits on an old build
   cannot go on: when you decide it later it fails, and the call does not
   run.
2. Say on every tool whether it needs approval, then build every agent again
   with weft v0.29.0 and `client` v0.2.0. A build made with a weft older than
   v0.29.0 is refused. `weft.New` panics on a tool that does not say; choose
   by what the tool does: reading needs nobody, paying, sending and deleting
   need a person.
3. Start the new node with a new data folder (`--data`), and on ClickHouse an
   empty database. The trace store of an older development build is refused
   when the node starts.
4. Every agent has a new version: move its labels to it.

One word changed in `/v1`: what was a "helper" is a "subagent", so
`helper_call_id` is now `subagent_call_id` and the kinds `helper.call` and
`helper.result` of a session's records are `subagent.call` and
`subagent.result`.

To keep your keys, versions and labels, keep `control.db` in the old data
folder and move only `traces.db`, `traces.db-wal` and `traces.db-shm` out of
it. A `control.db` is refused if agents ran inside the server's own process,
which is no longer possible: then move it away too, with its `-wal` and
`-shm` files.

If your own apps keep weft sessions (`weft/thread`), they change with weft,
not with Weftbase. Let their waiting approvals finish first, stop every old
Worker, start the new ones, and only then sign approvals with the new weft.
weft's `CHANGELOG.md` says which waiting calls cannot go on.

### If you use client/v0.1.0

`client/v0.1.0` is built on weft v0.24.2 and does not work with this server.
Update it together with weft; weft's changes are in its
[`CHANGELOG.md`](https://github.com/weftbase/weft/blob/v0.29.0/CHANGELOG.md).
What `worker.Serve` takes did not change. What did:

- Removed: `wire.PlacementEmbedded`, `wire.BuildEmbedded`,
  `worker.Runner.Dispatch` (use `Admit`) and `worker.Runner.Done`.
- `wire.AckFrame` returns `(Frame, error)`, and `wire.NewFrame` returns
  `ErrFrameTooLarge` for a frame over `MaxFrameBytes`.
- `worker.Serve` returns an error for an agent, or a subagent of it, with a
  tool that needs more than one approver.
- `exporter.Install` panics on a negative number or duration in an option;
  `exporter.Start` returns the error.
