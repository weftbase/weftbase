// A run that is no turn of a session. One that waited for a person and
// the runs that went on from it are one run to the reader: its parts.

import { queryOptions } from "@tanstack/react-query"

import { api } from "./http"
import type { RunPart } from "./steps"
import type { StreamState } from "./stream"
import type { RunDetail } from "./types"

/** The parts of the run at `id`, oldest first. Under ["run", id, …], so
 * the run's stream keeps them current (live.ts). */
export const runPartsQuery = (id: string) =>
  queryOptions({
    queryKey: ["run", id, "parts"],
    queryFn: async (): Promise<RunDetail[]> => {
      const run = await api.run(id)
      const ids = run.chain?.runs.map((r) => r.id) ?? [id]
      return Promise.all(ids.map((x) => (x === id ? run : api.run(x))))
    },
  })

/** The state of all of it: the newest part's. */
export const statusOf = (parts: readonly RunDetail[]) => {
  const last = parts[parts.length - 1]
  return (last.chain ?? last).status
}

/** stepParts: where the steps of each part start in the whole. A part
 * that is in the ledger only has none to read yet. */
export function stepParts(parts: readonly RunDetail[]): RunPart[] {
  let before = 0
  return parts
    .filter((r) => !r.ledger_only)
    .map((r) => {
      const part = { id: r.id, before }
      before += r.steps
      return part
    })
}

/** chosenBy: how the version a part ran on was chosen. A part that goes
 * on after a wait is pinned to the version of the part before it: the
 * choice was the first one's on that version. */
export const chosenBy = (parts: readonly RunDetail[], id: string) => {
  const version = parts.find((r) => r.id === id)?.agent_version?.id
  return parts.find((r) => r.agent_version?.id === version)?.resolved_via
}

/** Is the run in the ledger only, with nothing recorded of it yet? */
export const isQueued = (parts: readonly RunDetail[]) => {
  const status = statusOf(parts)
  return (
    parts[parts.length - 1].ledger_only === true &&
    (status === "queued" || status === "running")
  )
}

/** partsRefetch: how often the page reads the run again by itself. A
 * queued one is in the ledger only, and the last records of one that
 * ended are still on their way (settling): every second. A waiting one
 * is told of its decision by the outbox stream; only while that is not
 * connected does it look every 30 s. */
export function partsRefetch(
  parts: readonly RunDetail[] | undefined,
  events: StreamState
): number | false {
  if (!parts) return false
  if (isQueued(parts) || parts[parts.length - 1].settling) return 1000
  return statusOf(parts) === "waiting" && events !== "live" ? 30_000 : false
}
