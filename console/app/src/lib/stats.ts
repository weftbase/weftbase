// The Overview's numbers, worked out from GET /v1/stats. Pure.
//
// by=total gives the window's runs by status (the tiles and the chart).
// The Breakdown table reads one grouped answer per segment:
//   agent  its runs by status (`outcomes`), and the turns it answered
//   model  every run that used the model; rates are per model call
//   tool   every run that called the tool; rates are per call that ran
//   error  failed runs by error kind (a cancelled run has none)

import type {
  CostFields,
  OutcomeBucket,
  Stats,
  StatsGroup,
  StatsTotal,
  StatsTurns,
} from "./api/types"
import {
  DASH,
  cost,
  costNote,
  count,
  percent,
  tokens,
  tokensOf,
} from "./format"
import type { Breakdown, RunsSearch } from "./search"

export interface Figure {
  value: string
  hint?: string
  title?: string
  tone?: "default" | "danger"
}

/** "2 of 12 finished runs failed", the cancelled ones named beside. */
export const failureNote = (
  o: Pick<OutcomeBucket, "succeeded" | "failed" | "cancelled">
): string =>
  `${count(o.failed)} of ${count(o.succeeded + o.failed)} finished runs failed` +
  (o.cancelled > 0
    ? `; ${count(o.cancelled)} cancelled, which is no failure`
    : "")

const TURN_WORDS = [
  "succeeded",
  "failed",
  "cancelled",
  "waiting",
  "running",
  "queued",
  "interrupted",
  "ended",
  "unknown",
  "dropped",
] as const

/** "8 turns of its sessions: 6 succeeded, 1 failed, 1 waiting". */
export function turnsNote(t: StatsTurns, of = "its sessions"): string {
  if (t.count === 0) return `No turn of ${of} in this window`
  const words = TURN_WORDS.filter((k) => t[k] > 0).map(
    (k) => `${count(t[k])} ${k}`
  )
  return `${count(t.count)} ${t.count === 1 ? "turn" : "turns"} of ${of}: ${words.join(", ")}`
}

/** What an answer left out, a sentence each. */
export function statsNotes(
  s: Partial<
    Pick<Stats, "groups_cut" | "outcomes_capped" | "turns_capped"> &
      Pick<StatsTotal, "capped">
  >
): string[] {
  const out: string[] = []
  if (s.capped || s.outcomes_capped)
    out.push("The runs counted are only the newest of this window.")
  if (s.turns_capped)
    out.push(
      "The turns, summaries and refused calls counted are only those of the newest sessions of this window."
    )
  if (s.groups_cut) out.push(`${count(s.groups_cut)} more rows are not shown.`)
  return out
}

/** The cost of some calls: a dash when they used no tokens. */
const costOf = (c: CostFields, used: number) =>
  used > 0
    ? { cost: cost(c), costTitle: costNote(c) }
    : { cost: DASH, costTitle: undefined }

/** The four tiles: runs, failure rate, cost, tokens. */
export function figuresOf(t: OutcomeBucket): {
  runs: Figure
  failureRate: Figure
  cost: Figure
  tokens: Figure
} {
  const finished = t.succeeded + t.failed
  const beside = [
    t.turns &&
      t.turns.count > 0 &&
      `${count(t.turns.count)} ${t.turns.count === 1 ? "turn" : "turns"}`,
    t.cancelled > 0 && `${count(t.cancelled)} cancelled`,
    t.waiting > 0 && `${count(t.waiting)} waiting`,
    t.running > 0 && `${count(t.running)} running`,
    t.queued > 0 && `${count(t.queued)} queued`,
  ].filter(Boolean)
  const used = t.input_tokens + t.output_tokens
  return {
    runs: {
      value: count(t.runs),
      hint: beside.join(" · ") || undefined,
      title: t.turns?.count
        ? `A run is one start of an agent; in a session every model step is one. ${turnsNote(t.turns, "sessions")}.`
        : undefined,
    },
    failureRate: {
      value: percent(t.failure_rate),
      hint:
        finished > 0
          ? `${count(t.failed)} of ${count(finished)} failed`
          : undefined,
      title:
        "Failed runs out of the runs that finished (succeeded or failed). Cancelled runs are not failures.",
      tone: t.failed > 0 ? "danger" : "default",
    },
    cost: {
      value: costOf(t, used).cost,
      hint:
        used === 0 || t.cost_known
          ? undefined
          : t.unpriced_models?.length
            ? `no price for ${t.unpriced_models.join(", ")}`
            : "a part is not known",
      title: costOf(t, used).costTitle,
    },
    tokens: {
      value: used === 0 ? DASH : tokensOf(used, t),
      hint:
        used === 0
          ? undefined
          : `${tokens(t.input_tokens)} in · ${tokens(t.output_tokens)} out`,
    },
  }
}

/** One bar of a sparkline: a count and the failed part of it. */
export interface SparkPoint {
  total: number
  failed: number
}

export interface BreakdownRow {
  key: string
  runs: number
  /** by=agent: the turns it answered, and how they went. */
  turns?: number
  turnsNote?: string
  /** Calls of the tool or model (a per-call row). */
  calls?: number
  /** What the calls leave out: the refused ones. */
  callsNote?: string
  /** null: not a rate that applies (an error kind is all failures). */
  failureRate: number | null
  /** What the rate counts: "2 of 12 finished runs failed". */
  failureNote?: string
  p50: number | undefined
  p95: number | undefined
  /** undefined: none to count (a tool call has no tokens). */
  tokens: string | undefined
  cost: string
  costTitle?: string
  spark: SparkPoint[]
  /** The Runs list filters this row's numbers link to. */
  link: Partial<RunsSearch>
  /** The same, narrowed to the failures. */
  failedLink: Partial<RunsSearch>
}

export const BREAKDOWN_LABEL: Record<Breakdown, string> = {
  agent: "Agent",
  model: "Model",
  tool: "Tool",
  error: "Error kind",
}

/** What a segment's rows count, where they do not add up to the
 * figures above (a run that used two models is in two rows): the
 * table's caption. The agent and error-kind rows are plain top-level
 * runs and need none. */
export const BREAKDOWN_NOTE: Partial<Record<Breakdown, string>> = {
  model:
    "Every run that used the model, subagent runs included. Failure rate and durations are per model call.",
  tool: "Every run that called the tool, subagent runs included. Failure rate and durations are per call.",
}

const ms = (d: { p50: number; p95: number } | null | undefined) => ({
  p50: d?.p50,
  p95: d?.p95,
})

/** What an agent's cost has in it or beside it that its row does not
 * say. */
function agentApart(g: StatsGroup): string[] {
  const out: string[] = []
  if (g.summaries)
    out.push(
      `${count(g.summaries)} ${g.summaries === 1 ? "summary" : "summaries"} of its sessions included`
    )
  const d = g.delegated
  if (d && d.runs > 0)
    out.push(
      `Its subagents' ${count(d.runs)} ${d.runs === 1 ? "run" : "runs"} not included: ${cost(d)}`
    )
  return out
}

function agentRow(g: StatsGroup): BreakdownRow {
  const o = g.outcomes
  if (!o) return callRow(g, "runs", { agent: g.key })
  const finished = o.succeeded + o.failed
  const used = o.input_tokens + o.output_tokens
  const own = costOf(o, used)
  return {
    key: g.key,
    runs: o.runs,
    failureRate: o.failure_rate,
    turns: g.turns?.count,
    turnsNote: g.turns ? turnsNote(g.turns) : undefined,
    failureNote: finished > 0 ? failureNote(o) : "No run has finished",
    ...ms(o.duration_ms),
    tokens: used > 0 ? tokensOf(used, o) : undefined,
    cost: own.cost,
    costTitle:
      [own.costTitle, ...agentApart(g)].filter(Boolean).join("\n") || undefined,
    spark: (g.outcome_series ?? []).map((b) => ({
      total: b.runs,
      failed: b.failed,
    })),
    link: { agent: g.key },
    failedLink: { agent: g.key, status: "failed" },
  }
}

/** callsFailed: the calls a failure rate is of, and those it leaves out. */
export function callsFailed(
  g: { calls: number; failed_calls: number; unknown_calls?: number },
  unit = "calls"
) {
  const unknown = g.unknown_calls ?? 0
  return [
    `${count(g.failed_calls)} of ${count(g.calls - unknown)} ${unit} failed`,
    unknown > 0 &&
      `${count(unknown)} more may or may not have done ${unknown === 1 ? "its" : "their"} work`,
  ]
    .filter(Boolean)
    .join("; ")
}

/** A row whose rate is per call (a model, a tool). */
function callRow(
  g: StatsGroup,
  unit: string,
  link: Partial<RunsSearch>
): BreakdownRow {
  const used = g.input_tokens + g.output_tokens
  return {
    key: g.key,
    runs: g.runs,
    calls: g.calls,
    callsNote:
      g.denials > 0 ? `${count(g.denials)} more were refused` : undefined,
    failureRate: g.calls > 0 ? g.failure_rate : null,
    failureNote: g.calls > 0 ? callsFailed(g, unit) : undefined,
    ...ms(g.duration_ms),
    tokens: used > 0 ? tokensOf(used, g) : undefined,
    ...costOf(g, used),
    spark: g.series.map((b) => ({ total: b.calls, failed: b.failed_calls })),
    link,
    failedLink: { ...link, status: "failed" },
  }
}

function errorRow(g: StatsGroup): BreakdownRow {
  const used = g.input_tokens + g.output_tokens
  const link: Partial<RunsSearch> = { error: g.key, status: "failed" }
  return {
    key: g.key,
    runs: g.runs,
    failureRate: null,
    ...ms(g.duration_ms),
    tokens: used > 0 ? tokensOf(used, g) : undefined,
    ...costOf(g, used),
    spark: g.series.map((b) => ({ total: b.runs, failed: b.failed })),
    link,
    failedLink: link,
  }
}

/** breakdownRows turns one grouped stats answer into the table's rows,
 * most runs first. */
export function breakdownRows(by: Breakdown, stats: Stats): BreakdownRow[] {
  const rows = stats.groups
    .filter((g) => g.key !== "")
    .map((g) =>
      by === "agent"
        ? agentRow(g)
        : by === "model"
          ? callRow(g, "model calls", { model: g.key, sub: true })
          : by === "tool"
            ? callRow(g, "calls", { tool: g.key, sub: true })
            : errorRow(g)
    )
  return rows.sort((a, b) => b.runs - a.runs || a.key.localeCompare(b.key))
}
