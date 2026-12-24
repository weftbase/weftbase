// What went wrong and what waits, in the order of the page: the list in
// the outline, and the places the keys n and w go to one after the other.

import type { Issue } from "@/lib/api/types"
import type { Selection } from "@/lib/search"

import type { TurnItem } from "./turn"
import { firstLine, issueTitle, waitsOf } from "./words"
import { placeId } from "./workspace-context"

export interface Problem {
  at: Selection
  title: string
  text?: string
}

/** The states of a turn that are a problem in themselves. */
const BAD: Partial<Record<TurnItem["turn"]["status"], string>> = {
  failed: "It failed",
  interrupted: "It stopped reporting",
  unknown: "No record of how it ended",
}

/** problemsOf: the issues, and each turn that ended badly without an
 * issue that says so. */
export function problemsOf(
  items: readonly TurnItem[],
  issues: readonly Issue[],
  session: boolean,
  /** Where the newest turn stopped. */
  stopped: Pick<Selection, "step" | "call">
): Problem[] {
  const out = issues.map((i): Problem => ({
    at: {
      turn: session ? i.turn_key : undefined,
      step: i.step ?? undefined,
      call: i.step === null ? undefined : i.call_id,
    },
    title: issueTitle(i),
    text: i.text ?? undefined,
  }))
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
      title,
      text: firstLine(turn.err),
    })
  }
  const rank = ranker(items)
  return out
    .map((p) => ({ p, r: rank(p.at) }))
    .sort((a, b) => a.r[0] - b.r[0] || a.r[1] - b.r[1])
    .map((x) => x.p)
}

/** waitPlaces: the calls that wait for a decision. */
export const waitPlaces = (
  items: readonly TurnItem[],
  session: boolean
): Selection[] =>
  items.flatMap(({ turn }) =>
    waitsOf(turn).map((w) => ({
      turn: session ? turn.key : undefined,
      step: w.step ?? undefined,
      call: typeof w.step === "number" ? w.call_id : undefined,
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
  list: readonly Selection[],
  chosen: Selection,
  items: readonly TurnItem[]
): Selection {
  const i = list.findIndex((at) => placeId(at) === placeId(chosen))
  if (i >= 0) return list[(i + 1) % list.length]
  const rank = ranker(items)
  const [turn, step] = rank(chosen)
  return (
    list.find((at) => {
      const [t, s] = rank(at)
      return t > turn || (t === turn && s > step)
    }) ?? list[0]
  )
}
