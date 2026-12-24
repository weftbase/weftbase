// What a bar's length stands for. Time has the axis of scale.ts; tokens
// and cost are lengths from the left edge, a share of the largest bar.

import { cost, tokens, usd } from "@/lib/format"

import type { TraceNode } from "./model"

export type Measure = "time" | "tokens" | "cost"

export interface Amount {
  /** Absent: not known, or a sum that is only written. No bar. */
  value?: number
  /** The part of `value` the model read, for tokens. */
  read?: number
  text: string
  /** `text` where there is no room for words. */
  short: string
}

/** amountOf: the tokens or the cost of a row. undefined for a row that has
 * none of its own (a tool call, a wait). An agent whose steps are shown
 * under it only has its sum written: as a bar it would shrink theirs. */
export function amountOf(
  n: TraceNode,
  measure: Exclude<Measure, "time">,
  expanded: boolean
): Amount | undefined {
  if (n.base !== "agent" && n.base !== "model") return undefined
  if (n.running && n.base === "model") return undefined
  const sum = (value: number, text: string): Amount =>
    n.base === "agent"
      ? {
          value: expanded ? undefined : value,
          text: `${text} ${n.part ? "in these steps" : "in all"}`,
          short: text,
        }
      : { value, text, short: text }

  if (measure === "cost") {
    const c = n.cost
    const known = c?.cost_known ? c.cost_usd : (c?.cost_partial?.usd ?? null)
    if (!c || known === null || cost(c) === "unknown")
      return { text: "cost unknown", short: "unknown" }
    return sum(known, cost(c))
  }

  if (n.base === "model") {
    if (n.tokensIn === undefined && n.tokensOut === undefined)
      return { text: "tokens unknown", short: "unknown" }
    const read = n.tokensIn ?? 0
    const wrote = n.tokensOut ?? 0
    return {
      value: read + wrote,
      read,
      text: `${tokens(read)} in · ${tokens(wrote)} out`,
      short: tokens(read + wrote),
    }
  }
  const all = { value: 0, known: 0, unknown: 0 }
  const stack = [...n.children]
  for (let c = stack.pop(); c; c = stack.pop()) {
    for (const k of c.children) stack.push(k)
    if (c.base !== "model") continue
    if (c.tokensIn === undefined && c.tokensOut === undefined) all.unknown++
    else all.known++
    all.value += (c.tokensIn ?? 0) + (c.tokensOut ?? 0)
  }
  if (all.known === 0) return { text: "tokens unknown", short: "unknown" }
  return sum(
    all.value,
    `${all.unknown > 0 ? "at least " : ""}${tokens(all.value)}`
  )
}

/** amountTicks: the ruler for tokens and cost, some `minGap` pixels apart. */
export function amountTicks(
  max: number,
  width: number,
  measure: Exclude<Measure, "time">,
  minGap = 72
): { d: number; label: string }[] {
  if (!(max > 0) || !(width > 0)) return []
  const least = Math.max((max / width) * minGap, measure === "tokens" ? 1 : 0)
  const power = 10 ** Math.floor(Math.log10(least))
  const step =
    [1, 2, 5, 10].map((x) => x * power).find((x) => x >= least) ?? 10 * power
  return Array.from({ length: Math.floor(max / step) + 1 }, (_, i) => ({
    d: i * step,
    label: measure === "tokens" ? tokens(i * step) : usd(i * step),
  }))
}
