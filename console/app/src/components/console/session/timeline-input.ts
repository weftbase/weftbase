// A page of a turn's steps as the waterfall draws it. A turn is one
// trace to the reader however many runs it took, so its runs are one
// root row. Pure.

import type {
  TraceInput,
  TraceNode,
} from "@/components/console/trace-waterfall"
import type {
  LiveCall,
  LiveRun,
  TraceWait,
  UnknownCall,
} from "@/components/console/trace-waterfall/model"
import type {
  ConversationTurn,
  RunCompaction,
  RunRow,
  Span,
  StepLine,
  StepLines,
} from "@/lib/api/types"
import type { CostLike } from "@/lib/format"
import { billOf } from "@/lib/runs"
import type { Selection } from "@/lib/search"

import { callStories, heldMarker } from "./model"

/** turnWaits: the times the turn stood still for a decision. Calls of
 * one step wait together: one row, until the last is closed. A call no
 * record says when it was asked, or when it was closed, has no row. */
function turnWaits(
  turn: Pick<ConversationTurn, "waits" | "started">
): TraceWait[] {
  const out = new Map<string, TraceWait>()
  for (const story of callStories(turn.waits)) {
    const w = story[story.length - 1]
    const from = Date.parse(story[0].requested_at ?? "")
    const open = w.state === "waiting"
    const to = open ? null : Date.parse(w.closed_at ?? "")
    // A subagent session's own wait is on that session's page.
    if (w.session_id || Number.isNaN(from) || Number.isNaN(to ?? 0)) continue
    const said = open ? undefined : heldMarker(story, turn.started).text
    const key = `${w.run_id}/${w.step}`
    const with_ = out.get(key)
    out.set(key, {
      run: w.run_id,
      from: Math.min(from, with_?.from ?? from),
      to:
        to === null || with_?.to === null
          ? null
          : Math.max(to, with_?.to ?? to),
      decided: [with_?.decided, said].filter(Boolean).join(", ") || undefined,
    })
  }
  return [...out.values()]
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

const isAgent = (s: Span) => s.attrs["gen_ai.operation.name"] === "invoke_agent"

export interface Timeline {
  trace: TraceInput
  /** What a row is in the page: the choice it makes. */
  placeOf: (n: TraceNode) => Selection | undefined
  /** The calls that ended, but no record says when: they have no row. */
  untimed: { name: string; at: Selection }[]
}

export function timelineOf({
  turn,
  page,
  nested,
  compactions,
}: {
  turn: ConversationTurn
  /** A page of its steps, with their spans. */
  page: StepLines
  /** The runs its calls started, at any depth. */
  nested: readonly RunRow[]
  compactions: readonly (RunCompaction & { run_id?: string })[]
}): Timeline {
  const { steps } = page
  const spans = page.spans ?? []
  // The turn's runs, every attempt included, in the order of its steps.
  const runs = [...new Set(steps.flatMap((s) => [...s.restarts, s.run_id]))]
  const ahead = stepsAhead(page, runs)
  const own = (run: string, step: number) => step - (ahead.get(run) ?? 0)

  const live: LiveCall[] = []
  const unknown: UnknownCall[] = []
  const untimed: Timeline["untimed"] = []
  for (const s of steps) {
    const at = { runId: s.run_id, step: own(s.run_id, s.step) }
    if (s.status === "running" && s.calls.length === 0 && s.started)
      live.push({
        ...at,
        kind: "model",
        label: s.model.requested || turn.model?.name || "model",
        start: Date.parse(s.started),
      })
    for (const c of s.calls) {
      const call = {
        ...at,
        kind: "tool" as const,
        label: c.name,
        callId: c.call_id,
      }
      if (c.status === "running" && c.started)
        live.push({ ...call, start: Date.parse(c.started) })
      if ((c.status === "ok" || c.status === "error") && !c.started)
        untimed.push({ name: c.name, at: { step: s.step, call: c.call_id } })
      if (c.status === "unknown")
        unknown.push({
          ...call,
          start: c.started ? Date.parse(c.started) : undefined,
        })
    }
  }

  // A run started by a call of the page, or under one: it has a row from
  // its own row until its agent span is stored.
  const stored = new Set(spans.filter(isAgent).map((s) => s.run_id))
  const started = steps.flatMap((s) =>
    s.calls.flatMap((c) => (c.child?.run_id ? [c.child.run_id] : []))
  )
  const here = nested.filter((r) =>
    started.some((id) => r.id === id || r.id.startsWith(`${id}/`))
  )
  const costs = new Map<string, CostLike>(here.map((r) => [r.id, billOf([r])]))
  const whole = page.prev_from === null && page.next_from === null
  const from = Date.parse(steps.at(0)?.started ?? turn.started)
  const to =
    page.next_from === null
      ? Infinity
      : Date.parse(steps.at(-1)?.finished ?? "")
  if (runs.length > 0) costs.set(runs[0], whole ? turn : costOf(steps))
  const inPage = (t: number) => whole || (t >= from && t <= to)

  return {
    trace: {
      spans,
      rootRunId: runs.at(0),
      chain: runs,
      waits: turnWaits(turn).filter((w) => inPage(w.from)),
      live,
      unknown,
      liveRuns: here
        .filter((r) => r.parent_run_id && !stored.has(r.id))
        .map(liveRunOf),
      compactions: whole ? compactions : [],
      costs,
      part: !whole,
      stepCosts: new Map<string, CostLike>(
        steps.map((s) => [`${s.run_id}/${own(s.run_id, s.step)}`, s])
      ),
      root: {
        label: turn.agent ?? "agent",
        secondary: turn.model?.name || undefined,
        started: whole ? Date.parse(turn.started) : from,
      },
      running: turn.status === "running" && page.next_from === null,
    },
    untimed,
    placeOf(n) {
      if (n.step === undefined) return undefined
      // The row of an agent a call started is that call.
      const by = n.handed ? (n.handoff?.run_id ?? n.startedBy) : n.runId
      if (by === undefined) return undefined
      const call = n.base === "model" ? undefined : n.callId
      if (n.base !== "model" && call === undefined) return undefined
      return runs.includes(by)
        ? { step: n.step + (ahead.get(by) ?? 0), call }
        : { run: by, step: n.step, call }
    },
  }
}

/** costOf: what some steps cost together, as far as it is known. */
function costOf(steps: readonly StepLine[]): CostLike {
  const priced = steps.filter((s) => s.cost_known)
  const usd = priced.reduce((n, s) => n + (s.cost_usd ?? 0), 0)
  return priced.length === steps.length
    ? { cost_usd: usd, cost_known: true }
    : {
        cost_usd: null,
        cost_known: false,
        cost_partial: { usd, priced: priced.length, of: steps.length },
      }
}

/** stepsAhead: how far the turn's number of a step is from the number
 * its run gives it. A weft session's run counts on from the run before
 * it (0); a run that went on after a wait counts from 0 again. The model
 * calls say: each step has one. */
function stepsAhead(
  page: StepLines,
  runs: readonly string[]
): Map<string, number> {
  const own = new Map<string, number>()
  for (const s of page.spans ?? []) {
    const n = s.attrs["weft.step.index"]
    const op = s.attrs["gen_ai.operation.name"]
    if (typeof n !== "number" || !s.run_id) continue
    if (op === "execute_tool" || op === "invoke_agent") continue
    own.set(s.run_id, Math.min(n, own.get(s.run_id) ?? Infinity))
  }
  const out = new Map<string, number>()
  for (const run of runs) {
    const first = page.steps.find(
      (s) => s.run_id === run || s.restarts.includes(run)
    )
    const n = own.get(run)
    if (first && n !== undefined) out.set(run, first.step - n)
  }
  return out
}
