// The steps of a turn, or of a run that is no turn, a page at a time.
//
// A long turn is a window: one unbroken stretch of steps, opened at its
// end (or around the step a link names) and grown by a page at either
// side. While the turn goes on only its newest page is read again; the
// pages read before stay as they were read.

import { queryOptions, useQuery } from "@tanstack/react-query"
import type { QueryClient } from "@tanstack/react-query"
import * as React from "react"

import { api } from "./http"
import type { StepsQuery } from "./http"
import type {
  Catalog,
  ToolEntry,
  Badge,
  ModelRequest,
  RunRow,
  SessionRef,
  StepDoc,
  StepLine,
  StepLines,
  TurnRow,
} from "./types"

/** Whose steps: a turn's, or those of the runs that are one run to the
 * reader (a run that waited and the runs that went on from it). */
export type StepsOf =
  { session: SessionRef; turn: string } | { runs: readonly RunPart[] }

/** One run of several read as one: `before` is how many steps the runs
 * ahead of it took. */
export interface RunPart {
  id: string
  before: number
}

export const runSteps = (id: string): StepsOf => ({
  runs: [{ id, before: 0 }],
})

export const STEPS_PAGE = 100
/** How many steps before the one a link names are read with it. */
const LEAD = 20

/** Everything read of the steps of one place is under this key. It is
 * not under the session's: a tick that moves the session must not read
 * the steps of every turn on the page again. */
export const stepsKey = (of: StepsOf) =>
  "turn" in of
    ? ([
        "steps",
        "session",
        of.session.namespace ?? "",
        of.session.session_id,
        of.turn,
      ] as const)
    : (["steps", "runs", ...of.runs.map((r) => r.id)] as const)

/** partOf: the run that holds step `n`, and its own number for it. */
export function partOf(
  runs: readonly RunPart[],
  n: number
): { id: string; step: number } {
  const part = runs.findLast((r) => r.before <= n) ?? runs[0]
  return { id: part.id, step: n - part.before }
}

const renumber = (page: StepLines, by: number): StepLine[] =>
  by === 0
    ? page.steps
    : page.steps.map((s) => ({
        ...s,
        step: s.step + by,
        calls: s.calls.map((c) => ({
          ...c,
          waits: c.waits.map((w) => ({
            ...w,
            step: w.step === null ? null : w.step + by,
          })),
        })),
      }))

/** readSteps reads one page of steps, numbered through the runs. */
export async function readSteps(
  of: StepsOf,
  page: StepsQuery
): Promise<StepLines> {
  if ("turn" in of) return api.turnSteps(of.session, of.turn, page)
  const last = of.runs[of.runs.length - 1]
  if (of.runs.length === 1) return api.runSteps(last.id, page)
  const { limit = STEPS_PAGE, tail, from = 0, ...rest } = page
  const total = last.before + (await api.runSteps(last.id, { limit: 1 })).total
  const start = tail ? Math.max(0, total - limit) : from
  const holding = of.runs.filter((r, i) => {
    const end = of.runs.at(i + 1)?.before ?? total
    return end > start && (rest.tool !== undefined || r.before < start + limit)
  })
  const pages = await Promise.all(
    holding.map(async (r) => {
      const p = await api.runSteps(r.id, {
        ...rest,
        from: Math.max(0, start - r.before),
        limit,
      })
      return { ...p, steps: renumber(p, r.before) }
    })
  )
  const found = pages.flatMap((p) => p.steps)
  const steps = found.slice(0, limit)
  const more = rest.tool
    ? found.length > limit || pages.some((p) => p.next_from !== null)
    : start + limit < total
  return {
    total: rest.tool ? pages.reduce((n, p) => n + p.total, 0) : total,
    prev_from: start > 0 ? Math.max(0, start - limit) : null,
    next_from: more ? (steps.at(-1)?.step ?? start) + 1 : null,
    steps,
    // A decided call's span is of both runs: the one that waited and the
    // one that went on.
    spans: [
      ...new Map(
        pages.flatMap((p) => p.spans ?? []).map((s) => [s.span_id, s])
      ).values(),
    ],
    spans_more: pages.some((p) => p.spans_more),
  }
}

/** readStep reads step `n`, assembled; with `attempt`, as the run that
 * tried it so many-th left it (only a turn's steps have those). */
function readStep(of: StepsOf, n: number, attempt?: number): Promise<StepDoc> {
  if ("turn" in of) return api.turnStep(of.session, of.turn, n, attempt)
  const at = partOf(of.runs, n)
  return api.step(at.id, at.step)
}

/** What of a turn (or a run) says that its steps may have changed. */
export function revisionOf(
  t: Pick<TurnRow | RunRow, "status" | "steps" | "last_seen" | "issues"> &
    Partial<Pick<TurnRow, "waits" | "run_count"> & Pick<RunRow, "settling">>
): string {
  return [
    t.status,
    t.steps,
    t.last_seen,
    t.issues,
    t.run_count,
    t.settling,
    ...(t.waits ?? []).map((w) => `${w.state}${w.approvers_counted}`),
  ].join(" ")
}

export interface StepsWindow {
  steps: StepLine[]
  /** All the steps there are. */
  total: number
  /** Where the page before and after the window starts; null: none. */
  prev: number | null
  next: number | null
  /** The turn's revision these steps were read at. */
  revision: string
  /** The step the window was last moved to. */
  sought?: number
}

const windowOf = (
  p: StepLines,
  revision: string,
  sought?: number
): StepsWindow => ({
  steps: p.steps,
  total: p.total,
  prev: p.prev_from,
  next: p.next_from,
  revision,
  sought,
})

/** holds: is step `n` in the window, or beyond the last step there is? */
const holds = (w: StepsWindow, n: number) =>
  w.steps.some((s) => s.step === n) || n >= w.total

interface Wish {
  revision: string
  /** The step that must be in the window. */
  want?: number
}

const stale = (w: StepsWindow, { revision, want }: Wish) =>
  w.revision !== revision ||
  (want !== undefined && w.sought !== want && !holds(w, want))

/** refreshSteps reads what a window lacks: all of it at first, the page
 * around a step that is outside it, or its newest page again. */
export async function refreshSteps(
  of: StepsOf,
  cached: () => StepsWindow | undefined,
  { revision, want }: Wish
): Promise<StepsWindow> {
  const open = async (at: number | undefined) =>
    windowOf(
      await readSteps(of, {
        limit: STEPS_PAGE,
        ...(at === undefined ? { tail: true } : { from: Math.max(0, at) }),
      }),
      revision,
      want
    )
  const was = cached()
  if (!was) {
    const newest = await open(undefined)
    return want === undefined || holds(newest, want)
      ? newest
      : open(want - LEAD)
  }
  if (want !== undefined && !holds(was, want)) return open(want - LEAD)
  if (was.next !== null) {
    // The end is not in the window: only how many steps there are moved.
    const { total } = await readSteps(of, { from: was.next, limit: 1 })
    return { ...(cached() ?? was), total, revision }
  }
  const page = await readSteps(of, { tail: true, limit: STEPS_PAGE })
  // Pages may have been added at the top while this one was read.
  const now = cached() ?? was
  const first = page.steps.at(0)?.step
  const end = now.steps.at(-1)?.step
  const joins =
    first !== undefined &&
    end !== undefined &&
    first <= end + 1 &&
    page.total >= now.total
  if (!joins) return windowOf(page, revision)
  const kept = now.steps.filter((s) => s.step < first)
  return {
    steps: [...kept, ...page.steps],
    total: page.total,
    prev: kept.length > 0 ? now.prev : page.prev_from,
    next: page.next_from,
    revision,
    sought: now.sought,
  }
}

/** growSteps reads the page before or after the window into it. */
export async function growSteps(
  qc: QueryClient,
  of: StepsOf,
  side: "earlier" | "later"
): Promise<void> {
  const key = stepsKey(of)
  const w = qc.getQueryData<StepsWindow>(key)
  const from = side === "earlier" ? w?.prev : w?.next
  if (!w || from === null || from === undefined) return
  const first = w.steps[0].step
  const page = await readSteps(of, {
    from,
    limit: side === "earlier" ? Math.min(STEPS_PAGE, first - from) : STEPS_PAGE,
  })
  qc.setQueryData<StepsWindow>(key, (now) => {
    if (!now) return now
    const have = new Set(now.steps.map((s) => s.step))
    const fresh = page.steps.filter((s) => !have.has(s.step))
    return side === "earlier"
      ? { ...now, steps: [...fresh, ...now.steps], prev: page.prev_from }
      : {
          ...now,
          steps: [...now.steps, ...fresh],
          total: page.total,
          next: page.next_from,
        }
  })
}

/** useSteps: the window of a place's steps, kept at `revision` and
 * holding step `want`. Every reader of one place shares it. */
export function useSteps(of: StepsOf, wish: Wish & { enabled?: boolean }) {
  const { enabled = true } = wish
  const key: readonly string[] = stepsKey(of)
  const query = useQuery({
    queryKey: stepsKey(of),
    queryFn: ({ client }) =>
      refreshSteps(of, () => client.getQueryData(stepsKey(of)), wish),
    enabled,
    // Its revision says when it is old, not its age.
    staleTime: Infinity,
    // A run that went on is one more run: the steps before it stay.
    placeholderData: (prev, was) =>
      was?.queryKey.every((k, i) => k === key[i]) ? prev : undefined,
  })
  const { data, isFetching, refetch } = query
  const old = enabled && !!data && !isFetching && stale(data, wish)
  React.useEffect(() => {
    if (old) void refetch({ cancelRefetch: false })
  }, [old, refetch])
  return query
}

/** A step, assembled. `revision` is that of its line: the document is
 * read again when the line has moved. */
export const stepQuery = (of: StepsOf, n: number, revision = "") =>
  queryOptions({
    queryKey: ["step", ...stepsKey(of).slice(1), n, revision],
    queryFn: () => readStep(of, n),
    placeholderData: (prev) =>
      // Another revision of the same step stays on screen meanwhile.
      prev?.turn?.step === n || prev?.step === n ? prev : undefined,
  })

/** A step as an earlier run left it: that run is over. */
export const triedStepQuery = (of: StepsOf, n: number, attempt: number) =>
  queryOptions({
    queryKey: ["step", ...stepsKey(of).slice(1), n, "attempt", attempt],
    queryFn: () => readStep(of, n, attempt),
  })

/** A page of steps with their spans, for the timeline: the hundred that
 * holds step `at`, or the newest. */
export const spansPageQuery = (
  of: StepsOf,
  at: number | undefined,
  revision: string
) =>
  queryOptions({
    queryKey: ["step-spans", ...stepsKey(of).slice(1), at ?? "end", revision],
    queryFn: () =>
      readSteps(of, {
        ...(at === undefined ? { tail: true } : { from: at }),
        limit: STEPS_PAGE,
        spans: true,
      }),
    placeholderData: (prev, was) =>
      was?.queryKey.at(-2) === (at ?? "end") &&
      was.queryKey.slice(0, -2).join() ===
        ["step-spans", ...stepsKey(of).slice(1)].join()
        ? prev
        : undefined,
  })

/** One step with its spans, as stored. */
export const stepSpansQuery = (of: StepsOf, n: number) =>
  queryOptions({
    queryKey: ["step-spans", ...stepsKey(of).slice(1), n, "one"],
    queryFn: () => readSteps(of, { from: n, limit: 1, spans: true }),
  })

/** The steps that called a tool whose name holds `tool`. */
export const findStepsQuery = (of: StepsOf, tool: string) =>
  queryOptions({
    queryKey: ["step-search", ...stepsKey(of).slice(1), tool],
    queryFn: () => readSteps(of, { tool, limit: 50 }),
  })

/** forgetSteps drops what was read of the steps of a deleted session or
 * of deleted runs. */
export function forgetSteps(
  qc: QueryClient,
  what: { session?: SessionRef; runs?: readonly string[] }
) {
  const { session, runs = [] } = what
  qc.removeQueries({
    predicate: ({ queryKey: [head, kind, ...rest] }) =>
      typeof head === "string" &&
      /^step(s|-spans|-search)?$/.test(head) &&
      (kind === "session"
        ? !!session &&
          rest[0] === (session.namespace ?? "") &&
          rest[1] === session.session_id
        : runs.some((id) => rest.includes(id))),
  })
}

// ── Readers of a step document ──────────────────────────────────────

/** stepRequest: the step's request record, or undefined when the server
 * sent a badge in its place (no record: derived, a hole, a gap). */
export function stepRequest(
  s: Pick<StepDoc, "request"> | undefined
): ModelRequest | undefined {
  const r = s?.request
  return r && "body" in r && typeof r.body === "object" && r.body !== null
    ? r
    : undefined
}

/** stepRequestBadge: why the step has no request record, when it has
 * none and the server said why. */
export function stepRequestBadge(
  s: Pick<StepDoc, "request"> | undefined
): Badge | undefined {
  const r = s?.request
  if (!r || stepRequest(s)) return undefined
  return (r as Badge).badge || (r as Badge).reason ? (r as Badge) : undefined
}

/** promptOf: the system prompt the model was given at a step. */
export const promptOf = (d: StepDoc | undefined): string | undefined => {
  const p = stepRequest(d)?.prompt
  return p && "text" in p ? p.text : undefined
}

const isCatalog = (v: unknown): v is Catalog =>
  !!v && typeof v === "object" && Array.isArray((v as Catalog).tools)

/** toolsOf: the tools the model was given at a step. */
export function toolsOf(doc: StepDoc | undefined): ToolEntry[] | undefined {
  const t = stepRequest(doc)?.tools
  return isCatalog(t) ? t.tools : undefined
}
