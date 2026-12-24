// A run of no session as the workspace draws it: one turn.

import { statusOf } from "@/lib/api/run-parts"
import type { StepsWindow } from "@/lib/api/steps"
import type { ConversationTurn, HeldCall, RunDetail } from "@/lib/api/types"
import { billOf } from "@/lib/runs"

/** withArgs: the waits of a step's line name no arguments; the run's own
 * approvals do. */
export const withArgs = (
  waits: readonly HeldCall[],
  runs: readonly Pick<RunDetail, "approvals">[]
): HeldCall[] =>
  waits.map((w) => ({
    ...w,
    args:
      w.args ??
      runs.flatMap((r) => r.approvals ?? []).find((a) => a.id === w.approval_id)
        ?.args,
  }))

/** turnOfRun: the parts of a run, oldest first, with what is read of its
 * steps. `input` is the whole message, once it is read. */
export function turnOfRun(
  parts: readonly RunDetail[],
  read: StepsWindow | undefined,
  input: string | undefined
): ConversationTurn {
  const steps = read?.steps ?? []
  const complete = read?.prev === null && read.next === null
  const first = parts[0]
  const last = parts[parts.length - 1]
  const all = last.chain ?? last
  const status = statusOf(parts)
  const waits = withArgs(
    steps.flatMap((s) => s.calls.flatMap((c) => c.waits)),
    parts
  )
  const open = waits.filter((w) => w.state === "waiting")
  const over = all.finished !== null && status !== "waiting"
  // The time of the waits that ended; the open one is counted to now.
  const waited = (last.chain?.waits ?? []).reduce(
    (n, w) => n + (w.to ? Date.parse(w.to) - Date.parse(w.from) : 0),
    0
  )
  const { cost_usd, cost_known, cost_badge, cost_reason, cost_partial } =
    billOf(parts.map((r) => ({ ...r, chain: undefined })))
  const asked = open.flatMap((w) => w.requested_at ?? []).sort()
  const until = open.flatMap((w) => w.expires_at ?? []).sort()
  return {
    key: first.id,
    turn: 0,
    position: 1,
    status,
    agent: last.agent,
    model: last.model,
    agent_version: last.agent_version,
    run_count: last.ledger_only ? parts.length - 1 : parts.length,
    first_run_id: first.id,
    last_run_id: last.id,
    steps: read?.total ?? parts.reduce((n, r) => n + r.steps, 0),
    issues: parts.reduce((n, r) => n + r.issues, 0),
    started: first.started,
    finished: over ? all.finished : null,
    last_seen: last.last_seen,
    waits,
    waiting:
      asked.length > 0
        ? { count: open.length, oldest: asked[0], expires: until.at(0) }
        : undefined,
    stopped_by: all.stopped_by,
    error_type: all.error_type,
    cancel_cause: all.cancel_cause,
    err: all.err,
    duration_ms:
      over && all.finished
        ? Date.parse(all.finished) - Date.parse(first.started) - waited
        : null,
    waited_ms: waited,
    usage: last.chain?.usage ?? last.usage,
    cost_usd,
    cost_known,
    cost_badge,
    cost_reason,
    cost_partial: cost_partial as ConversationTurn["cost_partial"],
    input: input ?? first.prompt_preview ?? "",
    input_known: input !== undefined || !!first.prompt_preview,
    // The last step says it, and what to do when it is cut.
    reply: null,
    // Not known while a part of the steps is not read: not said then.
    tool_calls: complete ? steps.reduce((n, s) => n + s.calls.length, 0) : 0,
    marks: [],
  }
}
