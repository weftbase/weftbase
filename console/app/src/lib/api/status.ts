// The status words of a run, a turn and a session, as the server says
// them (`status` on every row): nothing in the Console works a status
// out of other fields. A run has the first seven words; a turn, and a
// session (its newest turn's), three more.

import type { RunStatus, TurnStatus } from "./types"

export const STATUS_LABEL: Record<TurnStatus, string> = {
  queued: "Queued",
  running: "Running",
  waiting: "Waiting",
  succeeded: "Succeeded",
  failed: "Failed",
  cancelled: "Cancelled",
  interrupted: "Interrupted",
  ended: "Ended early",
  unknown: "Unknown",
  dropped: "Dropped",
}

/** What a session is called by the same statuses, and a turn of one: a
 * conversation is answered, it does not succeed. */
export const SESSION_LABEL: Record<TurnStatus, string> = {
  ...STATUS_LABEL,
  running: "Working",
  succeeded: "Answered",
}

/** What each status means, for a tooltip. */
export const STATUS_HINT: Record<TurnStatus, string> = {
  queued: "Waiting for a worker.",
  running: "At work.",
  waiting: "A tool call is waiting on a person.",
  succeeded: "It finished.",
  failed: "It ended with an error.",
  cancelled: "It was cancelled.",
  interrupted:
    "It stopped reporting without an end: what it was doing may or may not have happened.",
  ended: "A later message or turn began before it was over.",
  unknown:
    "Its last step asked for tool calls and nothing came after. A limit or a stop condition may have ended it there, or the calls may still have run: no record says.",
  dropped: "The message was dropped before it started: no run was made.",
}

/** The statuses the Runs list filters on (a queued run is in the ledger
 * only). */
export const FILTERABLE: readonly Exclude<RunStatus, "queued">[] = [
  "running",
  "waiting",
  "failed",
  "succeeded",
  "cancelled",
  "interrupted",
]
