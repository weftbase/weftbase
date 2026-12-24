// The conversation's logic, without React: what a turn's one-line
// summary says, which one-line markers a turn gets (the calls a decision
// was asked for with what was decided, grants, steered messages,
// compactions, forks, subagent sessions), what is said in words when a
// turn has no reply, and the list of items the page draws top to bottom.
// Tested on the server's own documents (src/test/session.test.ts).

import { actorText } from "@/lib/actor"
import type { ConversationView } from "@/lib/api/sessions"
import { SESSION_LABEL } from "@/lib/api/status"
import { revisionOf } from "@/lib/api/steps"
import type {
  Approval,
  ConversationTurn,
  CostFields,
  HeldCall,
  HeldDecision,
  SessionDetail,
  SessionMark,
  SessionRow,
  SkippedTurn,
  TurnStatus,
  Usage,
} from "@/lib/api/types"
import {
  cost,
  costNote,
  dateTime,
  duration,
  tokens,
  tokensOf,
} from "@/lib/format"
import type { CostLike } from "@/lib/format"

// ── The summary line ────────────────────────────────────────────────

const plural = (n: number, one: string, many = `${one}s`) =>
  `${n} ${n === 1 ? one : many}`

/** A duration for a sentence: one decimal under a minute ("4.1s"). */
function shortDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`
  return duration(ms)
}

/** An open turn is still being worked on (or waited on). */
export const isOpen = (t: Pick<ConversationTurn, "status">) =>
  t.status === "running" || t.status === "waiting" || t.status === "queued"

/** turnTimes: the turn's own time, and how long a person had it. An
 * open turn is measured to now, one whose end is not stored to when it
 * was last heard of. */
export function turnTimes(
  t: ConversationTurn,
  now: number
): { own: number; waited: number } {
  const going = t.status === "waiting" && t.waiting
  const waited =
    t.waited_ms +
    (going ? Math.max(0, now - Date.parse(t.waiting?.oldest ?? "")) : 0)
  if (t.duration_ms !== null) return { own: t.duration_ms, waited }
  const end = isOpen(t) ? now : Date.parse(t.finished ?? t.last_seen)
  return { own: Math.max(0, end - Date.parse(t.started) - waited), waited }
}

/** summaryParts is the collapsed line of a turn:
 * "3 steps · 2 tools · 4.1s · waited 5.0s · $0.012". Zero tool calls and
 * no wait are left out; an unknown cost reads "cost unknown", never $0.
 * A turn with no run did nothing: a queued one says how long it has
 * waited for a worker, a dropped message nothing. */
export function summaryParts(t: ConversationTurn, now: number): string[] {
  const { own, waited } = turnTimes(t, now)
  if (t.run_count === 0) return isOpen(t) ? [shortDuration(own)] : []
  // A turn still going has no finished step and no cost yet: say what is
  // known so far, not "0 steps · cost unknown".
  const open = isOpen(t)
  const parts: string[] = []
  if (t.steps > 0 || !open) parts.push(plural(t.steps, "step"))
  if (t.tool_calls > 0) parts.push(plural(t.tool_calls, "tool"))
  parts.push(shortDuration(own))
  if (waited > 0) parts.push(`waited ${shortDuration(waited)}`)
  const c = cost(t)
  if (c !== "unknown") parts.push(c)
  else if (!open) parts.push("cost unknown")
  return parts
}

/** apartOf: what a turn or a session set off beside its own model calls,
 * never in its usage or cost: each by name, with its tokens and cost. */
export function apartOf(
  s: Pick<
    ConversationTurn,
    "delegated_usage" | "delegated_cost" | "generated_usage" | "generated_cost"
  > &
    Partial<Pick<SessionDetail, "summarizer_usage" | "summarizer_cost">>
): { label: string; title: string; usage: Usage; cost?: CostFields }[] {
  const out: ReturnType<typeof apartOf> = []
  if (s.delegated_usage)
    out.push({
      label: "Subagent sessions",
      title: "The sessions its calls started",
      usage: s.delegated_usage,
      cost: s.delegated_cost,
    })
  if (s.generated_usage)
    out.push({
      label: "Inside tools",
      title: "The model calls its tools made themselves",
      usage: s.generated_usage,
      cost: s.generated_cost,
    })
  if (s.summarizer_usage)
    out.push({
      label: "Summaries",
      title: "The model calls that shortened the conversation",
      usage: s.summarizer_usage,
      cost: s.summarizer_cost,
    })
  return out
}

/** summaryTitle: the figures the line leaves out, for its tooltip. */
export function summaryTitle(t: ConversationTurn): string | undefined {
  if (t.run_count === 0) return undefined
  const lines = [
    `${tokensOf(t.usage.input_tokens, t)} tokens in, ${tokens(t.usage.output_tokens)} out`,
  ]
  if (t.waited_ms > 0 || t.waiting)
    lines.push("The time it waited for a person is not in its own time")
  const why = t.cost_known ? undefined : costNote(t)
  if (why) lines.push(why)
  for (const a of apartOf(t))
    lines.push(
      `${a.label}, not in these figures: ${tokensOf(a.usage.input_tokens, a.cost)} tokens in, ${tokens(a.usage.output_tokens)} out, ${a.cost ? costWords(a.cost) : "cost unknown"}`
    )
  if (t.run_count > 1) lines.push(`${t.run_count} runs`)
  return lines.join("\n")
}

/** costWords is a cost inside a sentence. */
export function costWords(c: CostLike): string {
  const s = cost(c)
  return s === "unknown" ? "cost unknown" : s
}

/** costFact is a cost beside its label. */
export const costFact = (c: CostLike): string =>
  cost(c) === "unknown" ? "not known" : cost(c)

// ── What a turn without a reply says ────────────────────────────────

export interface TurnNote {
  tone: "danger" | "warning" | "muted"
  /** One sentence. */
  text: string
  /** The server's own error text, when there is one. */
  detail?: string
}

/** reasonOf: a recorded error, without what the page says itself: that
 * the worker was lost, and the step, which the runtime counts from 0 (an
 * error a run was given by another has it further in). Every error shown
 * beside a step's label goes through it. */
export const reasonOf = (err: string | null | undefined) =>
  err
    ?.replace(LOST, "")
    .replace(/weft: run failed at step \d+: /g, "")
    .replace(/(agent "[^"]*" failed) at step \d+/g, "$1") || undefined
export const LOST = /^worker_lost: /

const ERROR_KIND: Record<string, string> = {
  max_steps: "it reached its step limit",
  model_error: "a model call failed",
  tool_error: "a tool call failed",
  timeout: "it ran out of time",
  usage_limit: "it reached its usage limit",
  loop_detected: "it was repeating itself",
  worker_lost: "its worker was lost",
  no_approval_choice: "a tool does not say whether it needs approval",
}

const CANCEL_CAUSE: Record<string, string> = {
  user: "by a person",
  "thread.closed": "because the session was closed",
  deadline: "because its deadline passed",
}

/** offPath: the turn was rolled back, so the conversation went on
 * without it. Drawn dimmed and folded. */
export const offPath = (t: Pick<ConversationTurn, "ended_by">) =>
  t.ended_by?.policy === "rollback"

/** endedNote: a newer message ended this turn. `endedBy` is the position
 * of that message's turn, when it is known. */
function endedNote(
  t: ConversationTurn,
  endedBy?: number
): TurnNote | undefined {
  if (!t.ended_by) return undefined
  const by = endedBy ? `turn ${endedBy}` : "a newer message"
  return {
    tone: "muted",
    text: offPath(t)
      ? `Rolled back by ${by}: what this turn did is not part of the conversation that followed.`
      : `Interrupted by ${by}: the agent stopped here and went on with the newer message.`,
  }
}

/** turnNote: what stands where the reply would be, in words. null when
 * the turn has its reply and nothing more needs saying. */
export function turnNote(
  t: ConversationTurn,
  endedBy?: number
): TurnNote | null {
  const ended = endedNote(t, endedBy)
  if (ended) return ended
  const muted = (text: string): TurnNote => ({ tone: "muted", text })
  switch (t.status) {
    case "succeeded":
      return t.reply === null
        ? muted("The turn finished without a text reply.")
        : null
    case "failed": {
      const why = t.error_type ? ERROR_KIND[t.error_type] : undefined
      return {
        tone: "danger",
        text: why
          ? `No reply: the turn failed because ${why}.`
          : `No reply: the turn failed${t.error_type ? ` (${t.error_type})` : ""}.`,
        detail: reasonOf(t.err),
      }
    }
    case "cancelled": {
      const who = t.cancel_cause
        ? (CANCEL_CAUSE[t.cancel_cause] ?? `(${t.cancel_cause})`)
        : undefined
      return muted(`No reply: the turn was cancelled${who ? ` ${who}` : ""}.`)
    }
    case "interrupted":
      return muted(
        "No reply: the turn stopped reporting without an end. What it was doing may or may not have happened."
      )
    case "ended":
      return muted("This turn was not over when a later one began.")
    case "unknown":
      return muted(
        "The turn's last step asked for tool calls and nothing came after. A limit or a stop condition may have ended it there, or the calls may still have run: no record says."
      )
    case "dropped":
      return muted("The message was dropped before the agent started on it.")
    case "waiting":
      // The open wait says it, with the decision.
      return t.waits.some((w) => w.state === "waiting")
        ? null
        : muted("The turn waits for a decision; which call is not recorded.")
    case "running":
      return muted("The agent is working on it…")
    case "queued":
      return muted("Queued: waiting for a worker.")
  }
}

// ── Markers ─────────────────────────────────────────────────────────

export type MarkerKind =
  | "wait"
  | "approval"
  | "grant"
  | "message"
  | "compaction"
  | "fork"
  | "handoff"
  | "label"
  | "other"

export interface Fact {
  label: string
  value: string
  /** An id, a hash, a number: drawn in mono. */
  mono?: boolean
}

export interface Marker {
  key: string
  kind: MarkerKind
  /** The one line. */
  text: string
  /** When it happened (RFC 3339). */
  at: string
  /** Who / how / when and whatever else the record carries. */
  facts: Fact[]
  /** The exact arguments of the call decided, for the expanded view. */
  args?: { tool: string; value: unknown }[]
  /** Another session this marker points to (a fork, a subagent). */
  session?: string
  tone?: "warning" | "danger"
}

const str = (v: unknown): string | undefined =>
  typeof v === "string" && v !== "" ? v : undefined
const num = (v: unknown): number | undefined =>
  typeof v === "number" ? v : undefined

/** A line starts with a capital, except a tool's name. */
const startLine = (s: string) =>
  s.startsWith("a call ") ? `A${s.slice(1)}` : s

// ── The calls a decision was asked for ──────────────────────────────

/** A wait this short is not worth saying: a rule or a grant answered,
 * nobody was asked. */
const WAIT_WORTH_SAYING_MS = 100

/** One call as a person follows it: an edit closes an approval and opens
 * another for the same call, so the approvals of one call are one story,
 * oldest first. */
export type CallStory = readonly [HeldCall, ...HeldCall[]]

/** callStories groups a turn's held calls, an edited one with the
 * approval that went on from it. */
export function callStories(waits: readonly HeldCall[]): CallStory[] {
  const stories: [HeldCall, ...HeldCall[]][] = []
  const of = new Map<string, [HeldCall, ...HeldCall[]]>()
  for (const w of waits) {
    const story = w.revision_of ? of.get(w.revision_of) : undefined
    if (story) story.push(w)
    const mine: [HeldCall, ...HeldCall[]] = story ?? [w]
    if (!story) stories.push(mine)
    if (w.wait_id) of.set(w.wait_id, mine)
  }
  return stories
}

const newest = (s: CallStory): HeldCall => s[s.length - 1]

/** toolText: the tool of a held call, or that it is not known. */
const toolText = (w: HeldCall) => w.tool ?? "a call (its tool is not recorded)"

/** whoDecided: who gave a decision, as every screen names an actor.
 * undefined when the record names nobody. */
function whoDecided(d: HeldDecision): string | undefined {
  if (d.via === "operator" || d.via === "key" || d.via === "system")
    return actorText({ kind: d.via, id: d.who, name: d.actor_name })
  return actorText(d.who)
}

const names = (ds: readonly HeldDecision[]): string => {
  const all = new Set(ds.map(whoDecided).filter((x): x is string => !!x))
  return [...all].join(", ")
}

const by = (who: string) => (who ? ` by ${who}` : "")

/** heldText: what came of one call, without how long it took. */
function heldText(story: CallStory): {
  kind: MarkerKind
  text: string
  tone?: Marker["tone"]
} {
  const w = newest(story)
  const tool = toolText(w)
  const applied = w.decisions.filter((d) => d.applied)
  const last = applied.at(-1)
  const editors = names(
    story.flatMap((x) => x.decisions.filter((d) => d.outcome === "edit"))
  )
  const reason = last?.reason ? ` · ${last.reason}` : ""
  switch (w.state) {
    case "waiting":
      return { kind: "wait", text: `${tool} waits`, tone: "warning" }
    case "approved":
      // A grant answered: nobody was asked this time.
      if (last?.via === "grant")
        return {
          kind: "grant",
          text: `${tool} allowed by a grant${last.who ? ` from ${names([last])}` : ""}`,
        }
      if (story.length > 1)
        return {
          kind: "approval",
          text:
            `${tool} approved with edited arguments${by(editors)}` +
            (applied.length > 0 && names(applied) !== editors
              ? `, approved${by(names(applied))}`
              : "") +
            reason,
        }
      return {
        kind: "approval",
        text:
          `${tool} approved${by(names(applied))}` +
          (applied.some((d) => d.always) ? ", and for every later call" : "") +
          reason,
      }
    case "denied":
      return {
        kind: last?.via === "grant" ? "grant" : "approval",
        tone: "danger",
        text:
          last?.via === "grant"
            ? `${tool} refused by a grant${last.who ? ` from ${names([last])}` : ""}`
            : `${tool} refused${by(names(last ? [last] : []))}${reason}`,
      }
    case "resolved":
    case "resolve_error":
      return {
        kind: "approval",
        text:
          `${tool} answered for the tool${w.state === "resolved" ? "" : " with an error"}` +
          by(names(last ? [last] : [])) +
          reason,
      }
    case "edited":
      return {
        kind: "approval",
        text: `${tool}: arguments edited${by(editors)}; what came of it is not recorded`,
      }
    case "expired":
      return {
        kind: "approval",
        text: `${tool} expired: nobody decided in time`,
      }
    case "no_decision":
      return { kind: "approval", text: `${tool}: no decision is recorded` }
    case "ended":
      return {
        kind: "approval",
        text: `${tool}: the turn ended before a decision`,
      }
    case "not_recorded":
      return {
        kind: "grant",
        text: `${tool} decided by a grant; which way is not recorded`,
      }
  }
}

const DECISION: Record<string, string> = {
  approve: "approved",
  deny: "refused",
  edit: "edited the arguments",
  resolve: "answered for the tool",
  resolve_error: "answered for the tool with an error",
  expired: "expired",
  canceled: "cancelled",
  declined: "gave no verdict",
  timeout: "ran out of time",
  panic: "failed",
  not_recorded: "not recorded",
}

const VIA: Record<string, string> = {
  user: "a person",
  operator: "a person",
  key: "an API key",
  system: "the server",
  signed: "a signed decision",
  rule: "a rule",
  grant: "a grant",
  deadline: "its deadline",
  cancel: "a cancellation",
  tool_changed: "the tool changed",
}

const NOT_RECORDED: Record<string, string> = {
  reason: "why it needs a decision",
  deciders: "who may decide",
  args: "the arguments",
  expires_at: "when it expires",
  outcome: "the outcome",
}

function decisionFacts(d: HeldDecision): Fact[] {
  const who = whoDecided(d)
  const out: Fact[] = [
    {
      label: "Decision",
      value:
        (DECISION[d.outcome] ?? d.outcome) +
        by(who ?? (d.via ? (VIA[d.via] ?? d.via) : "")) +
        (d.applied
          ? ""
          : ` (it changed nothing${d.refused ? `: ${d.refused.replace(/_/g, " ")}` : ""})`),
    },
  ]
  if (d.via && who) out.push({ label: "How", value: VIA[d.via] ?? d.via })
  if (d.reason) out.push({ label: "Reason", value: d.reason })
  if (d.result)
    out.push({ label: "Answer given to the agent", value: d.result })
  if (d.always) out.push({ label: "For every later call", value: "yes" })
  if (d.at) out.push({ label: "Decided", value: dateTime(d.at) })
  if (d.grant_id) out.push({ label: "Grant", value: d.grant_id, mono: true })
  if (d.key_id) out.push({ label: "Key", value: d.key_id, mono: true })
  if (d.badge === "not_recorded")
    out.push({
      label: "Not recorded",
      value: "who decided, why, and the answer given",
    })
  return out
}

/** heldMarker: one call a decision was asked for and what came of it, in
 * one line: "Waited 3.0s · refund approved by Support desk (API key)". */
export function heldMarker(story: CallStory, fallbackAt: string): Marker {
  const asked = story[0]
  const w = newest(story)
  const told = heldText(story)
  const from = asked.requested_at
  const ms =
    from && w.closed_at ? Date.parse(w.closed_at) - Date.parse(from) : 0
  const waited = ms >= WAIT_WORTH_SAYING_MS
  const facts: Fact[] = []
  if (w.tool) facts.push({ label: "Tool", value: w.tool, mono: true })
  if (from) facts.push({ label: "Asked", value: dateTime(from) })
  facts.push(
    ...story.flatMap((x) => x.decisions).flatMap((d) => decisionFacts(d))
  )
  if (w.closed_at) facts.push({ label: "Closed", value: dateTime(w.closed_at) })
  if ((w.approvers_needed ?? 0) > 1)
    facts.push({
      label: "Approvals",
      value: `${w.approvers_counted} of ${w.approvers_needed}`,
    })
  const missing = (w.not_recorded ?? []).map((p) => NOT_RECORDED[p] ?? p)
  if (missing.length)
    facts.push({ label: "Not recorded", value: missing.join(", ") })
  const args = story
    .filter((x) => x.args !== undefined)
    .map((x) => ({ tool: x.tool ?? "the call", value: x.args }))
  return {
    key: `held:${asked.wait_id ?? asked.approval_id ?? `${asked.call_id}/${asked.step}`}`,
    ...told,
    kind: waited ? "wait" : told.kind,
    text: waited
      ? `Waited ${shortDuration(ms)} · ${told.text}`
      : startLine(told.text),
    at: from ?? w.closed_at ?? fallbackAt,
    facts,
    args: args.length ? args : undefined,
  }
}

/** A call that waits for a decision now. */
export interface OpenCall {
  key: string
  call: HeldCall
  /** "1 approval needed", "2 approvals needed, 1 so far"… */
  approvers: string
  /** "24 Dec 2026, 18:45". Undefined when the server names no expiry. */
  expires?: string
  /** What to say instead of the arguments when they are not recorded. */
  noArgs?: string
  /** Set when Weftbase can take the answer: what the decision is of. */
  decide?: Pick<Approval, "id" | "tool" | "args" | "args_sha256" | "expires_at">
  /** Set when it cannot: who can. */
  elsewhere?: string
}

/** openCalls: the calls that wait for a decision, oldest first. */
export const openCalls = (t: Pick<ConversationTurn, "waits">): OpenCall[] =>
  callStories(t.waits)
    .filter((s) => newest(s).state === "waiting")
    .map((story) => {
      const call = newest(story)
      const missing = call.not_recorded ?? []
      const editors = names(
        story.flatMap((x) => x.decisions.filter((d) => d.outcome === "edit"))
      )
      const n = call.approvers_needed
      // A decision is bound to the call's arguments by their hash.
      const decide =
        call.answer?.here && call.approval_id && call.args_sha256
          ? {
              id: call.approval_id,
              tool: call.tool ?? "a tool",
              args: call.args,
              args_sha256: call.args_sha256,
              expires_at: call.expires_at,
            }
          : undefined
      return {
        key: call.wait_id ?? call.approval_id ?? call.call_id,
        call,
        approvers:
          n === undefined
            ? `${plural(call.approvers_counted, "approval")} so far; how many are needed is not recorded`
            : `${plural(n, "approval")} needed` +
              (n > 1 || call.approvers_counted > 0
                ? `, ${call.approvers_counted} so far`
                : ""),
        expires: call.expires_at
          ? dateTime(call.expires_at)
          : missing.includes("expires_at")
            ? "not recorded"
            : undefined,
        noArgs:
          call.args !== undefined
            ? undefined
            : call.revision_of
              ? `The arguments were edited${by(editors)}; the new ones are not recorded.`
              : "The arguments are not recorded.",
        decide,
        elsewhere: decide
          ? undefined
          : (call.answer?.reason ??
            "Weftbase cannot take this decision; who can is not recorded."),
      }
    })

// ── The session's records ───────────────────────────────────────────

const FIELD_LABEL: Record<string, string> = {
  tool: "Tool",
  via: "How",
  scope: "Scope",
  outcome: "Outcome",
  reason: "Reason",
  state: "State",
  input: "Kind",
  uses: "Uses",
  max_uses: "Most uses",
  expiry: "Expires",
  args: "Conditions on the arguments",
  name: "Name",
  target: "Entry",
  from_entry: "From entry",
  to_entry: "To entry",
  child_session: "Session",
  new_session: "New session",
  call_id: "Call",
  grant_id: "Grant",
  receipt_id: "Receipt",
  args_sha256: "Arguments hash",
  messages_before: "Messages before",
  messages_after: "Messages after",
  tokens_before: "Tokens before",
  tokens_after: "Tokens after",
  summarizer_model: "Summarized by",
  summarizer_usage: "Summarizer's tokens",
  replaced: "Messages replaced",
  entries: "Entries",
  hash: "Summary hash",
  who: "Who",
  text: "Message",
  prompt: "Prompt",
  summary: "Summary",
}

const MONO =
  /(_id|_entry|_sha256|^hash|^target|_session|^entries|^uses|tokens_|messages_|^replaced)$|^(call_id|key_id)/

function valueText(v: unknown): string {
  if (typeof v === "string") return v
  if (typeof v === "number" || typeof v === "boolean") return String(v)
  if (v && typeof v === "object") {
    const o = v as Record<string, unknown>
    // {provider, name} and {input_tokens, output_tokens} read better flat.
    if (typeof o.name === "string")
      return [o.provider, o.name].filter(Boolean).join(" ")
    if (typeof o.input_tokens === "number")
      return `${tokens(o.input_tokens)} in, ${tokens(num(o.output_tokens) ?? 0)} out`
  }
  return JSON.stringify(v)
}

/** markFacts: who, how, when first, then every other field the record
 * carries, so the expanded marker hides nothing. */
export function markFacts(m: SessionMark): Fact[] {
  const facts: Fact[] = []
  const who = actorText(str(m.content?.who))
  if (who) facts.push({ label: "Who", value: who })
  const via = str(m.fields.via)
  if (via) facts.push({ label: "How", value: via })
  facts.push({ label: "When", value: dateTime(m.fact_at ?? m.at) })
  for (const [k, v] of Object.entries(m.content ?? {})) {
    if (k === "who" || v === "" || v === null || v === undefined) continue
    facts.push({ label: FIELD_LABEL[k] ?? k, value: valueText(v) })
  }
  for (const [k, v] of Object.entries(m.fields)) {
    if (k === "via" || v === "" || v === null || v === undefined) continue
    facts.push({
      label: FIELD_LABEL[k] ?? k.replace(/_/g, " "),
      value: valueText(v),
      mono: MONO.test(k),
    })
  }
  if (m.entry) facts.push({ label: "Entry", value: m.entry, mono: true })
  if (m.content_mark === "stripped")
    facts.push({ label: "Content", value: GONE })
  if (m.kind === "compaction")
    facts.push({
      label: "Gone",
      value: "What it removed is not reported by weft.",
    })
  return facts
}

const GONE = "removed before it got here"

/** What became of a message sent into a running turn, by its receipt's
 * state. */
const STEER: Record<string, string> = {
  delivered: "Message added to the running turn",
  queued: "Message held for a queued turn",
  dropped: "Message for the running turn was dropped",
}

const SUBAGENT_STATE: Record<string, string> = {
  answered: "it answered",
  failed: "it failed",
  canceled: "it was cancelled",
}

const TURN_END: Record<string, string> = {
  answered: "The turn ended with an answer",
  failed: "The turn failed",
  canceled: "The turn was cancelled",
  dropped: "The turn was cancelled before it started",
}

/** What came of a person's answer to a call whose outcome was unknown. */
const RESOLVED: Record<string, string> = {
  done: "it was done",
  not_done: "it was not done",
  refused: "the answer could not be applied",
  conflict: "the tool's own answer came later and says otherwise, check it",
}

/** recordText: the one line of a session's record. */
export function recordText(m: SessionMark): MarkLine {
  const line = markText(m)
  return m.content_mark === "stripped"
    ? { ...line, text: `${line.text} · its content was ${GONE}` }
    : line
}

interface MarkLine {
  kind: MarkerKind
  text: string
  tone?: Marker["tone"]
  session?: string
}

function markText(m: SessionMark): MarkLine {
  const f = m.fields
  const tool = str(f.tool)
  switch (m.kind) {
    case "grant.mint": {
      const reason = str(m.content?.reason)
      return {
        kind: "grant",
        text:
          (f.deny === true
            ? `Grant given: ${tool ?? "a tool"} is refused without asking`
            : `Grant given: ${tool ?? "a tool"} may run without asking`) +
          (f.scope === "session" ? ", for this session" : "") +
          (reason ? ` · ${reason}` : ""),
      }
    }
    case "grant.revoke": {
      const uses = num(f.uses)
      return {
        kind: "grant",
        text:
          `Grant revoked${tool ? `: ${tool}` : ""}` +
          (uses !== undefined ? `, after ${plural(uses, "use")}` : ""),
      }
    }
    case "grant.expire":
      return { kind: "grant", text: `Grant used up${tool ? `: ${tool}` : ""}` }
    case "grant.use": {
      const uses = num(f.uses)
      const most = num(f.max_uses)
      return {
        kind: "grant",
        text:
          `${tool ?? "A call"} ${f.outcome === "denied" ? "refused" : "allowed"} by a grant` +
          (uses === undefined
            ? ""
            : `, use ${uses}${most === undefined ? "" : ` of ${most}`}`),
      }
    }
    case "approval.request":
      return {
        kind: "wait",
        text: `Asked for a decision: ${tool ?? "its tool is not recorded"}`,
      }
    case "approval.decision": {
      const outcome = str(f.outcome)
      const who = actorText(str(m.content?.who))
      const reason = str(m.content?.reason)
      return {
        kind: "approval",
        text:
          (outcome
            ? `Decision: ${DECISION[outcome] ?? outcome}`
            : "Decision: not recorded") +
          (who ? ` by ${who}` : "") +
          (reason ? ` · ${reason}` : ""),
      }
    }
    case "receipt": {
      const state = str(f.state) ?? ""
      if (f.input !== "steer")
        return {
          kind: "message",
          text: `Message ${state || "received"}`,
        }
      const text = str(m.content?.text)
      return {
        kind: "message",
        text:
          (STEER[state] ?? "Message sent into the running turn") +
          (text ? `: “${text}”` : ""),
      }
    }
    case "interrupt":
      return { kind: "message", text: "The turn was interrupted" }
    case "rewind":
      return { kind: "fork", text: "The conversation went back to before this" }
    case "compaction": {
      const before = num(f.tokens_before)
      const after = num(f.tokens_after)
      return {
        kind: "compaction",
        text:
          before !== undefined && after !== undefined
            ? `Context compacted: ${tokens(before)} → ${tokens(after)} tokens`
            : "Context compacted",
      }
    }
    case "uncompact":
      return { kind: "compaction", text: "A compaction was undone" }
    case "pin":
      return {
        kind: "compaction",
        text: "An entry was pinned: compaction keeps it",
      }
    case "branch":
      return {
        kind: "fork",
        text: "Branched here: the conversation went on from an earlier point",
      }
    case "fork": {
      const to = str(f.new_session)
      return {
        kind: "fork",
        text: to ? "Forked here into another session" : "Forked here",
        session: to,
      }
    }
    case "turn.end": {
      const reason = str(f.reason)
      return {
        kind: "message",
        text:
          (TURN_END[str(f.state) ?? ""] ?? "The turn ended") +
          (reason && reason !== "canceled"
            ? `: ${ERROR_KIND[reason] ?? reason}`
            : ""),
      }
    }
    case "call.resolve":
      return {
        kind: "approval",
        text: `A person said what came of a call: ${RESOLVED[str(f.state) ?? ""] ?? "their answer is not recorded"}`,
      }
    case "label": {
      const name = str(f.name)
      return { kind: "label", text: `Labelled${name ? ` “${name}”` : ""}` }
    }
    case "subagent.call":
      return {
        kind: "handoff",
        text: "Handed to a subagent session",
        session: str(f.child_session),
      }
    case "subagent.result":
      return {
        kind: "handoff",
        text: `Back from a subagent session: ${SUBAGENT_STATE[str(f.state) ?? ""] ?? "how it ended is not recorded"}`,
        session: str(f.child_session),
      }
  }
  return {
    kind: "other",
    text: `A record this version does not know: ${m.kind}`,
  }
}

const markKey = (m: SessionMark) => `mark:${m.entry ?? ""}:${m.kind}:${m.at}`

/** isOf: whether a record is of a held call: by its wait, and by the call
 * id, which may come again in every step, only where one of them names
 * no wait. */
export const isOf = (
  m: SessionMark,
  w: Pick<HeldCall, "wait_id" | "call_id">
): boolean => {
  if (!m.kind.startsWith("approval.") && m.kind !== "grant.use") return false
  const wait = str(m.fields.wait_id)
  return wait && w.wait_id
    ? wait === w.wait_id
    : w.call_id === str(m.fields.call_id)
}

/** markMarkers turns a session's records into markers, each thing told
 * once: a call given to a subagent session and its answer are one line,
 * and what a call's approvals did is left to the turn's waits (`told`). */
export function markMarkers(
  marks: readonly SessionMark[],
  told: readonly Pick<HeldCall, "wait_id" | "call_id">[] = []
): Marker[] {
  const out: Marker[] = []
  const calls = new Map<string, Marker>()
  for (const m of marks) {
    const call = str(m.fields.call_id)
    // The turn's own line says how it ended.
    if (m.kind === "turn.end") continue
    // The receipt of a plain message: the message is a turn itself.
    if (m.kind === "receipt" && m.fields.input !== "steer") continue
    if (told.some((w) => isOf(m, w))) continue
    // The call id alone may come again in every step.
    const subagent = `${call} ${str(m.fields.child_session)}`
    if (m.kind === "subagent.result") {
      const asked = calls.get(subagent)
      if (asked) {
        const state = SUBAGENT_STATE[str(m.fields.state) ?? ""]
        if (state) asked.text = `Handed to a subagent session: ${state}`
        asked.facts.push({
          label: "Settled",
          value: dateTime(m.fact_at ?? m.at),
        })
        continue
      }
    }
    const marker: Marker = {
      key: markKey(m),
      ...recordText(m),
      at: m.fact_at ?? m.at,
      facts: markFacts(m),
    }
    if (m.kind === "subagent.call") calls.set(subagent, marker)
    out.push(marker)
  }
  return out
}

// ── Calls decided in advance ────────────────────────────────────────

/** A decision given for later calls (a grant), as far as its records say. */
export interface Grant {
  id: string
  tool?: string
  /** It refuses the calls; else it lets them run. */
  deny: boolean
  /** Of the record that made it; absent when that one is not loaded. */
  made?: string
  by?: string
  reason?: string
  /** Absent: no record counts them. */
  uses?: number
  most?: number
  expiry?: string
  /** How many conditions the arguments must meet; weft does not say
   * which. */
  conditions?: number
  end?: "used up" | "revoked"
}

/** grantsOf: the grants a session's records speak of, oldest first. */
export function grantsOf(marks: readonly SessionMark[]): Grant[] {
  const all = new Map<string, Grant>()
  for (const m of marks) {
    const id = m.kind.startsWith("grant.") && str(m.fields.grant_id)
    if (!id) continue
    const g = all.get(id) ?? { id, deny: false }
    all.set(id, g)
    const f = m.fields
    g.tool ??= str(f.tool)
    g.most ??= num(f.max_uses)
    g.uses = num(f.uses) ?? g.uses
    if (m.kind === "grant.mint") {
      g.made = m.fact_at ?? m.at
      g.deny = f.deny === true
      g.by = actorText(str(m.content?.who))
      g.reason = str(m.content?.reason)
      g.expiry = str(f.expiry)
      g.conditions = num(f.args)
      g.uses ??= 0
    } else if (m.kind === "grant.revoke") g.end = "revoked"
    else if (m.kind === "grant.expire") g.end = "used up"
  }
  return [...all.values()]
}

/** saidByNote: records that only repeat what the turn's closing sentence
 * says (endedNote): that a newer message interrupted it or rolled it
 * back. */
const saidByNote = (t: ConversationTurn, m: SessionMark) =>
  !!t.ended_by &&
  (m.kind === "interrupt" ||
    (m.kind === "rewind" && m.fields.reason === "rollback"))

/** turnMarkers: everything that happened inside a turn besides the
 * model's work, in time order: the calls a decision was asked for and
 * what came of them, and the session's records. What still waits is not
 * here (openCalls). */
export function turnMarkers(t: ConversationTurn): Marker[] {
  const held: Marker[] = []
  // The same grant allowing the same tool several times is one line.
  const granted = new Map<string, { marker: Marker; line: string; n: number }>()
  for (const story of callStories(t.waits)) {
    if (newest(story).state === "waiting") continue
    const marker = heldMarker(story, t.started)
    const seen = marker.kind === "grant" ? granted.get(marker.text) : undefined
    if (seen) {
      seen.marker.text = `${seen.line}, ${++seen.n} times`
      continue
    }
    if (marker.kind === "grant")
      granted.set(marker.text, { marker, line: marker.text, n: 1 })
    held.push(marker)
  }
  const marks = markMarkers(
    t.marks.filter((m) => !saidByNote(t, m)),
    t.waits
  )
  return [...held, ...marks].sort((a, b) => Date.parse(a.at) - Date.parse(b.at))
}

// ── The page's items ────────────────────────────────────────────────

export type Item =
  | { type: "older"; key: string; count: number }
  | {
      /** The session is a fork: said once, above its first turn. */
      type: "origin"
      key: string
      session: string
      /** The number of the origin's turn the fork was made after, when
       * the server says which turns are the origin's. */
      turn?: number
    }
  | { type: "gap"; key: string; text: string }
  | { type: "mark"; key: string; marker: Marker }
  | {
      type: "turn"
      key: string
      turn: ConversationTurn
      /** Its place among the session's turns, counted from 1: the number
       * shown. (The session's own numbers can repeat or be missing.) */
      position: number
      markers: Marker[]
      /** The calls of it that wait for a decision. */
      open: OpenCall[]
      note: TurnNote | null
      offPath: boolean
      /** What the turn says of its steps: another one means they may
       * have changed. Every reader of the steps goes by this one: two
       * that differ would each make the other read again, for ever. */
      revision: string
      /** The position of the turn whose message ended this one. */
      endedBy?: number
    }

/** positionOfTurn: the position and the key of the turn the session
 * numbers `n`, among the turns a view has loaded. */
export function positionOfTurn(
  c: Pick<ConversationView, "turns" | "offset">,
  n: number
): { position: number; key: string } | undefined {
  const i = c.turns.findIndex((t) => t.turn === n)
  return i < 0 ? undefined : { position: c.offset + i + 1, key: c.turns[i].key }
}

/** forkOrigin splits a fork's "<origin session>#<entry>". */
export function forkOrigin(v: string): { session: string; entry?: string } {
  const i = v.lastIndexOf("#")
  return i < 0
    ? { session: v }
    : { session: v.slice(0, i), entry: v.slice(i + 1) }
}

/** skippedText is the one muted line for turn numbers no turn has, with
 * the server's sentence for why. */
const skippedText = (s: SkippedTurn): string =>
  `${plural(s.to - s.turn + 1, "turn")} not shown here: ${s.note}.`

/** buildItems lays the conversation out top to bottom: a "load older"
 * row when earlier turns are not loaded, where a fork came from
 * (`forkedFrom`: the session's forked_from_session), each turn with its
 * markers, the session's own records (filed under no turn) where they
 * fall in time, and one line per range of turns the server says it has
 * no record of. */
export function buildItems(
  c: ConversationView,
  { forkedFrom }: { forkedFrom?: string } = {}
): Item[] {
  const items: Item[] = []
  if (c.offset > 0) items.push({ type: "older", key: "older", count: c.offset })
  const forked = c.skipped.find((s) => s.reason === "forked")
  const origin =
    forked?.session_id ?? (forkedFrom && forkOrigin(forkedFrom).session)
  if (origin && c.offset === 0)
    items.push({
      type: "origin",
      key: "origin",
      session: origin,
      turn: forked?.to,
    })
  const loose = markMarkers(c.sessionMarks)
    .map((marker) => ({ marker, t: Date.parse(marker.at) }))
    .sort((a, b) => a.t - b.t)
  // Records older than the first loaded turn belong with the turns that
  // are not loaded.
  const first = c.turns[0] ? Date.parse(c.turns[0].started) : -Infinity
  let li = 0
  if (c.offset > 0) while (li < loose.length && loose[li].t < first) li++

  const positions = new Map(
    c.turns.map((t, i) => [t.key, c.offset + i + 1] as const)
  )
  const gaps = c.skipped.filter((s) => s.reason !== "forked")

  for (const turn of c.turns) {
    const started = Date.parse(turn.started)
    for (; li < loose.length && loose[li].t < started; li++)
      items.push({
        type: "mark",
        key: loose[li].marker.key,
        marker: loose[li].marker,
      })
    // The ranges are in order; each stands before the first turn past it.
    while (gaps.length > 0 && gaps[0].to < turn.turn) {
      const s = gaps.shift()!
      items.push({
        type: "gap",
        key: `skipped:${s.turn}`,
        text: skippedText(s),
      })
    }
    const endedBy = turn.ended_by && positions.get(turn.ended_by.key)
    items.push({
      type: "turn",
      key: turn.key,
      turn,
      position: positions.get(turn.key)!,
      markers: turnMarkers(turn),
      open: openCalls(turn),
      note: turnNote(turn, endedBy),
      offPath: offPath(turn),
      revision: revisionOf(turn),
      endedBy,
    })
  }
  for (; li < loose.length; li++)
    items.push({
      type: "mark",
      key: loose[li].marker.key,
      marker: loose[li].marker,
    })
  return items
}

// ── The list's outcome strip ────────────────────────────────────────

export interface OutcomeStrip {
  /** One per turn shown, oldest first. */
  dots: TurnStatus[]
  /** Older turns the strip leaves out. */
  earlier: number
  /** "3 turns: 2 answered, 1 failed". */
  title: string
}

const STRIP_MAX = 8

/** outcomeStrip reads a session row's `outcomes` (the newest turns'
 * statuses, oldest first) as one dot per turn. */
export function outcomeStrip(
  s: Pick<SessionRow, "turns" | "outcomes">,
  max = STRIP_MAX
): OutcomeStrip {
  const all = s.outcomes ?? []
  const dots = all.slice(-max)
  const total = s.turns
  const counts = new Map<TurnStatus, number>()
  for (const d of all) counts.set(d, (counts.get(d) ?? 0) + 1)
  const parts = [...counts].map(
    ([k, n]) => `${n} ${SESSION_LABEL[k].toLowerCase()}`
  )
  return {
    dots,
    earlier: Math.max(0, total - dots.length),
    title: `${plural(total, "turn")}${parts.length ? `: ${parts.join(", ")}` : ""}${
      all.length < total ? ` (the newest ${all.length})` : ""
    }`,
  }
}

/** sessionTitle: the title, else the first message, else what is known. */
export function sessionTitle(
  s: Pick<SessionRow, "title" | "first_prompt" | "content_off"> | undefined
): string {
  if (!s) return "Session"
  return (
    s.title ||
    s.first_prompt ||
    (s.content_off ? "Content not recorded" : "Untitled session")
  )
}
