// How an approval reads in a line. Pure.

import type { Approval } from "./api/types"
import { visible } from "./format"

const scalar = (v: unknown): string =>
  typeof v === "string"
    ? visible(v)
    : typeof v === "number" || typeof v === "boolean"
      ? String(v)
      : v === null
        ? "null"
        : Array.isArray(v)
          ? `[${v.length}]`
          : "{…}"

/** argsText is a call's arguments as they were recorded. */
export const argsText = (args: unknown): string =>
  visible(typeof args === "string" ? args : (JSON.stringify(args) ?? ""))

/** argsSummary is a call's arguments on one line: "order_id 1077 ·
 * amount_usd 129 · reason duplicate charge". The detail shows them in
 * full; this is only the gist. */
export function argsSummary(args: unknown): string {
  if (args === null || args === undefined) return ""
  if (typeof args !== "object" || Array.isArray(args)) return scalar(args)
  return Object.entries(args as Record<string, unknown>)
    .map(([k, v]) => `${visible(k)} ${scalar(v)}`)
    .join(" · ")
}

/** Why an approval was cancelled (its `reason`), in a sentence. */
const CANCEL_REASON: Record<string, string> = {
  user: "The run was cancelled while this call waited for a decision.",
  version_retired:
    "The agent version was retired while this call waited for a decision.",
}

/** The word for an approval's status, and why it was cancelled. */
export function approvalState(a: Pick<Approval, "status" | "reason">): {
  label: string
  why?: string
} {
  switch (a.status) {
    case "pending":
      return { label: "Waits" }
    case "approved":
      return { label: "Approved" }
    case "denied":
      return { label: "Refused" }
    case "resolved":
      return { label: "Answered by hand" }
    case "expired":
      return { label: "Not decided in time" }
    case "cancelled":
      return {
        label: "Cancelled",
        why: a.reason && (CANCEL_REASON[a.reason] ?? a.reason),
      }
  }
}

/** The version an approval's run ran, as the run page names it: "v2"
 * and the labels on it now ("v2 staging"). undefined when the approval
 * carries none (a run the server did not admit). */
export function approvalVersion(
  v: Approval["agent_version"] | undefined
): { id: string; number: number; labels: string[] } | undefined {
  if (!v?.id || !v.number) return undefined
  return { id: v.id, number: v.number, labels: v.labels ?? [] }
}
