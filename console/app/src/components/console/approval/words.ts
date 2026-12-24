// The words of a decision: what a yes and a no do, and what came of
// them. Nothing here guesses: what no record says is said to be missing.

import type { Approval, ApprovalContext } from "@/lib/api/types"
import { count } from "@/lib/format"

import { outcomeOf, refusalOf } from "../session/words"

type Others = ApprovalContext["others"]

/** The other calls of the run that still wait for a decision. */
const stillWaiting = (others: Others) =>
  others.filter((o) => o.status === "pending")

/** "once 1 more call of this run is decided too: close_account"; "" when
 * nothing else waits. A run goes on when every call of it is decided. */
function onceOthers(others: Others): string {
  const left = stillWaiting(others)
  if (left.length === 0) return ""
  const calls =
    left.length === 1
      ? "1 more call of this run is"
      : `${count(left.length)} more calls of this run are`
  return `once ${calls} decided too: ${left.map((o) => o.tool).join(", ")}`
}

/** yesText: what a yes does. `others` is undefined when nobody could
 * read whether other calls of the run wait. */
export function yesText(tool: string, others: Others | undefined): string {
  const runs = `${tool} runs with exactly these arguments`
  if (!others)
    return `${runs}. Other calls of this run may have to be decided first: that could not be read.`
  const once = onceOthers(others)
  return once ? `${runs}, ${once}.` : `${runs}.`
}

/** noText: what a no does. */
export function noText(agent: string, others: Others | undefined): string {
  const once = others && onceOthers(others)
  return `It does not run. ${agent} is told, with your reason${once ? `, ${once}` : ""}.`
}

/** verdictOf: what was decided, and by whom. */
export function verdictOf(
  a: Pick<Approval, "status">,
  who: string | undefined
): string {
  const by = who ? ` by ${who}` : ""
  switch (a.status) {
    case "approved":
      return `Approved${by}`
    case "denied":
      return `Refused${by}`
    case "resolved":
      return who ? `Answered by ${who}, by hand` : "Answered by hand"
    case "expired":
      return "Nobody decided in time"
    case "cancelled":
      return "Cancelled before it was decided"
    case "pending":
      return "Waits for a decision"
  }
}

/** cameOf: what came of a decision, as far as the records say. */
export function cameOf(
  a: Pick<Approval, "status" | "resumed_by" | "agent">,
  context: ApprovalContext | undefined
): string {
  const once = context && onceOthers(context.others)
  const after = context?.after
  const wentOn = !!after || !!a.resumed_by
  const cancelled = context?.others.some((o) => o.status === "cancelled")
  if (a.status === "cancelled") return "It did not run."
  if (!wentOn && cancelled)
    return "It did not run: the run ended while another call of it waited."
  if (a.status === "resolved")
    return wentOn
      ? `The tool did not run: ${a.agent} got the result given here.`
      : `It does not run. ${a.agent} reads the result given here ${once || "when the run goes on"}.`
  if (a.status !== "approved") {
    const no = a.status === "expired" ? "That counts as no. " : ""
    return wentOn
      ? `${no}It did not run, and ${a.agent} was told.`
      : `${no}It does not run. ${a.agent} is told ${once || "when the run goes on"}.`
  }
  if (!wentOn) return once ? `It runs ${once}.` : "The run has not gone on yet."
  const call = after?.call
  switch (call?.status) {
    case "ok":
      return call.result_line === null
        ? "It ran. Its result is not recorded."
        : `It ran and gave back: ${outcomeOf(call)}`
    case "error":
      return call.result_line === null
        ? "It failed. No reason is recorded."
        : `It failed: ${outcomeOf(call)}`
    case "denied":
      return `It did not run: ${refusalOf(call) ?? "it was refused"}`
    case "unknown":
      return outcomeOf(call)
    case "running":
      return "It is running."
    default:
      return "The run went on. No record of this call is stored yet."
  }
}
