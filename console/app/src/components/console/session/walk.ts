// What went wrong and what waits, in the order of the page: the list in
// the outline, and the places the keys n and w go to one after the other.

import type { RunPart } from "@/lib/api/steps"
import type { FamilyNode, Issue } from "@/lib/api/types"
import type { Selection } from "@/lib/search"

import type { Below } from "./family"
import type { TurnItem } from "./turn"
import { LOST, reasonOf } from "./model"
import { WORKER_LOST, firstLine, issueTitle, waitsOf } from "./words"
import { placeId } from "./workspace-context"

/** A place to go to. */
export interface Stop {
  at: Selection
  /** Where it is on the page, when `at` is not a place of it. */
  by?: Selection
}

export interface Problem extends Stop {
  title: string
  text?: string
}

/** The states of a turn that are a problem in themselves. */
const BAD: Partial<Record<TurnItem["turn"]["status"], string>> = {
  failed: "It failed",
  interrupted: "It stopped reporting",
  unknown: "No record of how it ended",
}

/** saysOf: whether an issue is of the very call that started an agent. A
 * call id may come again in every step: the turn, or the part of the run,
 * and the step must be the same. */
function saysOf(i: Issue, n: FamilyNode, session: boolean, parts: Parts) {
  const { from } = n
  if (!from?.call_id || i.call_id !== from.call_id || from.step === null)
    return false
  if (session) return i.turn_key === from.turn_key && i.step === from.step
  const before = (run: string | null) => parts.find((p) => p.id === run)?.before
  const asked = before(from.run_id)
  if (asked === undefined) return false
  // Without a step the last one before the wait asked for the call.
  const step = i.step ?? (before(i.run_id) ?? 0) - 1
  return step === asked + from.step
}

type Parts = readonly RunPart[]

/** problemsOf: the issues, and each turn that ended badly without an
 * issue that says so. */
export function problemsOf(
  items: readonly TurnItem[],
  issues: readonly Issue[],
  session: boolean,
  /** Where the newest turn stopped. */
  stopped: Pick<Selection, "step" | "call">,
  /** The agents below that failed. */
  below: Below["failed"] = [],
  /** The runs a page of no session shows as one. */
  parts: Parts = []
): Problem[] {
  const out = issues.map((i): Problem => ({
    at: {
      turn: session ? i.turn_key : undefined,
      step: i.step ?? undefined,
      call: i.step === null ? undefined : i.call_id,
    },
    title: issueTitle(i),
    text: reasonOf(i.text),
  }))
  for (const n of below) {
    // The call that started it says so already.
    if (issues.some((i) => saysOf(i, n, session, parts))) continue
    out.push({
      at: { agent: n.id },
      by: { turn: session ? n.from?.turn_key : undefined },
      title: `${n.agent} failed`,
      text: firstLine(reasonOf(n.answered)),
    })
  }
  const newest = items.at(-1)
  for (const item of items) {
    const { turn } = item
    const title = BAD[turn.status]
    if (!title) continue
    const told = issues.some(
      (i) =>
        (!session || i.turn_key === turn.key) &&
        (i.kind === "run_failed" || i.kind === "unknown")
    )
    if (told) continue
    const last = turn.steps > 0 ? turn.steps - 1 : undefined
    out.push({
      at: {
        turn: session ? turn.key : undefined,
        ...(item === newest ? stopped : { step: last }),
      },
      title: LOST.test(turn.err ?? "") ? WORKER_LOST : title,
      text: firstLine(reasonOf(turn.err)),
    })
  }
  const rank = ranker(items)
  return out
    .map((p) => ({ p, r: rank(p.by ?? p.at) }))
    .sort((a, b) => a.r[0] - b.r[0] || a.r[1] - b.r[1])
    .map((x) => x.p)
}

/** waitPlaces: the calls that wait for a decision. */
export const waitPlaces = (
  items: readonly TurnItem[],
  session: boolean
): Stop[] =>
  items.flatMap(({ turn }) =>
    waitsOf(turn).map((w) => ({
      at: {
        turn: session ? turn.key : undefined,
        step: w.step ?? undefined,
        call: typeof w.step === "number" ? w.call_id : undefined,
      },
    }))
  )

/** Where a place is on the page, as two numbers. */
const ranker = (items: readonly TurnItem[]) => {
  const turns = new Map(items.map((i, n) => [i.turn.key, n]))
  return (at: Selection) =>
    [turns.get(at.turn ?? "") ?? -1, at.step ?? -1] as const
}

/** nextOf: the place after the chosen one, and after the last the first. */
export function nextOf(
  list: readonly Stop[],
  chosen: Selection,
  items: readonly TurnItem[]
): Selection {
  const i = list.findIndex(({ at }) => placeId(at) === placeId(chosen))
  if (i >= 0) return list[(i + 1) % list.length].at
  const rank = ranker(items)
  const [turn, step] = rank(chosen)
  const next = list.find(({ at, by = at }) => {
    const [t, s] = rank(by)
    return t > turn || (t === turn && s > step)
  })
  return (next ?? list[0]).at
}
