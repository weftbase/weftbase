// The words of the workspace: what a step or a call did, in one line,
// and what the page's head says of a turn. Nothing here guesses: what no
// record says is said to be missing.

import type {
  CallLine,
  ConversationTurn,
  FamilyNode,
  HeldCall,
  Issue,
  IssueKind,
  StepLine,
} from "@/lib/api/types"
import { argsSummary } from "@/lib/approval-view"
import { count, duration, visible } from "@/lib/format"
import type { Selection } from "@/lib/search"

import type { Below } from "./family"
import { LOST, callStories, reasonOf } from "./model"
import { stepLabel } from "./workspace-context"

const plural = (n: number, one: string) =>
  `${count(n)} ${one}${n === 1 ? "" : "s"}`

/** The first line of a recorded text. */
export const firstLine = (s: string | undefined | null): string | undefined =>
  s?.split("\n").find((l) => l.trim() !== "")

// ── A call ──────────────────────────────────────────────────────────

/** argsLine: a call's arguments on one line. They come as JSON, cut
 * after 2 KiB: a cut one is shown as it is. */
export const argsLine = (c: Pick<CallLine, "args">): string =>
  c.args === null ? "arguments not recorded" : visible(inWords(c.args))

/** inWords: a recorded value on one line: an object by its fields. */
function inWords(json: string): string {
  try {
    const value: unknown = JSON.parse(json)
    return typeof value === "object" && !Array.isArray(value)
      ? argsSummary(value) || json
      : json
  } catch {
    return json
  }
}

/** outcomeOf: what came of a call. A call whose outcome no record says
 * is never said to have ended badly: it may have done its work. */
export function outcomeOf(c: CallLine): string {
  switch (c.status) {
    case "waiting":
      return c.waits.at(-1)?.answer?.here === false
        ? "waits for a decision in its app"
        : "waits for your decision"
    case "running":
      return "still running"
    case "unknown":
      return c.started === null
        ? "No record that it started. It may have."
        : "No record of how it ended. It may have happened."
    case "denied":
      if (lapsed(c.result_line)) return "Nobody decided in time: it did not run"
      return refusalOf(c) ? `Refused: ${refusalOf(c)}` : "Refused"
    case "error":
      return firstLine(c.result_line) ?? "failed; no reason is recorded"
    default: {
      const line = firstLine(c.result_line)
      return line === undefined ? "result not recorded" : inWords(line)
    }
  }
}

/** refusalOf: why a call was refused, without the code the model reads. */
export const refusalOf = (c: Pick<CallLine, "result_line">) =>
  firstLine(c.result_line)?.replace(/^DENIED: /, "")

/** lapsed: a refusal that is no person's: the time to decide ran out. */
const lapsed = (reason: string | null) =>
  /^(DENIED: )?approval expired/.test(reason ?? "")

export const callState = (c: Pick<CallLine, "status" | "result_line">) =>
  c.status === "denied" && lapsed(c.result_line)
    ? "Not decided in time"
    : CALL_STATE[c.status]

const CALL_STATE: Record<CallLine["status"], string> = {
  ok: "Done",
  error: "Failed",
  denied: "Refused",
  waiting: "Waits",
  running: "Running",
  unknown: "Not known",
}

/** tookOf: how long a call or a step took; "" while nobody can say, and
 * for a call that waits or was refused: it did not run. */
export const tookOf = (
  c: Pick<CallLine | StepLine, "started" | "finished" | "status">
): string =>
  c.status !== "waiting" && c.status !== "denied" && c.started && c.finished
    ? duration(Date.parse(c.finished) - Date.parse(c.started))
    : ""

// ── A step ──────────────────────────────────────────────────────────

/** stepTitle: what a model step did, for the outline. */
export function stepTitle(s: StepLine): string {
  const n = s.calls.length
  if (n > 0) return `Asked for ${plural(n, "call")}`
  if (s.status === "error") return "The model did not answer"
  if (s.status === "running") return "Working"
  if (s.status === "unknown") return "No record of how it ended"
  return "Answered"
}

/** triedBy: a step that more than one run began. */
export const triedBy = (s: Pick<StepLine, "restarts">, label: string) =>
  `Step ${label} was tried by ${count(s.restarts.length + 1)} runs`

/** stoppedAt: where a turn that did not end well stopped: its newest
 * step, and the call in it whose end no record holds. */
export function stoppedAt(
  steps: readonly StepLine[],
  lastStep: number | undefined
): Pick<Selection, "step" | "call"> {
  const calls = steps.find((s) => s.step === lastStep)?.calls ?? []
  return {
    step: lastStep,
    call: calls.find((c) => c.status === "unknown")?.call_id,
  }
}

// ── What went wrong ─────────────────────────────────────────────────

export const WORKER_LOST = "The worker was lost"

const ISSUE: Record<IssueKind, (tool: string) => string> = {
  run_failed: () => "It failed",
  tool_failed: (t) => `${t} failed`,
  unknown: (t) => `${t} may have happened`,
  denied: (t) => `${t} was refused`,
  retried: () => "The model was asked again",
  fallback: () => "Another model answered",
  truncated: (t) => `The result of ${t} was cut`,
  repaired: (t) => `The arguments of ${t} were repaired`,
  observer_failed: () => "Code that watched the run failed",
}

export const issueTitle = (i: Issue): string =>
  i.kind === "run_failed" && i.text && LOST.test(i.text)
    ? WORKER_LOST
    : i.kind === "denied" && lapsed(i.text)
      ? `${i.tool ?? "A call"} was not decided in time`
      : // A kind a newer server knows is shown by its name.
        ((ISSUE as Partial<typeof ISSUE>)[i.kind]?.(i.tool ?? "a call") ??
        i.kind.replace(/_/g, " "))

// ── The head of the page ────────────────────────────────────────────

export interface Headline {
  /** One sentence: the state of the newest turn. */
  text: string
  /** The recorded reason, word for word. */
  reason?: string
  /** What to look at. */
  go?: Selection
  /** The agent below to look at, before anything else. */
  agent?: FamilyNode
  /** The words on the button that goes there. */
  goText?: string
}

/** The call a turn waits on, the one that has waited longest first. */
export function waitsOf(t: Pick<ConversationTurn, "waits">): HeldCall[] {
  return callStories(t.waits)
    .map((s) => s[s.length - 1])
    .filter((w) => w.state === "waiting")
    .sort((a, b) => ((a.requested_at ?? "") < (b.requested_at ?? "") ? -1 : 1))
}

/** namesOf: a few agents by name, one name once. */
function namesOf(nodes: readonly FamilyNode[]): string {
  const all = [...new Set(nodes.map((n) => n.agent))]
  return (
    all.slice(0, 3).join(", ") +
    (all.length > 3 ? ` and ${count(all.length - 3)} more` : "")
  )
}

const below = (nodes: readonly FamilyNode[]) =>
  nodes.length === 1
    ? "an agent below it"
    : `${count(nodes.length)} agents below it`

/** withBelow: the head, with what the agents under this one say. The
 * turn of a waiting call names that call itself. */
function withBelow(
  head: Headline,
  status: ConversationTurn["status"],
  { failed, waiting }: Below
): Headline {
  const to = ([agent]: readonly FamilyNode[]) => ({
    agent,
    go: undefined,
    goText: `Go to ${agent.agent}`,
  })
  let out = head
  if (status === "succeeded" && failed.length > 0)
    out = {
      text: `Answered, but ${below(failed)} failed: ${namesOf(failed)}`,
      reason:
        firstLine(reasonOf(failed[0].answered)) ?? "No reason is recorded.",
      ...to(failed),
    }
  if (status !== "waiting" && waiting.length > 0) {
    const who = below(waiting)
    out = {
      ...out,
      text: `${out.text.replace(/\.$/, "")}. ${who[0].toUpperCase()}${who.slice(1)} ${waiting.length === 1 ? "waits" : "wait"} for a decision: ${namesOf(waiting)}`,
      ...to(waiting),
    }
  }
  return out
}

/** headline: the state of the newest turn, and of the agents it led to. */
export function headline({
  agents,
  ...of
}: Parameters<typeof ownHeadline>[0] & { agents?: Below }): Headline {
  const own = ownHeadline(of)
  return agents ? withBelow(own, of.turn.status, agents) : own
}

function ownHeadline({
  turn,
  position,
  issues,
  lastStep,
  steps,
}: {
  turn: ConversationTurn
  /** Its place in the session; absent for a run of no session. */
  position?: number
  /** What is known to have gone wrong in the turn. */
  issues: readonly Issue[]
  /** The index of its newest step; undefined: it has none. */
  lastStep?: number
  /** Its newest steps. */
  steps: readonly StepLine[]
}): Headline {
  const at = (step?: number, call?: string): Selection => ({
    turn: position === undefined ? undefined : turn.key,
    step,
    call: step === undefined ? undefined : call,
  })
  const label = (step: number) => stepLabel(position, step)
  const goTo = (step: number | undefined, call?: string) =>
    step === undefined
      ? {}
      : { go: at(step, call), goText: `Go to step ${label(step)}` }
  const reason = firstLine(reasonOf(turn.err))
  const stopped = stoppedAt(steps, lastStep)
  switch (turn.status) {
    case "waiting": {
      const [w] = waitsOf(turn)
      if (!w)
        return {
          text: "Waits for a decision. Which call it is about is not recorded.",
        }
      const step =
        w.step ??
        steps.findLast((s) => s.calls.some((c) => c.call_id === w.call_id))
          ?.step
      const tool = w.tool ?? "a call"
      const here = w.answer?.here !== false
      return {
        text: here
          ? `Waits for your decision: ${tool}`
          : `Waits for a decision in its app: ${tool}`,
        reason: here ? undefined : w.answer?.reason,
        go: at(step, w.call_id),
        goText: here ? "Decide" : "See the call",
      }
    }
    case "failed": {
      const step = issues.find((i) => i.kind === "run_failed")?.step ?? lastStep
      if (turn.error_type === "max_steps")
        return {
          text: `Stopped at its limit of ${plural(turn.steps, "step")}`,
          reason,
          ...goTo(lastStep),
        }
      if (turn.error_type === "worker_lost")
        return {
          text:
            step === undefined
              ? "The worker was lost. What was running may have happened."
              : `The worker was lost at step ${label(step)}. What was running may have happened.`,
          reason,
          ...goTo(step, stopped.call),
        }
      const lost = step === lastStep ? stopped.call : undefined
      return {
        text: step === undefined ? "Failed" : `Failed at step ${label(step)}`,
        // The step's own error, when it has one: the run's adds a number
        // of its own for the step, counted from 0.
        reason:
          firstLine(reasonOf(steps.find((s) => s.step === step)?.error)) ??
          reason ??
          "No reason is recorded.",
        ...goTo(step, lost),
      }
    }
    case "interrupted":
      return {
        text:
          lastStep === undefined
            ? "Stopped reporting. It may have gone on."
            : `Stopped reporting at step ${label(lastStep)}. It may have gone on.`,
        reason,
        ...goTo(lastStep, stopped.call),
      }
    case "unknown":
      return {
        text:
          lastStep === undefined
            ? "No record says what happened"
            : `No record says what happened after step ${label(lastStep)}`,
        ...goTo(lastStep, stopped.call),
      }
    case "ended":
      return {
        text: "Ended without an answer",
        reason:
          "A limit or a stop may have ended it; the records do not say which.",
        ...goTo(lastStep),
      }
    case "cancelled": {
      const lost = steps
        .find((s) => s.step === lastStep)
        ?.calls.find((c) => c.call_id === stopped.call)
      return {
        text: "Cancelled",
        reason:
          causeOf(turn) +
          (lost
            ? ` ${lost.name} may have happened: no record says how it ended.`
            : ""),
        ...(lost && goTo(lastStep, lost.call_id)),
      }
    }
    case "dropped":
      return { text: "The message was dropped before the agent read it" }
    case "queued":
      return { text: "Waits for a worker" }
    case "running":
      return {
        text:
          lastStep === undefined
            ? "Working"
            : `Working on step ${label(lastStep)}`,
      }
    case "succeeded": {
      const lost = issues.filter((i) => i.kind === "unknown")
      const n = turn.issues
      const text = n > 0 ? `Answered, with ${plural(n, "issue")}` : "Answered"
      const [first] = lost
      if (!first) return { text }
      return {
        text,
        reason:
          lost.length === 1
            ? `${first.tool ?? "A call"} may have happened: no record says how it ended.`
            : `${count(lost.length)} calls may have happened: no record says how they ended.`,
        ...goTo(first.step ?? undefined, first.call_id),
      }
    }
  }
}

const CAUSE: Record<string, string> = {
  user: "A person cancelled it.",
  "thread.closed": "The session was closed.",
  deadline: "Its deadline passed.",
}
const causeOf = (t: ConversationTurn) =>
  t.cancel_cause
    ? (CAUSE[t.cancel_cause] ?? `Recorded cause: ${t.cancel_cause}`)
    : "Who or what cancelled it is not recorded."
