// What every part of the workspace needs to know: whose steps it shows,
// what is chosen, and how to choose.

import * as React from "react"

import type { StepsOf } from "@/lib/api/steps"
import type { SessionRef } from "@/lib/api/types"
import type { Selection } from "@/lib/search"

export interface Workspace {
  /** The session; absent when the page is a run that is no turn of one. */
  session?: SessionRef
  /** Whose steps a turn has. */
  stepsOf: (turnKey: string) => StepsOf
  chosen: Selection
  /** Choose a turn, a step or a call; undefined: nothing. */
  choose: (what: Selection | undefined) => void
}

const Context = React.createContext<Workspace | null>(null)
export const WorkspaceProvider = Context.Provider

export function useWorkspace(): Workspace {
  const w = React.use(Context)
  if (!w) throw new Error("not inside a workspace")
  return w
}

/** stepLabel names a step as the page shows it: "2.3" is the third step
 * of the second turn. `turn` is absent where there are no turns: a run
 * of no session, or a run a call started. */
export const stepLabel = (turn: number | undefined, step: number) =>
  turn === undefined ? String(step + 1) : `${turn}.${step + 1}`

/** placeId: the name of a turn, a step or a call in the page. A part of
 * the page that shows it carries it (`data-place`). */
export const placeId = (at: Selection) =>
  JSON.stringify([
    at.turn ?? null,
    at.run ?? null,
    at.step ?? null,
    at.call ?? null,
  ])

/** findPlace: the element of `root` that shows `at`, else of the step it
 * is in, else of the run or the turn. */
export function findPlace(
  root: HTMLElement,
  at: Selection
): HTMLElement | undefined {
  const all = Array.from(root.querySelectorAll<HTMLElement>("[data-place]"))
  for (const id of [
    placeId(at),
    placeId({ ...at, call: undefined }),
    placeId({ turn: at.turn, run: at.run }),
    placeId({ turn: at.turn }),
  ]) {
    const hit = all.find((el) => el.dataset.place === id)
    if (hit) return hit
  }
  return undefined
}
