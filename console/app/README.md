# Weftbase Console

The operator UI for Weftbase: a TanStack Start SPA (no SSR, the shell is
prerendered), TanStack Router file routes, TanStack Query, shadcn on the
radix base, Bun, TypeScript strict. The build goes to `../dist`, which
`console/console.go` embeds.

Created with:

```sh
bunx --bun shadcn@latest init --preset b7BFgTjg8 --base radix --template start --pointer
```

## Commands

```sh
bun install
bun run dev        # Vite on :3000; proxies /v1 and /otlp to weftbase dev on :7331
bun run build      # SPA build, then scripts/clean-dist.ts writes ../dist (deterministic, with csp.json)
bun run typecheck
bun run lint       # also: no fetch outside src/lib/api, no colour literals, no server functions
bun run test       # Vitest: API layer on golden fixtures, streams, routes, no token in URLs, primitives
bun run vocab      # retired words: Studio, panel, playground, devtools
bun run budget     # ../dist must stay at or under 800 KiB gzip
```

## Layout

Read `CONVENTIONS.md` before building a screen: the primitives, the
density recipes, the query and stream pattern, URL state and the
waterfall's lane and kind maps.

- `src/styles.css`: the Weftbase design system theme, compact (13px
  text, 28px controls, 32px rows), light and dark, with the waterfall's
  lane tokens. The only place colour values live.
- `src/components/ui/`: shadcn components, restyled to the compact theme.
- `src/components/console/`: the shell, the auth gate and the shared
  primitives (`PageHeader`, `FilterBar`, `DataTable`, `StatStrip`,
  `StatusBadge`, `EmptyState`, `ErrorState`, `CopyId`, `JsonView`,
  `RelativeTime`, `SplitPane`, the command menu).
- `src/lib/api/`: the `/v1` layer on the real server. `types.ts` (wire
  types), `http.ts` (the client, the only file that calls `fetch`),
  `stream.ts` (SSE, the only file that opens an `EventSource`), `hub.ts`
  (the app's two streams, shared by every screen and tab, and the open
  session page's own),
  `queries.ts` (TanStack Query options), `live.ts` (streams wired into
  the query cache), `status.ts` (the one status mapping), `auth.ts` (the
  sign-in link). There is no mock client: the Console shows what the
  server returns.
- `src/lib/search.ts`: URL search schemas; every view and selection is a URL.
- `src/test/fixtures/`: copies of the server's goldens
  (`api/http/v1/testdata/v1`) and answers of `/v1` over the demo's runs,
  the only data tests use. `make console-fixtures` writes them all;
  `make console-check` fails when one is not what the server answers.
- Fonts (Geist, Geist Mono) are self-hosted from `public/fonts`: the
  Latin files of `@fontsource-variable/geist` and `geist-mono` 5.3.0,
  each with that package's licence beside it (`<name>.LICENSE.txt`).
- `scripts/licenses.ts` writes `../dist/licenses.txt`: the licences of
  every package in the build and of the fonts. The build fails, with the
  package's name, on a package without a licence text and on a licence
  that is not permissive. `licenses/` holds the text of a package that
  is published without one, for exactly that version, from its own
  repository (`react-remove-scroll-bar`:
  <https://github.com/theKashey/react-remove-scroll-bar/blob/master/LICENSE>).

## Running against a server

`go run ./examples/demo` (repo root) serves real, scripted data on
:7331; `bun run dev` proxies to it. Open the sign-in link it prints
(`/#signin=…`): the Console exchanges the one-time token for the
HttpOnly `wb_session` cookie and removes it from the address. Without a
session the Console shows a signed-out screen where the link can be
pasted.

## Screens

Overview (tiles, runs by outcome, Needs attention, the Breakdown table,
one window switch), Runs (chains folded, "+ Filter", sortable headers,
the Traces tab), Agents (the inventory, the Tools tab, an agent's
capabilities, versions and Move label), Approvals (the queue and the
card of the call that is shown) and Settings are complete and live, as are the command menu
(⌘K) and the shortcuts sheet (`?`). A session
(`src/routes/sessions/$sessionId.tsx`, parts in
`src/components/console/session/`) is one page: an outline of its turns
and steps, the conversation or its timeline
(`src/components/console/trace-waterfall/`), and an inspector with
everything recorded of the step or the call that is chosen. A link to a
run (`src/routes/runs/$runId.tsx`) opens its session at the run's step; a
run of no session has the same page. A raw trace
(`src/routes/traces/$traceId.tsx`) is the timeline alone. "New run" is `src/components/console/new-run.tsx`.
"Compare with…" in a run's menu puts two runs side by side, step by step
(`src/routes/runs/$runId_.compare.tsx`, `src/lib/compare.ts`, on
`GET /v1/diff`).

## Left out on purpose

Variants, matrices and experiments of the old try-it page; re-executing
a run (edit and run again, run again from a step, rerun a child); save
as test; breakpoints; the runtimes page; the in-page embed; comparing
more than two runs; the loop and agent graph views and the "order"
scale; the critical-path flag; the live "peek" pane; per-browser pricing
edits; the glossary; the Audit page (no backend yet). The server has no
routes for most of these, and each made the debugging view harder to
read.
