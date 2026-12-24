// Number, time and money formats. One place, so every screen agrees.
// The rule: a value the server does not know reads "unknown" or "—",
// never a made-up zero.

import type { CostFields } from "./api/types"
import { serverNow } from "./clock"

export const DASH = "—"

const nf = new Intl.NumberFormat("en-US")

/** count is a whole number with thousands separators: "12,480". */
export function count(n: number | null | undefined): string {
  return n === null || n === undefined ? DASH : nf.format(n)
}

/** tokens is compact above 10k: "842", "9,120", "12.4k", "3.1M". */
export function tokens(n: number | null | undefined): string {
  if (n === null || n === undefined) return DASH
  if (n < 10_000) return nf.format(n)
  if (n < 1_000_000) return `${(n / 1000).toFixed(1)}k`
  return `${(n / 1_000_000).toFixed(1)}M`
}

/** duration renders milliseconds: "820ms", "4.2s", "2m 04s", "1h 12m".
 * null or undefined (still going, or not recorded) is a dash. */
export function duration(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || Number.isNaN(ms)) return DASH
  if (ms < 1) return "<1ms"
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 2 : 1)}s`
  const s = Math.round(ms / 1000)
  if (s < 3600)
    return `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, "0")}s`
  return `${Math.floor(s / 3600)}h ${String(Math.floor((s % 3600) / 60)).padStart(2, "0")}m`
}

/** between is the milliseconds from start to end; a run that has not
 * finished is measured to `now`. undefined when start is missing. */
export function between(
  start: string | null | undefined,
  end: string | null | undefined,
  now = serverNow()
): number | undefined {
  if (!start) return undefined
  const a = Date.parse(start)
  const b = end ? Date.parse(end) : now
  return Number.isNaN(a) || Number.isNaN(b) ? undefined : Math.max(0, b - a)
}

/** usd formats a known amount: "$0", "$0.0042", "$1.50", "$1,204". */
export function usd(n: number): string {
  if (n === 0) return "$0"
  // Its first digit, however small: a cost is never "$0.0000".
  if (n < 0.0001) return `$${n.toFixed(Math.ceil(-Math.log10(n)))}`
  if (n < 0.01) return `$${n.toFixed(4)}`
  if (n < 1000) return `$${n.toFixed(2)}`
  return `$${nf.format(Math.round(n))}`
}

/** What a cost is read from: a price, or the known part of one. */
export type CostLike = Pick<CostFields, "cost_usd" | "cost_known"> &
  Partial<
    Pick<CostFields, "cost_reason" | "cost_badge" | "unpriced_models">
  > & {
    /** The run is going, or its end never came. */
    usage_partial?: boolean
    cost_partial?: { usd: number; priced?: number; of?: number }
  }

/** cost renders the server's cost fields. A partly known sum is "at
 * least $x", never the bare part; one of which nothing is known is
 * "unknown", never "$0". */
export function cost(c: CostLike | null | undefined): string {
  if (!c) return DASH
  if (isWhole(c)) return usd(c.cost_usd ?? 0)
  const known = knownCost(c)
  return known > 0 ? `at least ${usd(known)}` : "unknown"
}

/** isWhole: the cost is known, and nothing is still to be added. */
export const isWhole = (c: CostLike): boolean =>
  c.cost_known && c.cost_usd !== null && !c.usage_partial

/** knownCost: the cost, or the part of it that is known. */
export const knownCost = (c: CostLike): number =>
  c.cost_usd ?? c.cost_partial?.usd ?? 0

/** isPart: the tokens counted are not all that were used: of a run that
 * did not report its end, or of a sum that has one in it. */
export const isPart = (c: CostLike | null | undefined): boolean =>
  !!c && (c.usage_partial === true || c.cost_badge === "unknown")

/** tokensOf: tokens, "at least" so many when they are a part. */
export const tokensOf = (n: number, c: CostLike | null | undefined): string =>
  n > 0 && isPart(c) ? `at least ${tokens(n)}` : tokens(n)

/** costReason: why a figure is not the whole cost. */
export const costReason = (c: CostLike): string | undefined => {
  if (!c.usage_partial) return c.cost_reason
  const part = "only the steps that have ended are counted"
  // Of a price that is known, the server's reason is a note.
  return c.cost_known || !c.cost_reason ? part : `${part}; ${c.cost_reason}`
}

/** costNote: why a cost is not the whole sum, or what the server says of
 * a known one ("scripted model"). undefined: nothing to say. */
export function costNote(c: CostLike | null | undefined): string | undefined {
  if (!c) return undefined
  if (isWhole(c)) return c.cost_reason
  const models = c.unpriced_models ?? []
  const why =
    costReason(c) ??
    (models.length > 0 ? `no price for ${models.join(", ")}` : undefined)
  const head = cost(c) === "unknown" ? "Not known" : "Not the whole cost"
  return why ? `${head}: ${why}` : head
}

/** percent renders a 0..1 ratio: "0%", "4.2%", "100%". null is a dash. */
export function percent(r: number | null | undefined): string {
  if (r === null || r === undefined) return DASH
  const p = r * 100
  return `${p === 0 || p >= 10 ? Math.round(p) : p.toFixed(1)}%`
}

/** ago is "now", "42s ago", "5m ago", "3h ago", "4d ago". */
export function ago(isoTime: string, now = serverNow()): string {
  const s = Math.max(0, Math.round((now - Date.parse(isoTime)) / 1000))
  if (s < 5) return "now"
  if (s < 60) return `${s}s ago`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m}m ago`
  const h = Math.floor(m / 60)
  if (h < 48) return `${h}h ago`
  return `${Math.floor(h / 24)}d ago`
}

/** dateTime is an absolute local time for titles and detail rows. */
export function dateTime(isoTime: string): string {
  return new Date(isoTime).toLocaleString("en-GB", {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  })
}

/** bytes renders a size: "512 B", "23.4 kB", "1.2 MB". */
export function bytes(n: number | null | undefined): string {
  if (n === null || n === undefined) return DASH
  if (n < 1000) return `${n} B`
  if (n < 1_000_000) return `${(n / 1000).toFixed(1)} kB`
  if (n < 1_000_000_000) return `${(n / 1_000_000).toFixed(1)} MB`
  return `${(n / 1_000_000_000).toFixed(1)} GB`
}

/** shortId keeps the end of a long id, where ULIDs and hashes differ. */
export function shortId(id: string, keep = 8): string {
  return id.length <= keep + 4 ? id : `…${id.slice(-keep)}`
}

/** offset is a time after a start: "+0ms", "+820ms", "+4.20s". Anything
 * under a millisecond is the start itself. */
export function offset(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || Number.isNaN(ms)) return DASH
  return ms < 1 ? "+0ms" : `+${duration(ms)}`
}

const ESCAPED: Record<string, string> = {
  "\n": "\\n",
  "\r": "\\r",
  "\t": "\\t",
}

/** What draws nothing, or only a gap: controls and their like (lone
 * surrogates, private and unassigned codes), what Unicode says to ignore,
 * every space but the plain one, and a few letters and symbols whose
 * picture is blank. */
const UNSEEN =
  /[\u{16FE4}\p{C}\p{Default_Ignorable_Code_Point}\p{Zl}\p{Zp}\u2800\uFFFC\u{13441}\u{13442}\u{1D159}]|(?! )\p{Zs}/gu

/** visible marks the characters that nobody can see, or that turn the
 * text around them, with their code: "⟨U+202E⟩". What a person decides
 * by must read as what runs. For recorded values (a call's arguments,
 * JSON), not for prose: there it would break an emoji into its parts. */
export const visible = (s: string): string =>
  s.replace(
    UNSEEN,
    (c) =>
      ESCAPED[c] ??
      `⟨U+${c.codePointAt(0)!.toString(16).toUpperCase().padStart(4, "0")}⟩`
  )
