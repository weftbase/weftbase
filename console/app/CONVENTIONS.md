# Console conventions

One page. Read it before building a screen; the Overview
(`src/routes/index.tsx`) and Runs (`src/routes/runs/index.tsx`) are the
reference implementations of everything below.

## Rules

- Show what the server has. No field, page or action without a `/v1`
  backing. Unknown values read "unknown" or "—" (use `lib/format.ts`),
  never a made-up zero. `cost_usd: null` is "unknown", not `$0`.
- Network only in `src/lib/api/` (`http.ts` fetches, `stream.ts` opens
  SSE). Colour values only in `src/styles.css`. No credential in a URL or
  in storage. ESLint and `src/test/no-token-in-urls.test.ts` enforce it.
- Never the words Studio, panel (as a noun for a part of the UI),
  playground, devtools (`bun run vocab`). Say "detail", "view", "tab".
- Density comes from the system. If a screen needs a `h-…`, `p-…` or
  `text-[…]` override on a `ui/` component, fix the component instead.

## Primitives (`src/components/console/`)

| Use | Component | Notes |
|---|---|---|
| A screen's frame | `Page` (`page-header.tsx`) | `header`, `bar`, children scroll. `flush` for a full-page table (the table is the page). |
| The one-line header | `PageHeader` | `title`, `status` (a `StatusBadge`), `id` (a `CopyId`), `meta` (muted facts, `LivePill`), `actions` (right). 40px; it wraps where there is no room. No description. |
| Views of one page | `LinkTabs` | Tabs whose selection is a URL. `tabs: {label, link, active, count?}[]`. `active` is the page's answer and the only thing that marks a tab (the router's own loose match of a link is not used). They wrap, and never scroll sideways. |
| A titled block on a padded page | `Section` | 11px uppercase label + `action`, then one bordered container. |
| Filters of a list | `FilterBar`, `SearchInput`, `FilterSelect` (`filter-bar.tsx`) | One bar per list; it wraps where there is no room. `SearchInput` debounces 250 ms and owns `/` (`slash={false}` inside a detail). `FilterSelect` reports `undefined` for "any"; `any={false}` for a select that always has a value. |
| Any list | `DataTable` (`data-table.tsx`) | `columns: Column<T>[]` (`width` is a grid track), `rows`, `rowKey`, `rowLink` (a row is a real link), `bordered` inside a section, `footer`. With `rowLink` the list is one stop of the Tab key (`useRoving`): ↑/↓, j/k, Home/End, Enter; without it a row is no stop. Nothing scrolls sideways at 390px: give `hideBelow` to the columns a narrow list can do without. A table whose rows open nothing names the columns it left out. |
| Figures in a row | `StatStrip` (`stat-strip.tsx`) | `stats: {label, value, hint?, title?, tone?}[]`. One bordered container, equal cells, hairlines; two to a line on a phone. Never cards. |
| A run or session status | `Status` (table rows: dot and word), `StatusBadge` (headers), `StatusDot` (the dot alone, only where a word cannot fit), `LivePill` (`status.tsx`) | Take a `TurnStatus`, the server's own word: `rowStatus(run)` for a row of a runs list (its chain's status, `lib/runs.ts`), `status` as it came otherwise. `cause` (optional, on `Status` and `StatusDot`) puts the cause in the tooltip: `rowCause(run)`. Words and tooltips: `STATUS_LABEL`, `STATUS_HINT` (`lib/api/status.ts`). A session, and a turn of one, has its own words, `SESSION_LABEL` ("Answered", "Working"): give `StatusBadge` and `StatusDot` `session`. |
| Nothing to show / failed / loading | `EmptyState`, `ErrorState`, `LoadingRows` (`empty-state.tsx`) | `ErrorState error={query.error} what="The run"` reads 404 and 501 as what they are. |
| An id | `CopyId` (`copy-id.tsx`) | Click copies. Shows the id's end; `full` for all of it. `useCopy()` for other copy buttons. |
| JSON | `JsonView` (`json-view.tsx`) | `value`, `depth` (levels open). Collapsible, copyable. |
| A time | `RelativeTime`, `useNow()` (`relative-time.tsx`) | One shared 10 s clock. It is the server's time: "now" is `serverNow()` (`lib/clock.ts`, from the `Date` of its answers), never `Date.now()`, wherever it is compared with a time the server sent. `sentence` where it ends a sentence ("now" reads "just now"). Use `useNow()` for the duration of something still going. |
| Who did something | `actorText(actor)` (`lib/actor.ts`) | "someone signed in here" for the Console's operator (all who sign in are that one), "operator op_maria", "Support desk (API key)" when the server names the key (`{...a.actor, name: a.actor_name}`), "API key …4HH1" when it does not, "system". Every actor printed goes through it. "you" is said of one thing only: a decision that this page sent and that counted (`deciderOf`, `lib/api/approvals.ts`). |
| Main + detail | `SplitPane` (`split-pane.tsx`) | `id` (remembers the width), `detail` (null closes it; main goes full width). Divider: drag, ←/→. `gutter` makes the divider a 12px gap between two bordered containers. In a pane too narrow for `minMain` beside the detail, the detail is a sheet of at most 420px: over the main area, or with `minBeside` beside it while the main area keeps that much (a raw trace: the selected row stays readable). |
| A trace | `TraceWaterfall` (`trace-waterfall/`) | See "Waterfall: the component" below. |
| Deciding an approval | `DecisionCard` (`approval/card.tsx`) | `id`, `known?` (the approval as a list has it: enough to decide by when its own document cannot be read), `variant` (`page`, `inspector`), `onNext?`. Key it by the id. What it was drawn with stays: a live update changes its state, never the call it is about, and a decision sends the id and `args_sha256` it was drawn with. "Not taken" is said only when the server itself refused it (`wasRefused`: a 4xx with Weftbase's own error code; a proxy's 403 has none); after any other failure, and after `not_pending`, the card reads the approval again and says what is recorded, and offers to send again only when that says it still waits. `a` and `d` only open the question in its foot (`approval/decide.tsx`), which takes no answer, by key or pointer, in its first half second (`READ_MS`); every sentence of it is in `approval/words.ts`. `AppCard` (`approval/app-card.tsx`) shows a call that an app answers: no buttons. |
| The time left to decide | `TimeLeft`, `useLeft(expires)` (`approval/time-left.tsx`) | "14 min left". It moves by its own timer and is no live region. It counts by the server's clock; a card whose time seems over asks the server until that says so. |
| Parts of a detail | `Fold`, `Inline`, `Facts`, `Text`, `Muted` (`run/fold.tsx`); `Messages`, `Value` (`run/messages.tsx`) | A remembered collapsible section; a small disclosure; label/value rows; a conversation with tool calls folded to one line; recorded content as JSON or text. |
| ⌘K | `CommandMenu` (`command-menu.tsx`) | Pages, New run, agents; a run, session or public id jumps there (`lib/jump.ts`; a public id that only runs carry jumps to the run); else a run search. It filters its own rows (`shouldFilter={false}`): add a group there when a new kind of thing becomes findable. `?` opens `ShortcutsSheet` (`shortcuts.tsx`): list a new key there. |
| Runs columns | `RUN_COLUMNS`, `RUN_COLUMNS_OF_AGENT`, `runColumns({ sort, onSort })` (`run-columns.tsx`) | Reuse for any list of runs (a session's turns, an agent's activity). Every cell reads the row through `lib/runs.ts` (`rowStatus`, `rowTimes`, `rowTokens`, `rowCost`, …), which uses the row's `chain` when it has one. |
| A switch between a few views | `Segmented` (`segmented.tsx`) | `options: {label, link, active, count?}[]`; the chosen one has a border and weight; each option is a link (a time window, what a table groups by). |
| Bars over time | `RunsChart` (`runs-chart.tsx`) | `series` of `OutcomeBucket` (stats `by=total`), stacked by outcome in a fixed order, 2px gaps, legend + hover readout + a table for screen readers. Colours: `--chart-succeeded/cancelled/waiting/failed/open`. |
| A trend in a table cell | `Sparkline` (`sparkline.tsx`) | `points: {total, failed}[]`, `label`. Shape only; the row's cells carry the numbers. |
| Top bar "New run" | `NewRun` (`new-run.tsx`) | The one "New run": a button and its dialog (agent, version or label, input → `api.admit` → the run's page). `agent` presets the agent (the shell passes the agent whose page is open); `open` / `onOpenChange` control it (the command menu opens it that way), leave them out and it keeps its own state. |

Formatters (`src/lib/format.ts`): `duration(ms)`, `between(start, end, now)`,
`tokens(n)`, `count(n)`, `cost(costFields)`, `usd(n)`, `percent(ratio)`,
`ago(iso)`, `dateTime(iso)`, `bytes(n)`, `shortId(id)`, `visible(text)`
(what draws nothing or only a gap, every space but the plain one, and what
turns the text, as "⟨U+202E⟩": `JsonView`, `argsSummary`, `argsLine` and
`argsText` use it, for a call's arguments and other recorded JSON; prose is
left alone, or an emoji would fall apart). All take
`null`/`undefined` and answer "—" (cost: "unknown", or "at least $x" for a
sum of which a part has no price, or a run that did not report its end:
`usage_partial`). Tokens beside a cost are `tokensOf(n, costFields)`, "at
least" by the same rule.

## Density recipes

| Thing | Classes |
|---|---|
| UI text / secondary | `text-sm` (13px, the body default) / `text-xs` (12px). Nothing else for UI text. |
| Ids, durations, tokens, cost | `font-mono text-xs tabular-nums` (a `DataTable` column: `mono: true`) |
| Column and section labels | `table-head` (11px uppercase, muted) |
| Controls | `Button` 28px (`size="sm"` 24px, `size="icon"` 28×28, `"icon-sm"` 24×24); `Input`, `SelectTrigger`, `TabsList` 28px (`h-7`) |
| Table | rows `h-8`, header `h-7`, cells `px-2`; no card around a full-page table |
| Page | padding `p-4` (from `Page`); gaps `gap-2`, `gap-3`, `gap-4` only |
| Container | `rounded-alert border bg-card` (8px); padded content `p-3`; rows inside split by `border-b` hairlines. One container, no cards inside cards. |
| Bars | top bar `h-10`, page header `h-10`, filter bar `h-10`, link tabs `h-8`, nav rows `h-7` |
| Radii | `rounded-input` 6px (controls), `rounded-alert` 8px (containers), `rounded-card` 10px (dialogs), `rounded-sm` (badges, menu items) |
| Icons | `size-3.5` in controls and rows, `size-4` in the nav |
| A big figure | `stat` (18px, medium, tabular) and only inside `StatStrip` |

## Queries and streams (`src/lib/api/`)

- `types.ts`: the wire types, hand-written from the Go structs and the
  goldens (the OpenAPI spec types most bodies as open objects). Extend
  them there when the server grows; fixtures in `src/test/fixtures/` are
  written by `make console-fixtures`, never by hand: each has its source
  (a golden, or a route over the demo's runs) in the table of
  `examples/demo/fixtures.go`.
- `http.ts`: `api.*`, one function per endpoint. Screens do not call it
  for reads; they use `q.*` from `queries.ts` with `useQuery` /
  `useInfiniteQuery`. Mutations call `api.*` in a `useMutation` and then
  invalidate `afterRunWrite(id)`.
- Routes have no loaders. A screen renders `ErrorState` for
  `query.error`, `LoadingRows` while `!query.data`, `EmptyState` for an
  empty list, then the content. A 401 of the server's anywhere returns the app to the
  signed-out screen (`router.tsx`, `auth-gate.tsx`).
- Whose answer it is: only a body with Weftbase's own error code is the
  server's. Any other (a proxy's page) is an `ApiError` with `NO_CODE`,
  and `isNotFound`, `isUnauthorized`, `wasRefused` … are false for it.
  After a change that got no clear answer, never say that it was not done.
- Errors: `ErrorState` reads a 503 (`isUnavailable`) as a store that is
  down, with a retry. A refused action reads through `actionError(e)`
  (`errors.ts`): the 409 codes (`already_finished`, `already_resumed`,
  `not_parked`, `not_running`, `session_busy`, `session_settling`,
  `session_history_missing`) in words, else the server's message; what the
  server did not refuse is "not known whether it was done".
- `status.ts`: the words for a status. The status itself is always the
  server's `status`; nothing here works one out. A turn (and a session:
  its newest turn's) has three words a run never has: `ended`,
  `unknown`, `dropped`. Only `succeeded` is drawn as a success and only
  `failed` as a failure.
- Live: mount a hook from `live.ts` and the queries stay current.
  `useRunsLive()` is mounted once by the shell (read its state with
  `useLiveState()` for a `LivePill`, which says "Live" only while
  something goes on (`going`) and always says that the stream is down); the workspace mounts
  `useSessionLive({ session_id, namespace })` for a session and
  `useRunLive(id, { enabled, keys })` for a run of no session. A run's row is patched into every cached list
  and into `["run", id]`. A step of a listed run is that patch, never a
  refetch: lists refetch only when a run appears or changes status and
  the list could gain or lose it (`takesNew`, `reshuffles`), at most
  every `LIST_MS` (5 s); the stats at most every `STATS_MS` (30 s) and
  on focus; a run or session page's own data at most once a second.
  Filter options (`q.options(by)`, `["options", by]`) are not live.
  Follow the key shapes at the top of `queries.ts` or the stream
  will not find your query: anything about one run lives under
  `["run", id, …]`, one session under `["session", namespace, id, …]`
  (`sessionKey`): an id is one session in each namespace.
- **Two streams for the whole app, and one more while a session's page
  is on screen; no other** (`hub.ts`).
  A browser gives one host six HTTP/1.1 connections for all its tabs,
  and Chrome keeps the pages it left in its back/forward cache with
  their connections open; streams per component, per tab or per page
  once left the Console unable to send any request. So: no hook opens
  an `EventSource`; they subscribe to the hub (`subscribeRuns`,
  `subscribeApprovals`, `subscribeRunEvents`), which keeps every run's
  row (`/v1/runs/stream?all=1&kinds=run`) and the outbox's approval and
  run events (`/v1/events`: the ledger's transitions, which the trace
  store never sees for a run queued and then cancelled, or admitted
  by another client), in ONE tab (a Web Lock) that hands the frames to the
  others (a BroadcastChannel); closes them on `pagehide` and reopens on
  `pageshow`; and lets a hidden tab refetch once when it is shown.
  `useOutboxState()` says whether the outbox stream is connected: a
  waiting run page looks again every 30 s only while it is not.
  A run row arrives each time a run moves (a step, a tool call, a child
  run), which is what keeps a run or session page current: need
  something live? Listen to the hub and invalidate. `onStale` means
  frames may have been missed: refetch.
  The session's own stream (`subscribeSession`,
  `/v1/sessions/{id}/stream?kinds=session`) says what no run does: a
  call began to wait or was decided, a message was dropped. A hidden tab
  closes it, and coming back refetches: the server repeats none.
- Requests end: `http.ts` fails any request whose whole answer has not come
  within 20 s with a sentence (`ApiError`, code `timeout`). A mutation button is disabled
  only while `isPending`, and shows `error` when it comes back.
- Streams resume by themselves: the browser's EventSource sends
  `Last-Event-ID` on reconnect and the server backfills. After an HTTP
  error, an `overflow` frame, or a reconnect of a stream that had not
  received an `id:` yet (no Last-Event-ID to send) the hooks refetch. Records are
  de-duplicated on (run, kind, pos).

The inventory and the approvals: `q.agentsSummary(since)`, `q.agent(name)`,
`q.tools(since)`, `q.approvals(query)` (one short page, a count),
`q.approvalsList(query)` (the queue: `useInfiniteQuery`, 50 a page by
`offset`, "Load more"), `q.appWaits(query)` (the calls that wait in the
apps' own sessions; a tenant's key may not ask), `q.statsTotal(since)`,
`q.statsAll(by, since)` (model and tool breakdowns count subagent runs),
`q.options(by)` (what a filter's select offers: 30 days, not live).
`useApprovalsLive()` (mounted once by the shell) keeps `["approvals"]`
current from the outbox stream (`streamEvents` in `stream.ts`,
`GET /v1/events`); `useDecidedLive(id, run)` keeps one decided approval
current while its run goes on. `WaitNotice` (`approval/notice.tsx`) in the
top bar says how many calls wait, always in the same place; nothing pops
up over the page.

Runs lists are logical runs (a park and its resumes are one row: the
server's default; `chains=0` would list every run, and `api.runs` never
sends it) and filter on the status as shown (`status`), in a search too: build the query
with `toRunsQuery(search, since)` (`lib/runs.ts`). A search (any of `q`,
`tool`, `model`, `since`, `sort`, `min_cost`, `min_tokens`) is
offset-paged. A list's `total` is exact only with `total_exact`;
otherwise it is an upper bound: say the size with `runsCount(pages,
hasNextPage)` ("50+ runs" until every page is loaded; "· more results
not shown" when the server marked a page `partial`) and read rows
with `runsRows(pages)` (each run once: offset pages can overlap).

Keys and focus: Enter and Space held down press once, on every page
(`lib/held-key.ts`); a component does not guard against it itself. A
dialog gives the focus back to what had it; one opened from a "…" menu,
whose item is gone by then, to the menu's trigger (`useReturnFocus`).
After a link to another page the focus is on `<main>`. A target is at
least 24px high, and every one shows the focus as an outline.

Actions: after a delete, `forget(qc, …)`
(`queries.ts`) drops the run's or session's caches and refreshes every
view that counted it. A detail that throws stays in its own container
(`DetailBoundary`). A step's `request` is a record or a badge: read it
with `stepRequest` / `stepRequestBadge` (`lib/api/steps.ts`).

## URL state (`src/lib/search.ts`)

Every filter, tab and selection is a search param with a validator that
drops what it does not know.

```tsx
export const Route = createFileRoute("/runs/")({ validateSearch: validateRuns, component: RunsPage })
const search = Route.useSearch()
const set = useSetSearch<RunsSearch>(Route.fullPath)
set({ status: "failed" })          // replaces the history entry
set({ span: id }, { push: true })  // a selection the Back button should undo
```

`undefined` removes a key; defaults are never written to the URL. Time
windows are `Range` (`1h | 24h | 7d | 30d`); turn one into `since` with
`sinceOf(range)` inside a `useMemo`, so the query key stays stable.
Validators already exist for the overview (`range`, `by`), the runs
list (every filter, `sort`), the workspace
(`view`, `turn`, `run`, `step`, `call`; a session also `namespace`), agents (`tab`, `range`; `v` on one
agent), approvals (`id`, `status`: none is the calls that wait, `agent`, `tool`, `run`) and a raw
trace (`span`).

## Waterfall: lanes and kinds

Colour is the **agent**, not the kind (`src/lib/lanes.ts`, tokens in
`styles.css`):

| Token | Use | Classes |
|---|---|---|
| `--lane-1` … `--lane-6` | agents, in order of first appearance; the root run is lane 1: blue, orange, aqua, violet, green, magenta | `bg-lane-N` (solid: model calls), `bg-lane-N-dim` (tool calls, summary bars), `text-lane-N`, `border-lane-N` |
| `--lane-0` | neutral: what is not an agent's work (stock OTel spans, the wait on a person), and a run past the sixth | `bg-lane-0`, `bg-lane-0-dim`, `text-lane-0`, `border-lane-0` |
| `--span-waiting` | waiting on a person: `span-hatch` (diagonal hatch outline on neutral) | `span-hatch` |
| `span-unknown` | nobody recorded how the call ended: dashed, hatched the other way, on `--lane-0` | `span-unknown` |
| `--span-failed` | failed: danger pill, `--span-failed-foreground` for the ✕ | `bg-span-failed text-span-failed-foreground` |
| `--span-slowest` | the "Slowest" badge | `bg-span-slowest-muted text-span-slowest` |

`assignLanes(spans, rootRunId)` gives each run id its `Lane`
(`{solid, dim, text, border}`): the root lane 1, the others 2..6 in the
order they first appear. The hue order is fixed and never cycles: it
passes the colour-blind checks for neighbouring lanes in light and dark
(the first three for any pair). A run past the sixth is neutral.

Row names (`trace-waterfall/model.ts`): a model call is "Model call" with
what it did as the one muted word ("asked for 2 calls", "answered", else
the short model name); the calls it asked for are the rows under it, by
the tool's name, with its source only when that is not the app. A call
that waited for a person is one row: hatched while it waited, then its
own bar. A refused call (`spanDenial`) has "refused" as its muted word, and
"did not run" for a time when it never started; it is neither a failure
nor, then, a tool call that is counted.

Kind is carried by icon and bar style (`src/lib/span-kind.ts`,
`SPAN_KINDS[kind]` → `{label, icon, bar, legend}`):

| Kind | Icon (lucide) | Bar style | From |
|---|---|---|---|
| agent | `Bot` | `summary`: its children's segments on one line | `gen_ai.operation.name = invoke_agent` |
| model | `Sparkles` | `solid` pill in the lane hue | any other `gen_ai.operation.name` (`chat`) |
| tool | `Wrench` | `dim`: the lane hue dimmed, shorter | `execute_tool` |
| handoff | `CornerDownRight` | `dim`, plus a connector in the child's hue | `execute_tool` with `weft.tool.origin = subagent` |
| waiting | `Hourglass` | `hatch` | a tool call the run is parked on (`spanKind(span, true)`) |
| failed | `OctagonX` | `failed`: danger pill with ✕, name in red | span `status = error`, a denied call excepted |
| unknown | `CircleHelp` | `unknown`: dashed and hatched, "outcome unknown", never red | `TraceInput.unknown` |
| other | `Circle` | `thin` neutral bar | no `gen_ai.operation.name` (a stock OTel span) |

`spanKind(span, waiting?)`, `spanLabel(span)` (the name) and
`spanSecondary(span)` (the one muted word after it) are the readers.
`SPAN_KIND_ORDER` is the footer legend. Spans come from
`q.spans(runId)` (`tree=1`: every descendant run's spans, each with its
`run_id`).

## Waterfall: the component

`src/components/console/trace-waterfall/` draws any set of spans: a run
(with its chain and child runs), a session turn, a raw trace.

```tsx
import { TraceWaterfall, useTraceView } from "@/components/console/trace-waterfall"

<TraceWaterfall
  id="trace"                      // names the remembered name-column width
  trace={{ spans }}
  selected={search.span}
  onSelect={(spanId) => set({ span: spanId })}   // undefined: Esc
/>

// A page that also needs the rows (the workspace's Timeline maps each to
// a step or a call):
const view = useTraceView(trace)  // { model, scale, stats, live, … }
<TraceWaterfall view={view} selected={…} onSelect={…} />
```

| Prop | Meaning |
|---|---|
| `trace: TraceInput` | The data. Or pass `view`. |
| `view: TraceView` | From `useTraceView(trace)`, when the page reads `view.stats` too. |
| `measure` | What a bar's length is: `time` (default), `tokens` or `cost`. The last two are a share of the largest bar shown. A tool has an empty row, an agent whose steps are open has its sum written and no bar, and what is not known says "tokens unknown" or "cost unknown" and has no bar. |
| `selected`, `onSelect(id \| undefined)` | The selected row is URL state (a raw trace: `?span=`; the workspace: its step and call). The id is a span id; a folded handoff answers to both its spans' ids. |
| `strip` | Draw a stat strip inside the container (a raw trace). |
| `empty` | What to say when there are no spans yet. |
| `stream` | The live stream's state, for the pill, while `trace.running`. |
| `autoFocus` | Take the keyboard on mount. |

`TraceInput`: `spans` (flat, as `GET /v1/runs/{id}/spans?tree=1&chain=1`
returns them), `rootRunId` (absent for a raw trace: neutral rows, nothing
folded), `chain` (the run ids that are one logical run, oldest first),
`waits` (`{run?, from, to|null, decided?}` in epoch ms: each is drawn as
hatched and, past 2 s, cut out of the ruler with its true length
written), `live`
(calls in flight that have no span yet), `liveRuns` (child runs known by
their run row and not by an agent span yet: each gets its agent row, and
its calls hang under it), `unknown` (calls nobody recorded the outcome of: their span is marked
unknown however it ended; with no span they get a row, and with no
`start` it says that nothing records one), `compactions`, `costs` (by run
id: the label after an agent's bar), `stepCosts` (a model call's cost by
`<run id>/<step>`, for `measure="cost"`), `root` (stands in until the root
span arrives), `running`. `session/timeline-input.ts` (`timelineOf`)
makes one of a page of a turn's steps.

What it does by itself: nests by `parent_span_id`; folds a handoff's tool
call and child agent into one row; puts the calls a model call asked for
under it, each with a line from it; draws a model call's attempts as
pieces of its bar, a failed one red with ✕; marks the slowest call only
when it stands out (five calls or more, a second or more, twice the next
one); sizes the name column
to its names until the divider is dragged (drag, ←/→, Home/End;
double-click fits the names again; the width is remembered per `id`);
puts a bar's label where it stays inside the chart and clear of a cut;
under 480 px keeps names and short labels only; folds a chain into
one root; lanes and kinds as above; summary bars; sticky agent rows;
the agents a subagent started begin folded; search (⌘F);
legend filter, with the agents' colours; zoom (ctrl+wheel or pinch, drag
on the ruler, + and -; 0 or a double-click resets, ⇧← ⇧→ move along); ↑↓
←→ Enter Esc; windowed rows (10,000 steps scroll with no task over
50 ms). The pure parts (`model.ts`, `scale.ts`, `measure.ts`) are tested in
`src/test/waterfall.test.ts` and `waterfall-render.test.tsx`.

## The workspace: a session or a run

A session is one page (`src/routes/sessions/$sessionId.tsx`,
`components/console/session/`): the head (its state in one sentence, the
recorded reason, one button to what needs a look), the outline (issues, a
box that finds a step, every turn with its steps), the middle
(Conversation, Timeline, Agents when an agent ran below it, Records) and
the inspector (everything recorded of what
is chosen). `/runs/$runId` leads there, to the run's turn and step
(`lib/run-place.ts`); a run of no session is drawn by the same page as one
turn (`run-workspace.tsx`, `run-turn.ts`).

- **What is chosen is the address**: `?turn=&run=&step=&call=`, or
  `?agent=` (a node of the family), or `?record=` (its position from 0)
  (`Selection`, `lib/search.ts`). `useWorkspace()` gives it with
  `choose(at)`; every part that shows a place carries `placeId(at)` as
  `data-place`. Steps are counted from 0 in the address and the API and
  shown from 1 (`stepLabel`): "2.3" is the third step of turn 2.
- **Words** are in `words.ts` (`headline`, `outcomeOf`, `issueTitle`).
  Nothing is guessed: a call without a recorded end "may have happened"
  and is never said to have failed; an unknown cost says so. A call a
  person did not allow is "refused", everywhere.
- **A recorded error** beside a step's label goes through `reasonOf`
  (`model.ts`): the runtime counts steps from 0. Where it is read in full,
  `RecordedError` keeps the text as recorded one click away.
- **The family** (`q.family`, `family.ts`) is the session or run with every
  agent above and below it. The head, the problems, the path over the tabs
  and the Agents tab (`agents.tsx`) all read it; `messageOf` is the user's
  message an agent worked for (`u`). To another page go with `visit`: it
  sets the focus there.
- **Records** (`records.tsx`, `lib/api/entries.ts`) are what the session
  itself recorded, 200 at a time; `markText` says each in words, and a
  kind it does not know is said to be unknown and shown as it was written.
- **Steps are read a page at a time** (`useSteps`, `lib/api/steps.ts`): a
  window of the turn's step lines, kept under one key for every reader.
  It is read again when its `revision` moves (`TurnItem.revision`): all
  readers must pass the same one, or each makes the other read again.
- **Problems and waits** in the order of the page: `walk.ts`; the keys
  `n` and `w` go through them, `u` goes to the user's message, `/` goes to the find box, Esc clears.
- Narrower than 1000 px the outline, and than 720 px the inspector, is a
  drawer; it is the page's own width that counts.

A session is named by its id and its namespace together (`SessionRef`):
every call, key and link (`sessionLink`, `lib/search.ts`) carries both.
`q.conversationWindow(session)` is the page's main query: the newest 20
turns (`GET /v1/sessions/{id}/conversation?tail=1`) and, in the same
cached list, the earlier pages the person loaded. A refetch (every live tick) reads the
tail only and `mergeTail` puts it at the end of what is loaded;
"earlier turns" reads `loadEarlier` once and `mergeEarlier` puts it on
top (`lib/api/sessions.ts`). A session row's `turns` are turns as a
person counts them, however many runs each took. `q.session(session)`
is the session's own row, for the totals.
`session/model.ts` is the logic of the turns, without React and tested on
captured documents (`src/test/session.test.ts`):

| Function | Answers |
|---|---|
| `summaryParts(turn, now)` | The collapsed line: `4 steps · 3 tools · 10.5s · $0.01`. |
| `turnNote(turn, endedBy?)` | In words, why a turn has no reply (failed, cancelled, ended early, unknown, dropped, rolled back, running). |
| `turnMarkers(turn)` | The one-line markers of a turn, each thing told once: a call a decision was asked for and what came of it, from the turn's `waits` ("Waited 3.0s · refund approved by Support desk (API key)"; an edited call and the approval that went on from it are one line; no wait wording under 100 ms), a grant, a steered message with its text, compactions, forks, subagent sessions. Records that repeat the turn's closing sentence are not lines. |
| `openCalls(turn)` | What the turn waits for now: each call, how many must approve, when it expires, and the decision to take, or, when `answer.here` is not true, who can take it. |
| `buildItems(view, { forkedFrom })` | The page's items in order: "earlier turns", where a fork came from, turns, session-level records, and a line per range of turns the server holds no record of. A turn is shown by its position (1, 2, 3…) and linked (`?turn=`) by its `key`. |
| `outcomeStrip(sessionRow)` | The list's dots, one per turn. |

`timeline-input.ts` (`timelineOf`) makes the waterfall of a page of a
turn's steps: its runs are one root row, and each row has its place in the
page. What the server names in `not_recorded` is said as that, never
guessed.

`OutcomeStrip`, `MarkerLine` and `SessionLink` are reusable; a new mark
kind gets its line in `markText`.
`WEFTBASE_API=http://127.0.0.1:7341 bunx vite dev --port 3141` points
the dev proxy at a server on another port.

## Running against real data

```sh
# repo root: a server on :7331 with scripted runs, a new one every 4 s
go run ./examples/demo
# console/app: Vite on :3000, proxying /v1 and /otlp to :7331
bun run dev
```

Open the sign-in link the demo prints for `http://localhost:3000`
(`/#signin=…`, one use, 15 minutes). If :3000 is taken:
`go run ./examples/demo -console http://localhost:3111` and
`bunx vite dev --port 3111`. `weftbase dev` works the same way with your
own agents. Gates: `bun run typecheck && bun run lint && bun run test &&
bun run build && bun run budget && bun run vocab`.
