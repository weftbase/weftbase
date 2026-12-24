# Architecture

Weftbase is the agent-native backend for agents built with weft. Agents
are versioned, deployable units: an agent is always a program of its
own, never code inside the server. Runs reach those programs through a
durable queue.

This page has the words Weftbase uses, its rules and how it is built.
What it does not do, and its limits, are in
[`CHANGELOG.md`](../CHANGELOG.md).

## The words

| Word | What it is |
|---|---|
| **run** | One run of an agent program, from its input to its end. Its id is at most 1024 bytes. |
| **step** | One model call and the tool calls it asked for. |
| **call** | One tool call. In the statistics a call is one model call; `by=tool` counts tool calls. |
| **turn** | One message to a session and all that was done to answer it. A weft session (`weft/thread`) makes one run per step, so its turn is several runs. A turn of a session that Weftbase holds is one run and the runs that resumed it. A turn is addressed by its `key`: its number can repeat or be missing. |
| **session** | The turns of one conversation. Its **namespace and its id together** name it, each at most 128 bytes: the same id in two namespaces is two sessions. A session that Weftbase holds is in no namespace. A route that reads or deletes one session takes `?namespace=`; without it, it means the session outside any namespace. A list without it has every namespace. |

**Waiting for a person.** A run that Weftbase placed *parks*: it ends with
its state saved, and once its calls are decided a new run resumes it. The
two are one logical run (a chain). In a weft session no run waits, the
*turn* does: the step's run has ended and reads `succeeded`, and after the
decision the turn's next step is another run.

### Status

| Word | Of | Meaning |
|---|---|---|
| `queued` | runs, turns | no worker has it yet |
| `running` | runs, turns | |
| `waiting` | runs, turns | a call waits for a decision |
| `succeeded`, `failed`, `cancelled` | runs, turns | how it ended |
| `interrupted` | runs, turns | it went silent: nothing was heard for 30 s |
| `ended` | turns | a later message interrupted it, took it back or began |
| `dropped` | turns | its message was taken back before it began: no run |
| `unknown` | turns | its last step asked for calls and nothing came after |

A session's status is its newest turn's. A turn that a limit or a stop
condition ended reads `unknown`, because the status is read from the
runs, not from weft's `turn.end` record; it reads `running` for the first 30 s.

A step is `ok`, `error`, `waiting`, `running` or `unknown` (the records
stop inside it); a call has these and `denied`. One document keeps
weft's word `parked` for `waiting`: the ledger's own, which
`POST /v1/runs`, `GET /v1/runs/{id}/status` and
`POST /v1/runs/{id}/cancel` answer.

### Cost

A cost is computed when it is read, from the recorded tokens and the
price table. A session's or a turn's `cost_usd` holds the model calls of
its runs and of their `weft.Subagent` runs, each once and at the price of
the model that answered it. So a run whose steps a fallback answered costs
what its steps cost. When no record says who answered, the call has the
price of the model that was asked; tokens that no step's record accounts
for have that of the run's model. A run made of other programs' spans has
one total, so all of it has the price of its first model. Three things stand
apart, each in fields of its own and in no other figure:

- `delegated_*`: the subagent sessions it started (their own rows hold the
  same calls);
- `summarizer_*`: the summaries a model wrote to shorten the session;
- `generated_*`: a `Generate` inside a tool handler.

A cost that cannot be known is `null`, never 0. `cost_reason` says why
(usually a model without a price), and `cost_partial` has the part that is
known. A run reports its usage when it ends. Until then, and when its end
never arrived, its row has what the steps that ended used, with
`usage_partial: true`; in the figures of a turn or a session its cost is
unknown, and that part is in `cost_partial`. A cost is
also unknown when the run reports more tokens than its own calls and its
stored `weft.Subagent` runs come to: then such a run is lost or was
deleted, and nothing says which model it used. Statistics follow the same
rule, but count the model calls whose spans are stored: a step known only
by its event makes its run's usage unknown there. One loss leaves no sign: a `weft.Subagent` run of a session's step,
because the step's usage never held its tokens. A logical run's `chain`
has the whole bill of its runs, their `weft.Subagent` runs included.

### Time

`duration_ms` of a turn is its own time, `waited_ms` the time a person had
it; a wait that is still open is in neither. A run's `duration_ms` and its
chain's are first start to last end, and `chain.waiting_ms` is the part of
it spent waiting.

### Statistics

`GET /v1/stats` counts runs, turns and calls, and says which. It
reads the window's sessions for at most 5 seconds. `turns_capped` means
that the time ended: turns, summaries and denied approvals are then of the newest sessions of
the window only. `capped` (`outcomes_capped` by agent) means the same for
runs: only the newest, at most 200,000, were read. A run counts once, as
`GET /v1/runs` lists it for the same window and filters: with a trace or
without, a chain as one run, under the ledger's status and kind of error.
Its duration there is the time it worked: that of the chain's runs
together, also of one that began before the window, without the waits.
A tool call that timed out, was cut off or lost its answer may have done
its work: `by=tool` has it in `unknown_calls`, and in no failure rate.
At most two of these reads run at once; another waits, within the ten
seconds a read has.

### What the reads do not tell

- A weft session's approvals are read here and answered in the app that
  runs the session: `answer.here` is false. Weftbase opens no weft session
  store. `GET /v1/approvals?include=app` lists the open ones of every
  session, to a project credential only: the trace store does not know
  tenants. A run of an app that waits outside a session is not among them.
- `GET /v1/runs?status=waiting` does not list the run of a waiting session
  step (it ended). Ask `GET /v1/sessions?status=waiting`.
- The search by tool finds a call that never ran (denied or waiting) by
  the content of the transcript: with content off it does not. What was
  decided about a call is not in the search at all.
- A call that starts a subagent session has no tool name.
- Sessions started with `Session.Delegate` are shown on no turn of the
  session that started them. In its family their call is null.
- What a remote caller started is a family of its own: weft does not say
  which call it came from.
- A tool that needs more than one approver (`weft.RequireApprovers`) is
  refused on Weftbase: an approval here is one decision.
- A tenant's key reads every tenant's traces: [CHANGELOG.md](../CHANGELOG.md),
  "Known limits".

A query parameter that `/v1` does not declare is a 400 that names it.

## Two modules

| Module | Path | Imports |
|---|---|---|
| `github.com/weftbase/weftbase` | repository root | weft, the client module, drivers |
| `github.com/weftbase/weftbase/client` | `client/` | weft, the standard library and OpenTelemetry only |

The server imports `client/wire`, `client/ulid` and friends for the
wire types. The client never imports the server, so an agent build
never compiles the server. The committed `go.work` joins both modules;
weft comes from the module proxy at the version the `go.mod` files
require.

## Layers

A package may import its own layer's allowed peers and anything below.
`make layering` (scripts/layering, table in `scripts/layering/layers.txt`)
enforces it in CI.

| Layer | Packages |
|---|---|
| L0 | weft, `client/...`, the standard library, third-party drivers |
| L1 | `store` (Tx, errors, migration runner), `tenant` (the `Scope` type), `events` (outbox, relay, hub), `obsdb` and its backends, `internal/...` |
| L2 | domains: `registry`, `queue`, `sessions`, `approvals`, `audit`, `budgets`, `webhooks`, `observe/...`, `worker/...`; and `authz` |
| L3 | `store/sqlite`, `store/postgres` (implement the domain repositories), `store/storetest` (their conformance suite) |
| L4 | `api/http`, `api/mcp`, `console` (`console` imports only the standard library) |
| L5 | `weftbase` (the kernel), `cmd/weftbase` |

Domains import each other only along a declared DAG (`layers.txt`).
Where a lower domain needs a higher one, it declares a consumer
interface and the kernel wires it.

## Rules

- **Organize by domain.** A package owns one noun (approvals, sessions,
  registry…) with its types, service and repository interface. HTTP
  handlers live in `api/`, never in a domain.
- **One event outbox.** Every state change writes an `events` row in the
  same transaction as the change. `GET /v1/events` and the Console read
  from it.
- **Store is authoritative.** No in-memory state that a restart or the
  next node cannot rebuild.
- **Tenant scope everywhere.** Every tenant-scoped row carries
  `(project_id, env, tenant_id)`. A `tenant.Scope` is built only in
  `authz` and `tenant`; every repository method takes one.
- **The public `/v1` API is the only door.** The Console, the CLI,
  `weftbase mcp` and your own code all use it. OTLP ingest is at
  `/otlp/v1/{traces,logs}`.
- **Scale by role from one binary.** `weftbase serve
  --roles=api,ingest,scheduler,supervisor`.

## Two stores

| Store | Holds | Backends |
|---|---|---|
| Control (`store/`) | keys, Console sessions, registry, run ledger, queue, timers, approvals, the `events` outbox | SQLite; Postgres later |
| Trace (`obsdb`) | spans, records, derived runs, search, stats | SQLite, ClickHouse |

An app that keeps sessions with weft's `thread` package keeps them in its
own store and reports them over OTLP. The node runs plain agent runs, and
its ledger holds the waits and the turns itself.

## The kernel and the HTTP front

`weftbase.New(opts…)` opens the stores — by default `<data>/control.db`
and `<data>/traces.db` under `DataDir` (`./.weftbase`), each SQLite file
under its OS lock (`internal/dblock`) — wires the services and returns
an `App`. `App.Handler()` serves the node's roles and mounts under a
prefix (`http.StripPrefix` plus `Base`); `App.Run(ctx)` runs the
background work (the outbox hub's pump on `api`; the worker hub's claim
loop and the retention sweeper on `scheduler`); `App.Shutdown` stops
it, drains the builds and closes what `New` opened. Call it before you
close the HTTP server: the builds send their last traces to that server
while they drain. Meanwhile every write but ingest gets 503
`shutting_down`. An app that embeds the node and exports its own traces to
it flushes them before `Shutdown`.

`api/http` is the one router. Every route is a row of one table —
method, pattern, `authz` action, handler — and the middleware runs in
this order: request id (`internal/reqlog`), CORS (only for the
origins `AllowOrigins` names, never with credentials, never for the
Local principal), the URL-credential refusal, authentication (bearer key,
then the `wb_session` cookie, then `Open`'s Local principal), the guards
(Local: loopback Host and same-origin writes; a cookie session: the
`Weftbase-CSRF: 1` header and same-origin writes), then
`authz.Can(principal, action)`. `/v1/*`, `/otlp/*`, `/healthz`,
`/readyz` and `/metrics` never fall through to the Console: an unknown
one is a JSON 404, a wrong method a 405 with `Allow`. Ids in paths are
percent-encoded (a child run id carries `/`) and decoded once.

`api/openapi/v1.yaml` is the contract. A test (`make api-check`) holds
it and the route table to the same operations and actions.

## Agents, versions and runs

- `registry`: agents, builds (by digest), AgentVersions (`agv_…`,
  numbered per agent; `(agent, build digest, manifest hash)` unique;
  content hash = sha256 of digest and manifest hash), labels and the
  manifests builds registered. `Promote` moves a label and writes an
  audited `label.moved`. `Resolve`: `label:<l>`, `agv_…` (pin), or none
  (the `prod` label, else the newest version, `latest`).
- `queue`: durable items (kind, route = the AgentVersion, priority,
  `run_at`, concurrency key, payload) claimed under a lease with a
  fencing token, and the timer table. The store is authoritative.
- A build made with weft before v0.29.0 is refused when it registers
  (`worker.OldestWeft`): the node cannot read what it records.
- `sessions`: the run ledger. `Admit` resolves the version, writes the
  run (`agent_version`, `resolved_via`, `tenant_id`), enqueues it and
  emits `run.queued` in one transaction; `Cancel` (409
  `already_finished` once finished), `Steer`, and `Decide` on a parked
  run's approvals, which resumes it — a new run pinned to the parked
  run's version — once the last is decided. A project-level scope reads
  every tenant's runs and acts on them under the run's own tenant
  (`tenant.Scope.Within`): the events are that tenant's, the actor the
  caller; a tenant's scope sees its own runs only.
- `client/wire`: the worker protocol's types (registration, commands,
  acks split into accepted, rejected, busy, run_started, heartbeat,
  finished; cancel and steer with their own ids; the socket handshake;
  newline-delimited frames).
- `client/worker`: the build's side. `Runner` is the command engine
  `Serve` drives (the seen set, ack before run, per-agent
  capacity, cancel, steer, heartbeats, drain); `Serve(FromEnv(),
  Agent(a))` runs a build under a supervisor: dial `WEFTBASE_SOCKET`,
  register on every connect, the idle watchdog, backoff, drain on a
  drain frame or SIGTERM. A finished ack that no frame can carry (a
  value that is not JSON, more than 8 MiB) ends its run as failed, with
  the reason. An agent with a tool that needs more than one approver
  (`weft.RequireApprovers`) is refused: an approval here is one decision.
- `worker`: the `Executor` interface the hub dispatches through, the
  `RunSink` the ledger implements for the hub, and the router
  (by AgentVersion, then lease holder). The router knows each worker's
  per-agent `Concurrency`: a version whose workers are all full is not
  claimed, so its queued runs keep their order; a worker that answers
  busy is passed over for that version until one of its runs ends (or
  a second), and the run goes back to its place in the queue. `worker/hub` attaches executors
  (registering their builds creates the versions), claims queue items
  for the versions they serve, dispatches at most once and records the
  acks of the worker that holds the run. A worker is handed one run at a
  time, and one that does not answer holds up only the runs it alone can
  take. A run whose worker vanished is marked lost once its lease
  expires, whether or not a worker still serves its version, never sent
  twice. A run cancelled while its build starts is not sent; one that
  cannot be started ends failed, with the reason. `worker/local` is the one
  executor there is (`App.Local(path)`, `serve --build`): the build
  is copied into `<data>/builds/<sha256>` and run as a supervised child
  over a Unix socket, restarted with backoff when it crashes, retired
  (drained, started again on demand) when a newer build of the same
  agents arrives; at boot every stored build is attached lazily, so a
  parked run resumes on its pinned build. `App.Local` for a build that
  was attached so keeps its child and the runs in it, unless it is given
  an environment or arguments: then a new child starts and the old one is
  drained. A child that exits loses the
  runs it held (`worker_lost`); every ended link writes
  `worker.disconnected`; a held run unheard for max(10 min, three
  heartbeats) is lost.
- Timers (the scheduler role): the queue time-to-live (default 24 h)
  fails a run no worker served (one on its way to a worker at that
  moment ends when it comes back unrun); approval expiry (off by default)
  resumes a parked run with its undecided calls denied; maximum pin age
  (default 30 days) migrates a parked run to the agent's prod version
  (`resolved_via migrate`) or cancels it `version_retired`.
- `store/storetest`: the control store's conformance suite (the
  transaction contract, the outbox, registry, queue, timers, ledger, and
  a cross-tenant group), run by every backend.

## What the reads join

A run is in two stores: the trace store has what it did, the ledger
what the platform decided about it. The reads join them, so no client
derives a run's state itself (`api/http/v1/runview.go`):

- Every run row carries `status` and, for a run the ledger
  admitted, `agent_version` (id, number, labels now), `resolved_via`
  and `placement`. The ledger's word wins where it holds the run.
  `GET /v1/runs?status=` filters on the word;
  a run that left no trace (queued, or its worker was lost before it sent
  any) is a row from the ledger alone (`ledger_only`), until
  [its time is over](#what-is-kept-and-what-a-delete-removes).
- `GET /v1/runs` lists one row per chain by default (`chains=0`
  lists every run as it is), run detail
  carries `chain` (the runs, the totals, each wait with its approvals
  and who decided), and `GET /v1/runs/{id}/spans?tree=1&chain=1`
  returns the whole chain's spans with the waits between them.
- Approvals are a resource of the ledger (`sessions/approvals.go`):
  each call a run parks on is one record, written in the park's
  transaction. `GET /v1/approvals` is the inbox, the first to expire
  first; `GET /v1/approvals/{id}` adds what a person decides by, read in
  the run's own scope (`api/http/v1/approvalcontext.go`);
  `POST /v1/approvals/{id}/decision` decides one, bound to its
  arguments by `args_sha256` (409 `args_changed`), and records who
  decided. The run resumes when its last approval is decided: weft
  refuses a resume that leaves a waiting call undecided
  (`ErrUndecided`), so a resume is never sent early. A run that parks on
  calls no decision could name (a call with no id, two with one id)
  fails at once. Decisions are made only there (`approvals.decide`,
  bound to the arguments); there is no resume call. The `reason` and
  `content` of the decisions of one run share 1 MiB, an even share for
  each waiting call: a longer text is refused. A run whose saved state is
  too big to be resumed fails when it parks.
- The inventory reads the registered manifests
  (`api/http/v1/agentview.go`): `GET /v1/agents?include=summary`,
  `GET /v1/agents/{name}`, `GET /v1/agents/{name}/versions/{a}/diff/{b}`
  and `GET /v1/tools`.
- Every session route and the statistics read a session's turns from one
  fold (`obsdb/internal/turns`), with their status and their bill
  (`obsdb.Bill`). It reads narrow rows of every run of the session, and
  whole ones only of a turn's first and last run and of those that wait.
  `GET /v1/sessions/{id}/turns` has the turns, `/turns/{turn}` one of
  them, `/conversation` what was said in each.
- Steps are read in pages (`api/http/v1/steplines.go`), at a turn's
  address and at a run's: `obsdb.DB.StepRecords` reads the spans, events
  and messages of the page's steps alone, and one run's input holds the
  results of the calls. What went wrong is listed by
  `api/http/v1/issues.go`, whose rows the `issues` figures count.
- The agents that worked together are one read (`obsdb.DB.Family`): from
  any of them up to the topmost stored one, then down, at most 200. A node
  is a session, or a run that is no turn of one, and its bill is its own.

`GET /v1/events` replays the outbox from its start by default;
`after=now` starts at the tail.

An approval that expires is denied by the node and the run resumes;
it usually goes on to an answer and ends succeeded. The status stays
what the run did. What happened to its approvals is beside it:
`approvals_outcome` (pending, expired, denied, approved) on the row,
the chain and the conversation turn, `?approvals=expired` on the list,
and `approvals_expired` / `approvals_denied` in `stats?by=total`.

A folded list (the default) or one filtered on `status` is
filled: the handler keeps reading the trace store until it has `limit`
rows. In an unfiltered
list a chain is the row of its first run, at its start; in a filtered
or sorted read it is shown where its last run is read. `total` is the
store's count before the fold, exact where `total_exact` says so.

## What is kept, and what a delete removes

Nothing is deleted by itself unless retention is set (`--retain`,
`weftbase.Retain`, at least 1 h). Then the scheduler deletes from the trace
store what was last heard of before that time and is over. A turn goes
whole, with all of its steps and what their calls started; so does a run
with its subagents' runs and the runs that resumed it. What waits for a
person stays, however old: the run, or the whole session, and the sessions
that wait for a subagent that does. A run cancelled while it waited does not,
which only the ledger knows: `weftbase vacuum`, which reads no ledger, keeps
it. Spans and records of no run go by their
own age. On ClickHouse the tables also have a time to live of their own
(records 30 days, spans and runs 90 days), which looks at the age alone.
Retention does not touch the control store: ledger runs, approvals and
events stay. But no list, search, statistic, session or run page shows a
ledger run that was over before the time the trace store was cleaned to,
with a trace or without: it reads as deleted. The trace store keeps that
time, so a sweep of `weftbase vacuum` counts for a server without
`--retain`. `GET /v1/runs/{id}/status` and the run's approvals still
answer.

`DELETE /v1/runs/{id}` removes the logical run: every run of its chain,
their subagents' runs, spans, records and logs, the ledger rows and the
approvals. `DELETE /v1/sessions/{id}` (`?namespace=` for a session in one)
removes all of the session's runs in that way, and what was recorded of
the session itself. The delete of a session's last run removes that too.
Each writes one audited event (`run.deleted`,
`session.deleted`). A run that is queued, running or waiting is refused
with 409 `run_active`: cancel it first. A delete that failed half way can
be sent again.

A delete does not remove: other sessions, also its forks and the subagent
sessions it started; the agent configurations; the events; and the
session in the app's own weft store. What the app sends after the delete
is stored again.

Ingest refuses a row whole when an id is too long (session id and
namespace 128 bytes, other ids 1024) or a number is out of range, and
when it is of a record format this server does not read.
`GET /v1/meta` counts them in `ingest.skipped`.

## Console sign-in

A one-time link (`<origin>/#signin=<token>`, 15 minutes) is exchanged
for the `wb_session` cookie. The session lasts 12 hours from its last
use: a request more than an hour after the last renewal renews it and
sets the cookie again, up to 30 days after the sign-in.
`POST /v1/auth/links` mints a fresh link on a running node for a secret
key or a signed-in operator (audited, `console.link_created`);
`weftbase signin` calls it.

Sessions come in families (`authz/sessions.go`). A link minted with a
key begins one; a link a signed-in session mints, and the session it is
traded for, join that session's family. A family shares its sign-in
time, so chaining links never resets the 30-day cap, and signing out of
any of its sessions ends all of them and its unused links.
`DELETE /v1/auth/sessions` (`weftbase signout --all`, a secret key or
an operator) ends every session and unused link of the project and env.
Sign-in and sign-out are audited (`console.session_created`,
`console.session_ended`); a session appears in audit records as its ref
(`ses_` and a prefix of its id's hash), never its id. Ended sessions and
links are pruned on the next sign-in, link or sign-out.

## Telemetry of a local build

The supervisor hands every child `WEFTBASE_URL` (what `App.Serving`
was told) and `WEFTBASE_TOKEN`, a worker key the node mints for that
build alone (named `build:<digest>`; it may ingest and nothing else).
`client/exporter`'s `Install()` reads that pair, so a build reports to
its node with no wiring. The child never inherits the node's own
`WEFTBASE_URL`, `WEFTBASE_TOKEN` or the other variables the supervisor
sets.

Ingest checks what a build's key writes (`observe/ingest.Guard`, the
kernel's `buildGate`): every run a batch names must be one the ledger
dispatched to that build, or a subagent child of one
(`sessions.Ledger.DispatchedToBuild`). A row naming any other run, a
deleted one included, is left out and counted in the answer (OTLP's
partial success); a batch with nothing else is refused with 403. What is
written carries the key's id
(`weftbase.ingest.key` on the resource). Spans and records that name no
run pass. A worker key minted for no build writes no run's records;
secret keys are not checked. A build's key is revoked when the build is
retired (its next start for a pinned run mints another), at Shutdown,
and, for keys earlier starts minted, at New. The worker link's own secret
is `WEFTBASE_WORKER_TOKEN`. The kernel takes no executor from
outside. A build on another machine is not supported yet; its connection
will have to be a route of the router like every other, so that its key
passes the one credential check (`authz`, `scopeOf`).

## Known limits

Two gaps in how builds run are deliberate for now. Each one fails
safe: no run is lost silently and nothing runs twice.

### A restored build runs with the node's environment

`App.Local(path, LocalEnv(...))` and `serve --build` start a build's
child with the environment given at that moment. The build binary is
stored by digest in `<data>/builds/<sha256>` and re-attached when the
node starts again, but the per-build environment is not stored with it.
So after a restart the child runs with the node's own environment only.

Why: an environment is deployment configuration, and secrets in it
must not be written to the control database in clear. It belongs in a
deployment object (a build plus its configuration and secret references),
which does not exist yet.

What it means today: a build that needs its own variables (an API key,
a feature flag) must get them from the node's environment, or be
registered again after a restart. Parked runs still resume on their
pinned build; only the variables differ.

### A crashed node does not re-adopt its children

The supervisor talks to each child over a Unix socket it creates fresh
for every executor. If the node process crashes (not a clean stop),
its children keep running, but the socket they dialled is gone. The new
node starts its own children and does not take over the old ones.

An orphaned child keeps redialling, then exits once it has been
unreachable for `MaxDisconnected` (`client/worker`, default 2 minutes)
with no run in hand. After a kill the last traces of its runs can be
lost. The runs it held are marked lost (`worker_lost`)
once their lease expires and are never sent twice, and every ended
link writes `worker.disconnected`.

Why: re-adoption needs a stable socket path per build and a handshake
that proves the old child is the same build at the same version, plus
fencing so two nodes never drive one child. That is real work for a
rare event (a node crash, not a deploy), so the simple, safe rule stays.

What it means today: after a node crash, work a child had in flight
ends `worker_lost` instead of continuing, and old children linger for up
to 2 minutes. A clean stop (SIGTERM) drains children first, so deploys
are not affected.

weft v0.29.0 does not change this. It continues an interrupted turn after a crash only
in its sessions (`weft/thread`), which write each step to a store. The
node runs plain runs, which keep nothing until they end or park, so a
lost one cannot be continued.
