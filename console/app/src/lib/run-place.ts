import type { RunRow } from "./api/types"
import { sessionLink } from "./search"
import type { RunSearch } from "./search"

type Row = Pick<
  RunRow,
  | "id"
  | "parent_run_id"
  | "session_id"
  | "namespace"
  | "turn_key"
  | "first_step"
  | "parent_step"
  | "steps"
>

/** placeOfRun: where the page that shows a run is, when that is not the
 * run's own: its session, at its turn, or the run whose call started it.
 * undefined: the run has a page of its own. */
export function placeOfRun(run: Row, search: RunSearch) {
  const { view } = search
  // A run that was lost before its first step has none to open: its turn
  // says what became of it.
  const { step, call } = run.steps > 0 ? search : {}
  if (run.session_id && run.turn_key) {
    const {
      to,
      params,
      search: at,
    } = sessionLink(
      { session_id: run.session_id, namespace: run.namespace },
      run.parent_step === undefined
        ? { turn: run.turn_key, step: stepOf(run, step), call }
        : { turn: run.turn_key, run: run.id, step, call }
    )
    return { to, params, search: { ...at, view } } as const
  }
  if (run.parent_run_id)
    return {
      to: "/runs/$runId",
      // A run's id under another starts with that one's.
      params: { runId: run.id.split("/")[0] || run.parent_run_id },
      search: { view, run: run.id, step, call } satisfies RunSearch,
    } as const
  return undefined
}

/** A link to a run that is a part of its turn goes to that part: to its
 * step when it is one step. */
function stepOf(run: Row, step: number | undefined): number | undefined {
  const first = run.first_step ?? 0
  if (run.steps === 0) return undefined
  if (step !== undefined) return first + step
  return first > 0 || run.steps === 1 ? first : undefined
}
