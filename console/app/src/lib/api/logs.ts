// The logs of several runs in one time order. GET /v1/runs/{id}/logs
// answers for one run, a page at a time, so the pages are read in
// rounds: a round reads the next page of the runs that are furthest
// behind, a few requests at a time. A "Load more" is one round.

import { infiniteQueryOptions } from "@tanstack/react-query"

import { api } from "./http"
import type { LogRow, LogsPage } from "./types"

export interface LogLine extends LogRow {
  /** The run that wrote the line. */
  run: string
}

/** Where the reading of a run's logs stands: the next index to read and
 * the time of the last line read (null: nothing read yet). A run read to
 * its end has no cursor. */
export type LogCursors = Record<string, { from: number; at: string | null }>

export interface LogsRound {
  lines: LogLine[]
  /** The runs that have more to read after this round. */
  more: LogCursors
  /** Why lines may be missing, as the server says it (the first run's
   * that says anything). */
  note?: Pick<LogsPage, "reason" | "fix">
  /** A run is still going: its newest lines arrive when its spans end. */
  partial?: string
  /** The first run whose logs could not be read. */
  failed?: unknown
}

export const LOGS_PAGE = 500
export const LOGS_RUNS_PER_ROUND = 12
const LOGS_AT_ONCE = 4

/** inBatches runs `fn` over `items`, at most `n` at a time. */
async function inBatches<T, TOut>(
  items: readonly T[],
  n: number,
  fn: (item: T) => Promise<TOut>
): Promise<TOut[]> {
  const out: TOut[] = []
  for (let i = 0; i < items.length; i += n)
    out.push(...(await Promise.all(items.slice(i, i + n).map(fn))))
  return out
}

/** loadLogsRound reads one more page of the runs in `cursors` that are
 * furthest behind (never read first, then the oldest last line). */
export async function loadLogsRound(
  cursors: LogCursors,
  severity?: string,
  limit = LOGS_PAGE
): Promise<LogsRound> {
  const order = Object.entries(cursors).sort(([, a], [, b]) =>
    a.at === b.at
      ? 0
      : a.at === null
        ? -1
        : b.at === null
          ? 1
          : a.at < b.at
            ? -1
            : 1
  )
  const now = order.slice(0, LOGS_RUNS_PER_ROUND)
  const out: LogsRound = {
    lines: [],
    more: Object.fromEntries(order.slice(LOGS_RUNS_PER_ROUND)),
  }
  const pages = await inBatches(now, LOGS_AT_ONCE, ([id, c]) =>
    api.logsFrom(id, { from: c.from || undefined, limit, severity }).then(
      (page) => ({ id, page, error: undefined }),
      (error: unknown) => ({ id, page: undefined, error })
    )
  )
  for (const { id, page, error } of pages) {
    if (!page) {
      out.failed ??= error
      continue
    }
    for (const l of page.logs) out.lines.push({ ...l, run: id })
    if (page.next_from !== undefined && page.logs.length > 0)
      out.more[id] = { from: page.next_from, at: page.logs.at(-1)!.time }
    if (page.reason && !out.note)
      out.note = { reason: page.reason, fix: page.fix }
    if (page.partial)
      out.partial ??= page.partial_reason ?? "The run is still going."
  }
  return out
}

/** The logs of the runs `ids`, read in rounds. NOT under ["run", id]:
 * the runs stream invalidates that at most once a second while a run
 * is going, and each invalidation would start every round again. The
 * page asks for a refetch itself when the run has moved. */
export const treeLogsQuery = (ids: readonly string[], severity?: string) =>
  infiniteQueryOptions({
    queryKey: ["logs", ids.join(" "), severity ?? "all"],
    queryFn: ({ pageParam }) => loadLogsRound(pageParam, severity),
    initialPageParam: Object.fromEntries<LogCursors[string]>(
      ids.map((r) => [r, { from: 0, at: null }])
    ),
    getNextPageParam: (last) =>
      Object.keys(last.more).length > 0 ? last.more : undefined,
  })

/** logFrontier: lines after this time are not shown yet: a run with
 * more to read may still have lines before them. Infinity when every
 * run is read to its end; -Infinity while one has not been read at all. */
export function logFrontier(more: LogCursors | undefined): number {
  let t = Infinity
  for (const c of Object.values(more ?? {}))
    t = Math.min(t, c.at === null ? -Infinity : Date.parse(c.at))
  return t
}
