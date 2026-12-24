// Deciding a tool call that waits on a person:
// POST /v1/approvals/{id}/decision, bound to the arguments by the
// approval's own args_sha256 (the server's hash, sent back as it came;
// the Console never computes one). A run continues when every one of
// its approvals has a decision.

import { ApiError, actionError } from "./errors"
import { api } from "./http"
import type { Approval } from "./types"

export type Decision = "approve" | "deny" | "resolve"

export interface DecisionInput {
  decision: Decision
  /** Why (deny); the agent reads it. */
  reason?: string
  /** resolve: the result the agent reads instead of running the tool. */
  content?: string
}

/** decide sends one decision and answers the approval as it now is
 * (`resumed_by` names the run that continues, once it was the last). */
export function decide(
  a: Pick<Approval, "id" | "args_sha256">,
  d: DecisionInput
): Promise<Approval> {
  return api.decideApproval(a.id, {
    decision: d.decision,
    reason: d.reason || undefined,
    content: d.content,
    args_sha256: a.args_sha256,
  })
}

/** decisionError says why a decision was not taken, or that nobody can
 * say whether it was. */
export function decisionError(e: unknown): string {
  if (!(e instanceof ApiError) || e.code === "timeout" || e.status === 500)
    return "No answer came from the server. It may have been recorded: this card is read again. If the call still waits, decide again."
  if (e.code === "args_changed")
    return "The arguments of this call are no longer the ones shown, so your answer was not taken. Reload to see the current ones, then decide again."
  if (e.code === "not_pending")
    return "Your answer was not taken: this call was decided before it."
  return `Your answer was not taken. ${actionError(e)}`
}

/** The keys a decision makes stale. */
export const afterDecision = [
  ["run"],
  ["runs"],
  ["approvals"],
  ["sessions"],
  ["session"],
  ["stats"],
] as const
