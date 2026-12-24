// Deciding a tool call that waits on a person:
// POST /v1/approvals/{id}/decision, bound to the arguments by the
// approval's own args_sha256 (the server's hash, sent back as it came;
// the Console never computes one). A run continues when every one of
// its approvals has a decision.

import { actorText } from "../actor"
import { serverNow } from "../clock"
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

/** The decisions this page sent that counted: approval id to its
 * decided_at. */
const taken = new Map<string, string>()

/** The server's time is known here to a second or so. */
const CLOCK_MS = 2000

/** decide sends one decision and answers the approval as it now is
 * (`resumed_by` names the run that continues, once it was the last). */
export async function decide(
  a: Pick<Approval, "id" | "args_sha256">,
  d: DecisionInput
): Promise<Approval> {
  const sent = serverNow()
  const now = await api.decideApproval(a.id, {
    decision: d.decision,
    reason: d.reason || undefined,
    content: d.content,
    args_sha256: a.args_sha256,
  })
  // A page a proxy put in its place says nothing of the decision.
  if ((now as Partial<Approval> | undefined)?.id !== a.id)
    throw new Error("The answer is not the approval.")
  // The server takes an answer that is the same as the one that counted:
  // a decision older than this one was somebody else's.
  if (now.decided_at && Date.parse(now.decided_at) > sent - CLOCK_MS)
    taken.set(a.id, now.decided_at)
  return now
}

/** deciderOf: who decided an approval: "you" only when this page sent the
 * decision that counted. */
export const deciderOf = (
  a: Partial<Pick<Approval, "id" | "decided_at" | "actor" | "actor_name">>
): string | undefined =>
  a.id && a.decided_at && taken.get(a.id) === a.decided_at
    ? "you"
    : actorText(a.actor && { ...a.actor, name: a.actor_name })

/** wasRefused: the server said no to a decision. After any other failure
 * nobody can say whether it was taken: only the approval, read again. */
export const wasRefused = (e: unknown): e is ApiError =>
  e instanceof ApiError &&
  e.status >= 400 &&
  e.status < 500 &&
  // A proxy that did not wait for the answer.
  e.status !== 408

/** cameLate: another answer, or the end of its time, was there first. */
export const cameLate = (e: unknown): boolean =>
  e instanceof ApiError && e.code === "not_pending"

/** refusedText says why a decision was not taken. */
export function refusedText(e: ApiError): string {
  if (e.code === "args_changed")
    return "The arguments of this call are no longer the ones shown, so your answer was not taken. Reload to see the current ones, then decide again."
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
