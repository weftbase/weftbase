// A chain: one logical run across parks. A run that waits on a person
// ends ("parked"); the decision starts a second run that continues it.
// The Console shows the chain as ONE run with the waits between its
// runs, whichever run's id is in the address.
//
// The server does the stitching: the run carries `chain` (the runs, the
// totals, the waits) and GET /v1/runs/{id}/spans?tree=1&chain=1 answers
// with every run's spans. loadChain reads both into a ChainView, which
// the Compare page takes.

import { queryOptions } from "@tanstack/react-query"

import type { CostLike } from "../format"
import { billOf } from "../runs"
import { api } from "./http"
import type {
  Actor,
  Approval,
  Hole,
  RunDetail,
  RunRow,
  RunStatus,
  Span,
  SpansDoc,
  Usage,
  WaitDoc,
} from "./types"

/** One wait on a person, in milliseconds since the epoch. */
export interface ChainWait {
  /** The run that parked. */
  run: string
  resumedBy?: string
  from: number
  /** null while the wait lasts. */
  to: number | null
  /** The calls waited on, as the server records them. */
  approvals: Approval[]
  /** Who decided, as the server names them (print with actorText). */
  decidedBy: Actor[]
}

export interface ChainTotals {
  started: string
  finished: string | null
  /** First start to last end; null while the chain is open (the page
   * measures to now). */
  durationMs: number | null
  waitingMs: number
  steps: number
  usage: Usage
  /** The whole bill: its runs' own model calls and their subagents'. */
  cost: CostLike
}

export interface ChainView {
  /** The run the address names. */
  run: RunDetail
  /** Every run of the chain, oldest first (one when nothing parked). */
  runs: RunDetail[]
  /** The newest run: its state is the chain's state. */
  last: RunDetail
  status: RunStatus
  spans: Span[]
  holes: Hole[]
  waits: ChainWait[]
  totals: ChainTotals
}

const ms = (t: string) => Date.parse(t)

function waitOf(w: WaitDoc): ChainWait {
  return {
    run: w.run,
    resumedBy: w.resumed_by,
    from: ms(w.from),
    to: w.to ? ms(w.to) : null,
    approvals: w.approvals,
    decidedBy: w.decided_by,
  }
}

/** viewOf assembles a ChainView from what the server returned. */
export function viewOf(
  id: string,
  runs: RunDetail[],
  spans: Span[],
  holes: Hole[],
  waits: WaitDoc[]
): ChainView {
  const first = runs[0]
  const last = runs[runs.length - 1]
  const chain = (runs.find((r) => r.id === id) ?? last).chain
  const status = (chain ?? last).status
  // Of the runs themselves: a run's own chain would count the others twice.
  const cost = billOf(runs.map((r) => ({ ...r, chain: undefined })))
  const open =
    status === "running" || status === "waiting" || status === "queued"
  return {
    run: runs.find((r) => r.id === id) ?? last,
    runs,
    last,
    status,
    spans,
    holes,
    waits: waits.map(waitOf),
    totals: chain
      ? {
          started: chain.started,
          finished: chain.finished,
          durationMs: open ? null : chain.duration_ms,
          waitingMs: open
            ? waits.reduce((n, w) => n + (w.to ? ms(w.to) - ms(w.from) : 0), 0)
            : chain.waiting_ms,
          steps: chain.steps,
          usage: chain.usage,
          cost,
        }
      : {
          started: first.started,
          finished: last.finished,
          durationMs:
            open || !last.finished
              ? null
              : ms(last.finished) - ms(first.started),
          waitingMs: 0,
          steps: last.steps,
          usage: last.usage,
          cost,
        },
  }
}

/** loadChain reads the run at `id` with the rest of its chain. */
export async function loadChain(id: string): Promise<ChainView> {
  const run = await api.run(id)
  const ids = run.chain?.runs.map((r) => r.id) ?? [id]
  const [doc, ...runs] = await Promise.all([
    // A queued run is in the ledger only: it has no spans to read yet.
    run.ledger_only
      ? Promise.resolve<SpansDoc>({ spans: [] })
      : api.runTimeline(id),
    ...ids.map((rid) => (rid === id ? Promise.resolve(run) : api.run(rid))),
  ])
  return viewOf(
    id,
    runs,
    doc.spans,
    doc.holes ?? [],
    doc.waits ?? run.chain?.waits ?? []
  )
}

/** The chain of a run. Under ["run", id, …], so the run's stream keeps
 * it current (live.ts). */
export const chainQuery = (id: string) =>
  queryOptions({
    queryKey: ["run", id, "chain"],
    queryFn: () => loadChain(id),
  })

// ── Steps of a chain ────────────────────────────────────────────────
// For the reader the chain is one run, so its steps are numbered
// through from 0: the resume's first step follows the parked run's last.
// A run's own index (its events, its requests, its spans, its step
// route) starts at own_first_step, which a weft session counts on from
// the run before it.

/** ownFirstStep: the index a run gives its own first step. */
export const ownFirstStep = (r: Pick<RunRow, "own_first_step">) =>
  r.own_first_step ?? 0

/** stepsBefore: how many steps the chain took before run `runId`;
 * undefined for a run that is not of the chain. */
export function stepsBefore(
  chain: ChainView,
  runId: string | undefined
): number | undefined {
  let before = 0
  for (const r of chain.runs) {
    if (r.id === runId) return before
    before += r.steps
  }
  return undefined
}
