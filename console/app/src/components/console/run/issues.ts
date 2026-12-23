import type { TraceStats } from "@/components/console/trace-waterfall"
import type { ChainView } from "@/lib/api/chain"
import { count } from "@/lib/format"

// What the run's rows count that the trace's failed and denied calls do
// not say already. The rows' tool_errors and denied are those same
// calls, so they are not read here.
const COUNTERS = [
  ["attempts_retried", "retried attempt", "retried attempts"],
  ["fallbacks", "fallback", "fallbacks"],
  ["truncated", "truncated output", "truncated outputs"],
  ["repaired", "repaired call", "repaired calls"],
] as const

const phrase = (n: number, one: string, many: string) =>
  n > 0 ? [`${count(n)} ${n === 1 ? one : many}`] : []

export interface Issues {
  count: number
  /** Each kind counted, in words. */
  lines: string[]
  /** The app's log lines at warning and above, beside the count and not
   * in it: a call that fails usually logs that it did, and the server's
   * figure does not say which lines are about which call. */
  logs?: string
  tone: "default" | "warning" | "danger"
}

/** issuesOf: what went wrong in a run, each call once. While the trace
 * plays, only the calls up to the playhead: the rows' counters have no
 * time. */
export function issuesOf(
  chain: ChainView,
  s: TraceStats,
  playing: boolean
): Issues {
  const sum = (key: (typeof COUNTERS)[number][0] | "log_error" | "log_warn") =>
    playing ? 0 : chain.runs.reduce((n, r) => n + (r[key] ?? 0), 0)
  // A failed call is why a run failed; without one the run itself counts.
  const runFailed = !playing && chain.status === "failed" && s.failed === 0
  const counted = COUNTERS.map(([key, one, many]) => ({
    n: sum(key),
    one,
    many,
  }))
  const n =
    s.failed +
    s.denied +
    (runFailed ? 1 : 0) +
    counted.reduce((all, c) => all + c.n, 0)
  const logs = [
    ...phrase(sum("log_error"), "log error", "log errors"),
    ...phrase(sum("log_warn"), "log warning", "log warnings"),
  ]
  return {
    count: n,
    lines: [
      ...phrase(s.failed, "failed call", "failed calls"),
      ...phrase(s.denied, "denied call", "denied calls"),
      ...(runFailed
        ? [`the run failed (${chain.last.error_type ?? "error"})`]
        : []),
      ...counted.flatMap((c) => phrase(c.n, c.one, c.many)),
    ],
    logs: logs.length > 0 ? logs.join(" · ") : undefined,
    tone: s.failed > 0 || runFailed ? "danger" : n > 0 ? "warning" : "default",
  }
}
