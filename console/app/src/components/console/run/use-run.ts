// Everything the run page reads, in one hook: the run with its chain
// (a park and its resumes are one run; a queued run is answered from the
// ledger before its first span), the live stream, and the input of the
// trace waterfall.

import { useQuery, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import type { CostLike } from "@/lib/format"
import { billOf } from "@/lib/runs"
import type {
  LiveCall,
  LiveRun,
  TraceInput,
} from "@/components/console/trace-waterfall"
import { chainQuery, inFlightQuery, runningChildren } from "@/lib/api/chain"
import type { ChainView } from "@/lib/api/chain"
import { actorText, useMe } from "@/lib/actor"
import type { ActorLike } from "@/lib/actor"
import { isNotFound } from "@/lib/api/errors"
import { useOutboxState, useRunLive } from "@/lib/api/live"
import { q } from "@/lib/api/queries"
import type { StreamState } from "@/lib/api/stream"
import type {
  PosEvent,
  RunDetail,
  RunRow,
  RunStatus,
  Span,
} from "@/lib/api/types"

export interface RunVersion {
  id?: string
  number?: number
  labels: string[]
  resolvedVia?: string
  /** The run's manifest is not the one its version registered. */
  drift: boolean
}

export interface RunData {
  id: string
  chain: ChainView | undefined
  status: RunStatus | undefined
  /** In the ledger, not in the trace store yet: no span has arrived. */
  queued: boolean
  running: boolean
  stream: StreamState
  error: unknown
  trace: TraceInput
  version: RunVersion
}

const num = (v: unknown) => (typeof v === "number" ? v : undefined)
const str = (v: unknown) => (typeof v === "string" && v ? v : undefined)

/** liveCalls reads a running run's events for the calls that have
 * started and have no span yet (a span is reported when its call ends). */
export function liveCalls(
  runId: string,
  model: string | undefined,
  events: readonly PosEvent[],
  spans: readonly Span[]
): LiveCall[] {
  const done = new Set<string>()
  for (const s of spans) {
    if (s.run_id !== undefined && s.run_id !== runId) continue
    const step = num(s.attrs["weft.step.index"])
    const op = s.attrs["gen_ai.operation.name"]
    if (op === "execute_tool")
      done.add(`tool:${step}:${str(s.attrs["gen_ai.tool.call.id"])}`)
    else if (op !== "invoke_agent") done.add(`model:${step}`)
  }
  let step: number | undefined
  let modelOpen: { step: number; start: number } | undefined
  const tools = new Map<string, LiveCall>()
  for (const e of events) {
    const ev = e.event
    const t = Date.parse(e.time)
    switch (ev.type) {
      case "step_start":
        step = num(ev.index)
        if (step !== undefined) modelOpen = { step, start: t }
        break
      case "tool_start": {
        modelOpen = undefined
        const callId = str(ev.call_id) ?? ""
        tools.set(`${step}:${callId}`, {
          runId,
          kind: "tool",
          label: str(ev.name) ?? "tool",
          start: t,
          step,
          callId,
        })
        break
      }
      case "tool_finish":
        tools.delete(`${step}:${str(ev.call_id) ?? ""}`)
        break
      case "step_finish":
      case "run_finish":
        modelOpen = undefined
        if (ev.type === "run_finish") tools.clear()
        break
    }
  }
  const out: LiveCall[] = []
  if (modelOpen && !done.has(`model:${modelOpen.step}`))
    out.push({
      runId,
      kind: "model",
      label: model ?? "model",
      start: modelOpen.start,
      step: modelOpen.step,
    })
  for (const c of tools.values())
    if (!done.has(`tool:${c.step}:${c.callId}`)) out.push(c)
  return out
}

/** liveRunOf: a child run's row as the waterfall's stand-in for its
 * agent span. A child's id is `<parent>/<step>/<call>`. */
export function liveRunOf(row: RunRow): LiveRun {
  const step = Number(row.id.split("/").at(-2))
  const { status } = row
  const over = status !== "running" && status !== "queued"
  return {
    runId: row.id,
    parentRunId: row.parent_run_id,
    callId: row.parent_call_id || undefined,
    step: Number.isInteger(step) ? step : undefined,
    label: row.agent,
    model: row.model.name || undefined,
    start: Date.parse(row.started),
    end: over ? Date.parse(row.finished ?? row.last_seen) : undefined,
    failed: status === "failed",
  }
}

/** versionOf: the version a run (with its resumes, oldest first) is on
 * now, and how that version was chosen. A resume is admitted with a pin
 * to the version the parked run ran: the choice was made by the first
 * run on it. */
export function versionOf(runs: readonly RunDetail[]): RunVersion {
  const run = runs.at(-1)
  const v = run?.agent_version
  return {
    id: v?.id,
    number: v?.number,
    labels: v?.labels ?? [],
    resolvedVia: runs.find((r) => r.agent_version?.id === v?.id)?.resolved_via,
    drift: !!run?.manifest_drift,
  }
}

/** isQueued: the ledger has the run and no span has arrived yet. (A
 * ledger-only run that is over is one whose trace was deleted.) */
const isQueued = (c: ChainView) =>
  c.last.ledger_only === true &&
  (c.status === "queued" || c.status === "running")

/** chainRefetch: how often the run page reads its chain again by
 * itself. A queued run is in the ledger only: every second until its
 * trace arrives. A waiting run is told of its decision by the outbox
 * stream (the resume is a ledger event of this chain, which useRunLive
 * hears); only while that stream is not connected does it look every
 * 30 s. */
export function chainRefetch(
  d: ChainView | undefined,
  events: StreamState
): number | false {
  if (!d) return false
  if (isQueued(d) || d.last.settling) return 1000
  return d.status === "waiting" && events !== "live" ? 30_000 : false
}

export function useRun(id: string): RunData {
  const qc = useQueryClient()
  const me = useMe()
  const outbox = useOutboxState()
  const chainQ = useQuery({
    ...chainQuery(id),
    retry: (n, e) => !isNotFound(e) && n < 2,
    refetchInterval: (query) => chainRefetch(query.state.data, outbox),
  })
  const chain = chainQ.data
  const lastId = chain?.last.id ?? id
  const status = chain?.status
  const queued = !!chain && isQueued(chain)
  const running = status === "running" || status === "queued"

  // The chain is cached under the id in the address; the run that moves
  // is its newest. While it waits, the run to watch for is the one that
  // will continue it (its row names this one as `resumed_from`).
  const stream = useRunLive(lastId, {
    enabled: !!chain && !queued && (running || status === "waiting"),
    keys: lastId === id ? [id] : [id, lastId],
  })

  // The last spans of a run (its root among them) are written a moment
  // after its row says it ended, when the stream has already closed:
  // read once more, twice.
  const wasRunning = React.useRef(false)
  React.useEffect(() => {
    const ended = wasRunning.current && !running
    wasRunning.current = running
    if (!ended) return
    const again = () =>
      void qc.invalidateQueries({ queryKey: ["run", id, "chain"] })
    const timers = [setTimeout(again, 1200), setTimeout(again, 4000)]
    return () => timers.forEach(clearTimeout)
  }, [running, qc, id])

  const eventsQ = useQuery({
    ...q.events(lastId),
    enabled: !!chain && status === "running" && !queued,
  })

  // Child runs that are going: their rows and events, read again when
  // the runs stream says one of them moved (no timer of its own).
  const childrenGoing = React.useMemo(
    () => (chain && status === "running" ? runningChildren(chain) : []),
    [chain, status]
  )
  const inFlightQ = useQuery({
    ...inFlightQuery(id, childrenGoing),
    enabled: childrenGoing.length > 0,
    placeholderData: (prev) => prev,
  })
  const inFlight = childrenGoing.length > 0 ? inFlightQ.data : undefined

  const live = React.useMemo(() => {
    if (!chain || status !== "running") return []
    const calls = liveCalls(
      lastId,
      chain.last.model.name,
      eventsQ.data?.events ?? [],
      chain.spans
    )
    for (const r of inFlight?.runs ?? []) {
      const events = inFlight?.events[r.id]
      if (events)
        calls.push(...liveCalls(r.id, r.model.name, events, chain.spans))
    }
    return calls
  }, [chain, status, lastId, eventsQ.data, inFlight])

  // Every child run takes a row from its run row until its agent span
  // is stored (the waterfall drops the stand-in when the span is there).
  const liveRuns = React.useMemo(() => {
    if (!chain) return []
    const rows = new Map<string, RunRow>()
    for (const r of chain.runs) for (const c of r.children) rows.set(c.id, c)
    for (const r of inFlight?.runs ?? []) if (!rows.has(r.id)) rows.set(r.id, r)
    const stored = new Set<string>()
    for (const s of chain.spans)
      if (s.run_id && s.attrs["gen_ai.operation.name"] === "invoke_agent")
        stored.add(s.run_id)
    return [...rows.values()].filter((r) => !stored.has(r.id)).map(liveRunOf)
  }, [chain, inFlight])

  const trace = React.useMemo<TraceInput>(() => {
    if (!chain) return { spans: [], rootRunId: id }
    const costs = new Map<string, CostLike>()
    const head = chain.runs[0]
    costs.set(head.id, chain.totals.cost)
    for (const r of chain.runs)
      for (const c of r.children) costs.set(c.id, billOf([c]))
    return {
      spans: chain.spans,
      rootRunId: head.id,
      chain: chain.runs.map((r) => r.id),
      waits: chain.waits.map((w) => ({
        run: w.run,
        from: w.from,
        to: w.to,
        decided: describeWait(w, me),
      })),
      live,
      liveRuns,
      compactions: chain.runs.flatMap((r) =>
        r.compactions.map((c) => ({ ...c, run_id: r.id }))
      ),
      costs,
      root: queued
        ? undefined
        : {
            label: head.agent,
            secondary: head.model.name || undefined,
            started: Date.parse(head.started),
          },
      running: status === "running" && !queued,
    }
  }, [chain, id, live, liveRuns, status, queued, me])

  return {
    id,
    chain,
    status,
    queued,
    running,
    stream,
    error: chainQ.error,
    trace,
    version: versionOf(chain?.runs ?? []),
  }
}

/** describeWait: "issue_refund approved by you", for a wait that
 * ended. `me` is the signed-in principal (useMe). */
export function describeWait(
  w: ChainView["waits"][number],
  me?: ActorLike
): string | undefined {
  if (w.to === null) return undefined
  const calls = w.approvals.map((a) => `${a.tool} ${a.status}`).join(", ")
  const names = [
    ...new Set(w.decidedBy.map((a) => actorText(a, me)).filter(Boolean)),
  ]
  const who = names.length > 0 ? ` by ${names.join(", ")}` : ""
  return `${calls || "Decided"}${who}`
}
