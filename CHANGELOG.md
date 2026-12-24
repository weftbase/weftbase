# Changelog

Notable changes to weftbase, newest first. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.0.0/); the project is
pre-1.0, so a release may change the API, the wire formats and the data
directory, and says so here. weftbase has its own version line,
independent of weft's, and reports the weft version it was built with
(`weftbase version`, `GET /v1/meta`).

## Unreleased

The server has no release yet; the only release tag is `client/v0.1.0`
(2026-11-10). The next one is planned as v0.2.0. This section describes
what it holds.

### Upgrade from client/v0.1.0

Weftbase is now built on weft v0.28.1; `client/v0.1.0` is built on weft
v0.24.2. weft's own changes are in its `CHANGELOG.md` (0.25.0 to 0.28.1)
and its `MIGRATION-0.27.md`. Do this in order:

1. **With the old node, decide or cancel every waiting run**, and let it
   end. After the upgrade such a run can only be cancelled: deciding it
   fails it, and none of the decided calls run.
2. **With the old node, export the runs you want to keep**
   (`weftbase export <run id>`), and the transcript of the last run of each
   session you want to go on with (`GET /v1/runs/{id}/transcript`). Step 4
   leaves the old traces behind.
3. **Rebuild every agent** with weft v0.28.1 and the client of this
   version. A build made with weft before v0.27.0 is refused: a node that
   gets one with `--build` does not start.
4. **Stop the old node and move `traces.db` away** (with its `-wal` and
   `-shm` files). A trace store written by an earlier Weftbase is refused
   when the node starts; it then creates a new one. On ClickHouse use an
   empty database.
   Keep `control.db`: it has your keys, versions, labels and ledger. Only
   if agents ran inside the server's process (`App.Agent`) is it refused
   too, with their names: move it away as well.
5. **Start the new node with the new builds** (`--build`), then **move the
   label `prod`** to the new versions
   (`POST /v1/agents/{name}/labels/prod {"version": "agv_…", "expected":
   "agv_…"}`; `expected` is the version that has it now, and a wrong or
   missing one is a 409). A label stays on the old version
   until you do, and new runs of that version fail.
6. **Change what calls `/v1`** and what reads its answers (below).
7. **A session that Weftbase holds goes on only with its whole
   conversation once**: send it in `input.messages` in the first turn after
   the upgrade. A turn that sends only its new message is refused (409
   `session_history_missing`), because the old traces are gone.

### Breaking: `/v1`

No route of `client/v0.1.0` was removed. Someone who built `main` before
that tag: `POST /v1/runs/{id}/resume` is gone, a waiting call is decided at
`POST /v1/approvals/{id}/decision`, by the hash of its arguments.

- **An unknown query parameter is a 400** that names the accepted ones, and
  so is an unknown field of a JSON body, or `content` with a decision other
  than `resolve`. They were ignored.
- **`display_status` is gone; read `status`**, and filter with `?status=`.
  A run's `status` is `queued`, `running`, `waiting`, `succeeded`,
  `failed`, `cancelled` or `interrupted`; `parked` is `waiting` now, in
  steps too. The ledger's own document (`POST /v1/runs`,
  `/v1/runs/{id}/status`, cancel) keeps `parked`.
- **A session is its namespace and its id.** Every session route takes
  `?namespace=`; a session in a namespace is a 404 without it. In a
  session's row `id` is `session_id`, and `namespace` is new. Pages go on
  with `before_namespace` beside `before_id`.
- **Sessions are counted and priced by turn.** `GET /v1/sessions/{id}`
  gives `runs` as a number; the turns are at the new
  `/v1/sessions/{id}/turns`, a turn's steps, each with its run, at
  `/turns/{turn}/steps`. A session's `status` is its newest turn's and
  has new words (`ended`, `unknown`, `dropped`). `delegated_usage` is the
  helper sessions its turns started; the whole tree is in
  `delegated_sessions_*`, and the sessions themselves in
  `/v1/sessions/{id}/family`: the list `delegated` is gone, with
  `delegated_more` and `delegated_unknown`.
- **Conversation.** The fields `session` and `delegated` are gone. A turn
  is named by `key`; it lost `index`, `run_id`, `model_calls`, `off_path`,
  `ended_by_turn` and `ended_kind`. In place of `runs` it has `run_count`,
  `first_run_id` and `last_run_id`. `ended_by` is an object, and `skipped_turns` are ranges with a reason. `waits` has one
  entry per call that asked for a decision: how it stands, who decided
  what, when it expires (`expires_at`), and `answer.here`, whether Weftbase takes the
  decision.
- **Timeline and entries.** The timeline comes in pages (`offset`,
  `limit`, `tail`). A decision's mark names its request in `wait_id`, not
  `request_entry`.
- **Session export** is `weft.session.export/2`: a record per session, turn
  and mark, and the runs. The run export stays `weft.run.export/1`.
- **Run detail.** `decided` has no `approved_by` or `no_decision`. The
  placement `embedded` is gone. In events, a request for approval has the
  call under `call`, with its `approvers`; `run_finish` has
  `tool_approvals`, not `pending`.
- **Statistics.** A cancelled run is no longer counted as failed. Turns
  are counted beside runs. An unknown cost is `null` with `cost_partial`,
  never a sum that leaves something out. A group's `failure_rate` is of its
  calls, null for agents and error types: an agent's is
  `outcomes.failure_rate`. A run that failed before a worker started it, as
  when no worker is up, is listed and counted.
- **Unknown costs.** A run that called a subagent and reports more tokens
  than its calls and its stored subagents come to has an unknown cost: a
  subagent's run is missing. Statistics no longer call a cost known when a
  run's end or usage never arrived.
- **A cost is at the price of the model that answered.** A run's, turn's or
  session's cost was priced whole at the run's first model, also when a
  fallback answered; statistics by model named the model that was asked. A
  step's `model` has `answered_provider` when a model of another provider
  answered.
- **A run whose end never arrived has a usage**: what its steps that ended
  used, with `usage_partial: true`, as a running one. `cost_partial` holds
  that part, and is on a run's own cost when only some of its models have a
  price.
- **Retention keeps what waits for a person**, however old, and takes a turn
  or a run's tree whole or not at all. Deleting a session's last run deletes
  the rest of the session.
- **A run's `chain`.** `chain.cost_usd` holds the subagents' cost too, and is
  `null` when a part is unknown.
- **Streams** send the event `session` too, unless `kinds` leaves it out.
  What a helper session waits for is also sent for the session that started
  it.
- **New refusals.** 409 `session_history_missing` (an earlier turn's
  transcript is not whole; the turn ran on a cut history before); 503
  `shutting_down`; 400 for the metadata key `weft.session.namespace`,
  which is reserved.

### Breaking: Go

- **Client module.** Removed: `wire.PlacementEmbedded`,
  `wire.BuildEmbedded`, `worker.Runner.Dispatch` (use `Admit`) and
  `worker.Runner.Done`. `wire.AckFrame` returns `(Frame, error)`, and
  `wire.NewFrame` returns `ErrFrameTooLarge` for a frame over
  `MaxFrameBytes`. `worker.Serve` and what it takes did not change.
- **Embedding the node.** Removed: `App.Agent` and `App.Executor` (make the
  agent a program and give it to `App.Local`), `App.Queue`, `App.Ready`,
  `App.DataDir`, `App.LockPaths` and the option `BuildDigest`. Call
  `App.Shutdown` before you close your HTTP server: the builds send their
  last traces to it.
- **`exporter.Install`** panics on a negative number or duration in an
  option, as weft's `otel.Install` does. `exporter.Start` returns the
  error.

### Breaking: the command line

- `weftbase runs --status` takes the words above: `waiting`, not `parked`.
- The tools of `weftbase mcp` take the same words; `session` and `sessions`
  answer in turns.

### Agents behave differently

- **Names.** `weft.New` panics on a name that is not 1 to 64 bytes of
  `A-Z a-z 0-9 . _ : -` starting with a letter or a digit. Rename such an
  agent (`my bot` to `my-bot`); Weftbase registers it as a new agent,
  without the old one's versions and labels.
- **Versions.** weft writes more settings into the manifest, so an agent
  can get a new version though its code did not change.
- **Tools that need more than one approver are refused.** `worker.Serve`
  returns an error for an agent, or a subagent of it, with a tool under
  `weft.RequireApprovers(n)`, n above 1. A tool that only the run sees
  (from a `ToolSource` or `PrepareStep`) cannot be checked in advance; its
  run fails with weft's `ErrQuorumNeedsSession`.
- **A run whose end cannot be sent fails**, with the reason; it no longer
  hangs. That is an end that is not JSON or is over the 8 MiB frame limit.
  A run whose saved state is too big to be resumed fails when it parks.
- **Runs nobody can decide fail.** A run that parks on a call with no id,
  or on two calls with one id, fails at once. A parked run with no approval
  record fails at its approval expiry.
- **A decision's text has a limit**: 1 MiB of `reason` and `content`,
  shared by the waiting calls of the run.

### What Weftbase is

Weftbase is the backend for agents built with
[weft](https://github.com/weftbase/weft): it registers agents as
versioned units, places their runs on workers through a durable queue,
keeps the record of every run, asks a person when a call needs one, and
shows all of it in the Console. One binary, `weftbase`. **weft runs
agents; weftbase stores, places and governs them.**

### The node

- **The kernel** (`weftbase.New`, `App.Handler`, `App.Run`,
  `App.Shutdown`): one node is its stores, its wiring and its roles. An
  app can embed it and mount the handler under a prefix; `weftbase
  serve` is the same kernel behind a listener.
- **Roles**: `api` (the `/v1` API, the streams, the Console), `ingest`
  (OTLP at `/otlp/v1/{traces,logs}`), `scheduler` (the queue's claim
  loop, timers, the retention sweeper) and `supervisor` (local builds).
  `weftbase serve --roles …` runs any subset; the default is all four.
- **Stores**: the control store (registry, run ledger, queue, approvals,
  keys, the event outbox) on one SQLite file, and the trace store
  (spans, records, derived runs, search, statistics) on SQLite or
  ClickHouse. Each SQLite file is held under an OS lock: one server per
  data directory.

### Agents, versions and builds

- **Registry**: agents, builds (by digest), AgentVersions (`agv_…`,
  numbered per agent) and labels. A version is a build plus the manifest
  it registered. `POST /v1/agents/{name}/labels/{label}` moves a label
  (promote, roll back), compare-and-swap, audited.
- **One way to run an agent.** An agent is a program of its own: a
  build, a Go binary that serves its agents with `client/worker`, run by
  the node as a supervised child process (`App.Local`,
  `weftbase serve --build`); it is restarted when
  it crashes (what it wrote before it exited, a finished run's last
  answer included, is read before its other runs are marked lost), and
  an older build stays available to the runs pinned to it. A local build reports its traces and logs to its node with no
  wiring: the supervisor hands it the node's URL and an ingest key of
  its own (a worker key named `build:<digest>`, revoked when the build
  is retired and when the node stops). That key ingests only the
  records and spans of the runs dispatched to its build and their
  subagent children: a row naming any other run is left out, and
  the rows it writes carry the key's id (`weftbase.ingest.key` on the
  resource). The child never inherits the node's own `WEFTBASE_URL` or
  `WEFTBASE_TOKEN`.
- **The run ledger**: `POST /v1/runs` resolves a version (a label, a
  pin, or the `prod` label then the newest), writes the run and
  enqueues it in one transaction. A worker at an agent's `Concurrency`
  takes no more of its runs until one ends, and the waiting runs start
  in the order they were admitted. Runs are dispatched at most once;
  cancel, steer and resume go through the ledger; a run whose worker
  vanished is marked lost, never sent twice. `session_id` makes a run
  the next turn of a session.
- **Approvals**: every call a run parks on is one approval record.
  `GET /v1/approvals` is the inbox; `POST /v1/approvals/{id}/decision`
  approves, denies or answers for the tool, bound to the arguments by
  their hash, with the decider recorded. The run resumes when its last
  approval is decided. An agent's approvals can expire: the call is then
  denied by the node and the run resumes. The inbox has the approvals that
  expire first at the top. `GET /v1/approvals/{id}` has what a person
  decides by: what the user asked, what the agent wrote and called before,
  where the run stands, and what a decision leads to. To a project
  credential, `?include=app` adds the calls that wait in the apps' own
  sessions.
  Listing what waits (`?include=app`) does not slow down with the approvals
  already decided.
- **Timers**: a queue time-to-live for runs no worker serves, approval
  expiry, and a maximum age for a parked run's pin.

### The API

- **`/v1`** is the only door: the Console, the CLI and `weftbase mcp`
  all use it. The contract is `api/openapi/v1.yaml`; tests hold it to the
  route table and to what the routes answer. A query parameter it does
  not declare is refused with 400, which names it.
- **Runs**: the list and the search (text, tool, model, error, window,
  cost, tokens, sort), each row with its `status` (queued,
  running, waiting, succeeded, failed, cancelled, interrupted), its
  AgentVersion, how the version was chosen and its placement. A parked
  run and the runs that resumed it are one logical run, the list's and
  the search's default (`chains=0` lists every run as it is): one row,
  one timeline with the waits in it, one set of logs. Runs no
  worker started (queued, or failed or cancelled before one had them) left
  no trace: they are merged into the list by start under one cursor,
  `limit` honoured and counted exactly; a chain whose resume is still
  queued keeps its row. `status` is the ledger's word where it holds the
  run, on runs, turns and sessions alike, and so are the filters and the
  counts. A read cut by its budget
  says `partial`. A control store that cannot be read answers 503
  `unavailable` instead of guessing a run's state. A project-level
  credential reads every tenant's ledger runs and approvals, and
  cancels, steers, decides and deletes them under the run's own tenant
  (the events are that tenant's, the actor the caller); a tenant's key
  gets 404 on another tenant's run.
- **Run control**: admit (`POST /v1/runs`, a session's next turn
  refused with `session_busy` in the admitting transaction while the
  previous one is queued, running or waiting, numbered past every turn
  the session ever had), cancel, steer; a parked run resumes only
  through its approvals (`POST /v1/approvals/{id}/decision`, bound to
  the arguments the decider saw; a second answer that is not the first
  one word for word is refused with `not_pending`, and changes nothing).
  Conflicts answer `already_finished`,
  `already_resumed`, `not_parked`, `not_running`. A status is
  spelled `cancelled` everywhere, and so is the event `run.cancelled`;
  `stopped_by` is weft's own word and says `canceled`. One AgentVersion
  shape, `{id, number, labels}`, everywhere; a session's run events
  carry its `session_id`. A run cancelled while it waited on a person
  keeps its wait and lasts until the cancel. Every approval
  change writes its own `approval.*` event (`approval.cancelled` when
  its run ends without resuming). Deleting a run or a session goes
  through the ledger first, audited even for a run only the trace store
  knows.
- **A run**: steps, spans (with every subagent's, `tree=1`), events,
  transcript (as of any step), the model requests, the tool catalog, app
  logs, export (JSON, JSONL, OTLP), a two-run diff.
- **Steps in pages**: `/v1/sessions/{id}/turns/{turn}/steps` and
  `/v1/runs/{id}/steps` answer up to 200 steps, one line each: what the
  agent wrote, each call with what became of it and the first line of its
  result, and on request the spans. 100 of 10,000 steps take about 0.3 s
  at most, whether they are one run or 10,000.
  A session's turns and the session's own row come of one read, not two.
- **`steps` counts the steps that were begun**, of a run and of a turn,
  everywhere: one that failed or was cut off is counted, so the number is
  the total of `/steps`. It was the steps a model answered, and 0 for a
  run whose process died. Of runs already stored, migration 0004 counts
  them.
- **Issues**: `/v1/sessions/{id}/issues` and `/v1/runs/{id}/issues` list
  what went wrong, one row each; `issues` on a run, a turn and a step is
  the number of its rows.
  The failure of a run lost with its worker is one of them, also when
  nothing of the run was stored.
- **Sessions**: the list, a session's turns (`at=` answers the page that
  holds one), a session as a conversation (one entry per turn, with its waits and the session's own
  marks: approvals, grants, steered and queued messages, compaction,
  forks; a message sent into a run Weftbase holds is one of them), the timeline, the entries, export. A weft session is shown from
  what it reports; its approvals are read here and answered in its app.
- **The family of agents**: `/v1/sessions/{id}/family` and
  `/v1/runs/{id}/family` list every session and run that worked together,
  from the topmost one down: which call started each, what it was asked and
  handed back, its status, its own usage and cost, its issues.
- **Agents**: the inventory (`/v1/agents?include=summary`, an agent with
  its versions, what changed between two versions, `/v1/tools`).
- **Statistics**: runs, turns and calls by agent, model, tool, error type
  or step, and one series of runs by outcome with cost and durations
  (`by=total`). A tool call that never ran is not counted as a call.
  A read of them that takes more than ten seconds is stopped and answers
  503 `stats_too_slow`, with what to narrow.
- **Streams** (Server-Sent Events): live runs and records
  (`/v1/runs/stream`, one run's, one session's), and the control
  store's outbox (`/v1/events`), resumable. A replay streams at the
  reader's pace however long the outbox is.
- **OTLP ingest**: any OpenTelemetry app sends traces and logs to
  `/otlp/v1`. weft apps get runs, steps and transcripts; stock GenAI
  spans of other frameworks get a derived run.
- **Auth**: API keys (`wb_sk_…` secret, `wb_wk_…` worker, `wb_pk_…`
  publishable), and for the Console a one-time sign-in link exchanged
  for an HttpOnly session cookie that lasts 12 hours from its last use.
  `POST /v1/auth/links` mints a fresh link on a running node. A link a
  signed-in session mints belongs to that session's family: the session
  it is traded for keeps the family's 30-day cap and ends at the
  family's sign-out. `DELETE /v1/auth/sessions` (`weftbase signout
  --all`) ends every Console session and unused link. Sign-in and
  sign-out are audited (`console.session_created`,
  `console.session_ended`) under the session's ref (`ses_…`, never its
  id); ended sessions and links are pruned.
- **CORS** is off unless `--allow-origin` (`AllowOrigins`) names
  origins; a request without a credential (`Open`'s Local principal)
  never gets CORS headers.

### The Console

The operator UI, embedded in the binary and served at `/`: Overview
(runs by outcome, what needs attention, a breakdown by agent, model,
tool and error), Runs (one row per logical run, filters, sorting, raw
traces), Sessions (one page for a session: what its state is and why, an
outline of every turn and step, the conversation, its timeline, the
agents that worked below it, its records, and an inspector with everything recorded of a step or a call, the decision it
waits for included; a run of no session has the same page, and a link to a
run opens its session at that step), Approvals (the calls that wait for a
decision beside the card of one: what led to it, exactly what would run,
what a yes and a no do, and afterwards what came of it; also the calls
that wait in an app's own session, which are answered there), Agents
(the inventory, tools, versions, moving a label), Settings, "New run",
and a command menu. It shows what the server returns; there is no mock
data in it. It works with the keyboard alone, and in a window 390 pixels
wide.

### The command line

`weftbase serve`, `dev` (the server alone, or the server and your app,
restarted on a `.go` save), `signin` (a fresh Console sign-in link from
a running server), `signout --all`, `runs`, `open`, `export`, `doctor`, `mcp` (a
read-only MCP server over `/v1` for a coding agent), `vacuum`,
`version`. See `docs/cli.md`. `licenses` prints the
licences of the software of others in the binary and the Console.

### The client module

`github.com/weftbase/weftbase/client` is what an app or an agent build
imports: `exporter` (send traces to a node), `worker` (serve agents as
a build), `rest` (call `/v1`), `wire` (the worker protocol), `discovery`
and `ulid`. It imports weft, the standard library and OpenTelemetry
only, never the server.

### The demo

`go run ./examples/demo` is weftbase in one command with nothing to
configure: a node, five agents in five builds, and a steady
trickle of runs. Every model in it is scripted (weft's `wefttest`): no
model provider is called and no key is needed.

### Not in this version

- **Tenants.** Weftbase does not keep your customers apart yet: do not
  give a customer a key. A key made for one tenant reads every tenant's
  runs, prompts, transcripts, logs, sessions and statistics. A turn it
  sends into another tenant's session id is given that conversation, and
  what it reports can add to another tenant's runs. Only the run ledger
  (queued runs, cancel, steer), the approvals, deletes, labels and sign-in
  are kept apart. No route and no command makes such a key; a Go program
  that embeds the node can (`App.Keys().Mint`), and should not. The routes
  are listed in `api/http/tenancy_test.go` (`knownTenantGap`).
- **Projects and roles.** A node serves one project and one environment; a
  key of another is refused as an invalid one. There are no end-user
  tokens and no roles: a secret key and a Console operator may do
  everything, a restricted key nothing.
- **Run content behind `runs.content`**: the run lists' prompt preview
  and session title, and the spans' content attributes, are redacted
  for a caller without `runs.content`; until restricted keys land every
  credential that reads runs has it.
- **Approvals**: no quorum, no signed decisions forwarded to the
  worker, no policies or routing, no webhooks or hosted decision pages,
  no approvals stream of its own, no batch decide.
- **The audit chain**: audited events are written to the outbox, not
  hash-chained, and there is no audit API or page.
- **Builds**: no `weftbase push` / promote from the command line, no
  per-build environment or secrets (a restored build runs with the
  node's environment), no drain verbs as API.
- **Placements**: no remote workers, no container placement.
- **Running weft sessions**: an app that keeps sessions with weft's
  `thread` package reports them over OTLP and the Console shows them, but
  the node does not run them.
- **Postgres** for the control store; **webhooks**; **budgets**.
- **Code generation** from the OpenAPI contract (the handlers and
  `client/rest` are written by hand).
- **In the Console**: variants, matrices and experiments; re-executing a
  run (edit and run again, run again from a step, rerun a child); save
  as test; breakpoints; the runtimes page; the in-page embed; comparing
  more than two runs; the loop and agent graph views; the critical-path
  flag; the live "peek" pane; per-browser pricing edits; the glossary;
  an Audit page.
