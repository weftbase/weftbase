// The agents that worked together, as a tree: where each is shown, the
// way up to the user's message, and what went wrong below one.

import { sameSession } from "@/lib/api/queries"
import type { FamilyNode, SessionRef } from "@/lib/api/types"
import type { Selection } from "@/lib/search"

/** A page, and what is chosen on it. */
export type Place = { at: Selection } & (
  { session: SessionRef } | { run: string }
)

/** Whose page it is: a session's, or that of the runs that are one run
 * to the reader. */
export type PageOf = { session: SessionRef } | { runs: readonly string[] }

type Nodes = readonly FamilyNode[]

const parentOf = (nodes: Nodes, n: FamilyNode) =>
  n.parent === null ? undefined : nodes.find((p) => p.id === n.parent)

/** pathTo: the agents from the first one down to `n`. */
export function pathTo(nodes: Nodes, n: FamilyNode): FamilyNode[] {
  const path = [n]
  for (
    let up = parentOf(nodes, n);
    up && !path.includes(up);
    up = parentOf(nodes, up)
  )
    path.unshift(up)
  return path
}

const refOf = (n: { session_id?: string; namespace?: string }): SessionRef => ({
  session_id: n.session_id ?? "",
  namespace: n.namespace,
})

/** placeOf: where an agent's steps are read. A session has a page; a run
 * is read inside the turn, or the run, that led to it. */
export function placeOf(nodes: Nodes, n: FamilyNode): Place {
  if (n.kind === "session") return { session: refOf(n), at: {} }
  const path = pathTo(nodes, n)
  const { from } = path.findLast((p) => p.from?.turn_key) ?? n
  if (from?.turn_key && from.session_id)
    return { session: refOf(from), at: { turn: from.turn_key, run: n.run_id } }
  const root = path[0].run_id ?? ""
  return { run: root, at: root === n.run_id ? {} : { run: n.run_id } }
}

/** messageOf: the user's message that led to an agent; undefined for the
 * one the user spoke to. */
export function messageOf(nodes: Nodes, n: FamilyNode): Place | undefined {
  const [root, first] = pathTo(nodes, n) as [FamilyNode, FamilyNode | undefined]
  if (!first) return undefined
  return root.kind === "session"
    ? { session: refOf(root), at: { turn: first.from?.turn_key } }
    : { run: root.run_id ?? "", at: {} }
}

/** nodeAt: the agent whose work is chosen on a page, else the page's. */
export function nodeAt(
  nodes: Nodes,
  page: PageOf,
  chosen: Selection
): FamilyNode | undefined {
  const named =
    chosen.agent !== undefined
      ? nodes.find((n) => n.id === chosen.agent)
      : chosen.run !== undefined
        ? nodes.find((n) => n.run_id === chosen.run)
        : undefined
  return (
    named ??
    nodes.find((n) =>
      "session" in page
        ? n.kind === "session" && sameSession(n, page.session)
        : n.kind === "run" && page.runs.includes(n.run_id ?? "")
    )
  )
}

export interface Below {
  failed: FamilyNode[]
  waiting: FamilyNode[]
}

/** belowOf: the agents under `n` that failed or wait; with `turn`, only
 * those that turn of `n` led to. One that failed because an agent under
 * it did is left out: the last one down has the reason. */
export function belowOf(nodes: Nodes, n: FamilyNode, turn?: string): Below {
  const under = (top: FamilyNode): FamilyNode[] =>
    nodes.filter((c) => c.parent === top.id).flatMap((c) => [c, ...under(c)])
  const mine = nodes
    .filter(
      (c) =>
        c.parent === n.id && (turn === undefined || c.from?.turn_key === turn)
    )
    .flatMap((c) => [c, ...under(c)])
  const last = (status: FamilyNode["status"]) =>
    mine.filter(
      (c) => c.status === status && !under(c).some((d) => d.status === status)
    )
  return { failed: last("failed"), waiting: last("waiting") }
}
