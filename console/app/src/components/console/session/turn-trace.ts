// A turn's timeline as the waterfall draws it. A turn is one trace to
// the reader however many runs it took, so its runs are one root row.
// Pure: the reads are loadTurnTrace (lib/api/chain.ts).

import { liveCalls, liveRunOf } from "@/components/console/run/use-run"
import type { TraceInput } from "@/components/console/trace-waterfall"
import type { TraceWait } from "@/components/console/trace-waterfall/model"
import type { ActorLike } from "@/lib/actor"
import type { TurnTrace } from "@/lib/api/chain"
import type { CostLike } from "@/lib/format"
import { billOf } from "@/lib/runs"

import { callStories, heldMarker } from "./model"

/** turnWaits: the times the turn stood still for a decision. Calls of
 * one step wait together: one row, until the last is closed. A call no
 * record says when it was asked, or when it was closed, has no row. */
export function turnWaits(
  turn: TurnTrace["doc"]["turn"],
  me?: ActorLike
): TraceWait[] {
  const out = new Map<string, TraceWait>()
  for (const story of callStories(turn.waits)) {
    const w = story[story.length - 1]
    const from = Date.parse(story[0].requested_at ?? "")
    const open = w.state === "waiting"
    const to = open ? null : Date.parse(w.closed_at ?? "")
    // A helper session's own wait is on that session's page.
    if (w.session_id || Number.isNaN(from) || Number.isNaN(to ?? 0)) continue
    const said = open ? undefined : heldMarker(story, turn.started, me).text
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

/** turnTraceInput: what the waterfall draws for a turn. */
export function turnTraceInput(
  { doc, spans, events }: TurnTrace,
  me?: ActorLike
): TraceInput {
  const { turn, nested, compactions } = doc
  const head = turn.runs[0]?.id
  const costs = new Map<string, CostLike>(
    nested.map((r) => [r.id, billOf([r])])
  )
  if (head) costs.set(head, turn)
  const stored = new Set(
    spans.flatMap((s) =>
      s.run_id && s.attrs["gen_ai.operation.name"] === "invoke_agent"
        ? [s.run_id]
        : []
    )
  )
  const models = new Map(nested.map((r) => [r.id, r.model.name] as const))
  return {
    spans,
    rootRunId: head,
    chain: turn.runs.map((r) => r.id),
    waits: turnWaits(turn, me),
    live: Object.entries(events).flatMap(([id, page]) =>
      liveCalls(id, models.get(id) ?? turn.model?.name, page, spans)
    ),
    liveRuns: nested
      .filter((r) => r.parent_run_id && !stored.has(r.id))
      .map(liveRunOf),
    compactions,
    costs,
    root: {
      label: turn.agent ?? "agent",
      secondary: turn.model?.name || undefined,
      started: Date.parse(turn.started),
    },
    running: turn.status === "running",
  }
}
