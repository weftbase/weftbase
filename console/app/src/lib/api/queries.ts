// TanStack Query options per resource. Screens use these, never the
// client directly, so keys and caching stay in one place. live.ts patches
// and invalidates the same keys from the SSE streams.
//
// Key shapes (live.ts depends on them):
//   ["meta"]  ["pricing"]  ["agents"]  ["agent", name, "versions"]
//   ["runs", "list", query]      infinite, pages of RunsList
//   ["runs", "page", query]      one RunsList (overview, counts)
//   ["runs", "failed", since, limit]  one RunsList (overview)
//   ["run", id]  ["run", id, "spans" | "events" | "transcript" | …]
//   ["sessions", "pages", filter]  infinite, pages of SessionsPage
//   ["session", namespace, id]  ["session", namespace, id, …]: an id is
//     one session in each namespace ("" for the empty one)
//   ["traces", "list", query]    ["trace", id]
//   ["stats", by, since]  ["stats", "total", since]
//   ["options", by]              what a filter's select offers (not live)
//   ["approvals", "list", query]  ["approvals", "one", id]
//   ["agents", "summary", since]  ["agent", name]  ["tools", since]
//   ["diff", a, b]
//   ["approvals", "pages", query]  infinite, pages of ApprovalsPage
//   ["approvals", "app", query]  the calls that wait in the apps
//   ["session", namespace, id, "conversation"]  the windowed conversation
//   ["session", namespace, id, "turn", key]     one turn's runs
//   ["session", namespace, id, "family"]  ["run", id, "family"]
//   ["session", namespace, id, "entries"]  its records, entries.ts; one
//     of them: […, "entry", n]
//   ["session", namespace, id, "issues"]        what went wrong in it
//   ["steps" | "step" | "step-spans" | "step-search", …]  steps.ts: not
//     under a session or a run, a tick reads its newest page only

import { infiniteQueryOptions, queryOptions } from "@tanstack/react-query"
import type { QueryClient } from "@tanstack/react-query"

import { api, isSearch } from "./http"
import { loadSessions, refreshConversation } from "./sessions"
import type { ConversationView, SessionsFilter } from "./sessions"
import { forgetSteps } from "./steps"
import type { RunPart } from "./steps"
import type {
  IssuesPage,
  RunsCursor,
  RunsList,
  RunsQuery,
  SessionRef,
  SessionsCursor,
  StatsBy,
} from "./types"

/** The key of one session; everything read of it is under this. */
export const sessionKey = (s: SessionRef) =>
  ["session", s.namespace ?? "", s.session_id] as const

/** Are the two the same session? */
export const sameSession = (a: Partial<SessionRef>, b: SessionRef) =>
  a.session_id === b.session_id && (a.namespace ?? "") === (b.namespace ?? "")

export const q = {
  meta: () =>
    queryOptions({
      queryKey: ["meta"],
      queryFn: ({ signal }) => api.meta(signal),
      staleTime: 60_000,
      retry: false,
    }),
  pricing: () =>
    queryOptions({
      queryKey: ["pricing"],
      queryFn: () => api.pricing(),
      staleTime: 300_000,
    }),

  /** The Runs list: pages on demand ("Load more"). */
  runs: (query: RunsQuery) =>
    infiniteQueryOptions({
      queryKey: ["runs", "list", query],
      queryFn: ({ pageParam }) => runsWithPublicId(query, pageParam),
      initialPageParam: undefined as RunsCursor | undefined,
      getNextPageParam: (last) => last.next ?? undefined,
    }),
  /** One short page of runs: a "latest" list, a count (limit 1 + total). */
  runsPage: (query: RunsQuery) =>
    queryOptions({
      queryKey: ["runs", "page", query],
      queryFn: () => api.runs(query),
    }),
  /** The runs that failed since `since`, newest first: the same runs
   * the stats count as failed in that window. */
  failedSince: (since: string, limit: number) =>
    queryOptions({
      queryKey: ["runs", "failed", since, limit],
      queryFn: () => api.runs({ status: "failed", since, limit }),
    }),
  /** Runs that went on without a call because nobody decided in time,
   * started since `since`. */
  expiredSince: (since: string, limit: number) =>
    queryOptions({
      queryKey: ["runs", "expired", since, limit],
      queryFn: () => api.runs({ approvals: "expired", since, limit }),
    }),
  run: (id: string) =>
    queryOptions({ queryKey: ["run", id], queryFn: () => api.run(id) }),
  events: (id: string) =>
    queryOptions({
      queryKey: ["run", id, "events"],
      queryFn: () => api.events(id),
    }),
  transcript: (id: string, step?: number) =>
    queryOptions({
      queryKey: ["run", id, "transcript", step ?? "all"],
      queryFn: () => api.transcript(id, step),
    }),
  step: (id: string, n: number) =>
    queryOptions({
      queryKey: ["run", id, "step", n],
      queryFn: () => api.step(id, n),
    }),
  requests: (id: string, step?: number) =>
    queryOptions({
      queryKey: ["run", id, "requests", step ?? "all"],
      queryFn: () => api.requests(id, step),
    }),
  manifest: (hash: string) =>
    queryOptions({
      queryKey: ["manifest", hash],
      queryFn: () => api.manifest(hash),
      staleTime: Infinity,
      retry: false,
    }),
  /** The Sessions list: pages on demand; its search also finds a
   * session by public id or by its own id. */
  sessionsList: (filter: SessionsFilter) =>
    infiniteQueryOptions({
      queryKey: ["sessions", "pages", filter],
      queryFn: ({ pageParam }) => loadSessions(filter, pageParam),
      initialPageParam: undefined as SessionsCursor | undefined,
      getNextPageParam: (last) =>
        last.next_before
          ? {
              before: last.next_before,
              before_id: last.next_before_id ?? undefined,
              before_namespace: last.next_before_namespace,
            }
          : undefined,
    }),
  session: (s: SessionRef) =>
    queryOptions({ queryKey: sessionKey(s), queryFn: () => api.session(s) }),
  family: (s: SessionRef) =>
    queryOptions({
      queryKey: [...sessionKey(s), "family"],
      queryFn: () => api.sessionFamily(s),
    }),
  runFamily: (id: string) =>
    queryOptions({
      queryKey: ["run", id, "family"],
      queryFn: () => api.runFamily(id),
    }),
  /** One turn, with the runs its calls started. */
  turn: (s: SessionRef, key: string) =>
    queryOptions({
      queryKey: [...sessionKey(s), "turn", key],
      queryFn: () => api.turn(s, key),
    }),
  /** What went wrong in a session, oldest first, by pages. */
  sessionIssues: (s: SessionRef) =>
    infiniteQueryOptions({
      queryKey: [...sessionKey(s), "issues"],
      queryFn: ({ pageParam }) =>
        api.sessionIssues(s, { limit: ISSUES_PAGE, offset: pageParam }),
      initialPageParam: 0,
      getNextPageParam: (last) => last.next_offset ?? undefined,
    }),
  /** What went wrong in the runs that are one run to the reader, by its
   * steps as they are numbered through. */
  runIssues: (runs: readonly RunPart[]) =>
    queryOptions({
      queryKey: ["run", runs[0].id, "issues", runs.length],
      queryFn: async (): Promise<IssuesPage> => {
        const pages = await Promise.all(
          runs.map((r) => api.runIssues(r.id, { limit: ISSUES_PAGE }))
        )
        return {
          total: pages.reduce((n, p) => n + p.total, 0),
          next_offset: null,
          issues: pages.flatMap((p, i) =>
            p.issues.map((x) => ({
              ...x,
              step: x.step === null ? null : x.step + runs[i].before,
            }))
          ),
        }
      },
    }),
  traces: (query: { notRun?: boolean; limit?: number } = {}) =>
    queryOptions({
      queryKey: ["traces", "list", query],
      queryFn: () => api.traces(query),
    }),
  trace: (id: string) =>
    queryOptions({ queryKey: ["trace", id], queryFn: () => api.trace(id) }),

  /** since: "1h", "24h", "7d", … back from now. */
  stats: (by: StatsBy, since: string) =>
    queryOptions({
      queryKey: ["stats", by, since],
      queryFn: () => api.stats(by, since),
      staleTime: 15_000,
    }),

  /** Model and tool breakdowns count subagent runs too (all). */
  statsAll: (by: StatsBy, since: string) =>
    queryOptions({
      queryKey: ["stats", by, since, "all"],
      queryFn: () => api.stats(by, since, { all: true }),
      staleTime: 15_000,
    }),
  /** What a filter's select offers: the keys seen over the last 30
   * days (by=model and by=tool count subagent runs too). Not under
   * ["stats"]: the live stream leaves it alone; it changes rarely. */
  options: (by: "agent" | "model" | "tool" | "error_type") =>
    queryOptions({
      queryKey: ["options", by],
      queryFn: () =>
        api.stats(by, "30d", { all: by === "model" || by === "tool" }),
      staleTime: 300_000,
      refetchOnWindowFocus: false,
    }),
  statsTotal: (since: string) =>
    queryOptions({
      queryKey: ["stats", "total", since],
      queryFn: () => api.statsTotal(since),
      staleTime: 15_000,
    }),

  approvals: (
    query: {
      status?: string
      agent?: string
      tool?: string
      run?: string
      limit?: number
    } = {}
  ) =>
    queryOptions({
      queryKey: ["approvals", "list", query],
      queryFn: () => api.approvals(query),
    }),
  approval: (id: string) =>
    queryOptions({
      queryKey: ["approvals", "one", id],
      // One that is no longer looked at is not waited for: the arrows go
      // through a queue faster than it is read.
      queryFn: ({ signal }) => api.approval(id, signal),
    }),
  /** The calls that wait in the apps' own sessions, a list of their own.
   * A tenant's key may not ask for them (403). */
  appWaits: (query: { agent?: string; tool?: string }) =>
    queryOptions({
      queryKey: ["approvals", "app", query],
      queryFn: () =>
        api.approvals({
          ...query,
          status: "pending",
          limit: 1,
          include: "app",
        }),
    }),

  agentsSummary: (since?: string) =>
    queryOptions({
      queryKey: ["agents", "summary", since ?? "24h"],
      queryFn: () => api.agentsSummary(since),
    }),
  agent: (name: string) =>
    queryOptions({
      queryKey: ["agent", name],
      queryFn: () => api.agent(name),
      retry: false,
    }),
  tools: (since?: string) =>
    queryOptions({
      queryKey: ["tools", since ?? "24h"],
      queryFn: () => api.tools(since),
    }),
  agents: () =>
    queryOptions({ queryKey: ["agents"], queryFn: () => api.agents() }),
  agentVersions: (name: string) =>
    queryOptions({
      queryKey: ["agent", name, "versions"],
      queryFn: () => api.agentVersions(name),
    }),
  /** The step-aligned diff of two runs (the Compare page). */
  diff: (a: string, b: string) =>
    queryOptions({
      queryKey: ["diff", a, b],
      queryFn: () => api.diff(a, b),
      retry: false,
    }),
  /** The approvals queue: pages on demand ("Load more"), by offset.
   * Under ["approvals"], so the outbox stream keeps every loaded page
   * current. */
  approvalsList: (
    query: {
      status?: string
      agent?: string
      tool?: string
      run?: string
    } = {}
  ) =>
    infiniteQueryOptions({
      queryKey: ["approvals", "pages", query],
      queryFn: ({ pageParam }) =>
        api.approvals({ ...query, limit: APPROVALS_PAGE, offset: pageParam }),
      initialPageParam: 0,
      getNextPageParam: (last) => last.next_offset ?? undefined,
    }),
  /** A session's conversation as one list: the newest turns, kept
   * current, with the earlier pages the person loaded (see
   * refreshConversation in sessions.ts). Every refetch reads the tail
   * only. */
  conversationWindow: (s: SessionRef) =>
    queryOptions({
      queryKey: conversationKey(s),
      queryFn: ({ client }) =>
        refreshConversation(s, () =>
          client.getQueryData<ConversationView>(conversationKey(s))
        ),
    }),
}

/** One page of the Runs list. On the first page of a search for one
 * word (and nothing else that makes it a search), the word is also
 * looked up as an app's public id, and the runs that carry it come
 * first: the text search does not read public ids. */
async function runsWithPublicId(
  query: RunsQuery,
  cursor: RunsCursor | undefined
): Promise<RunsList> {
  const word = query.q?.trim()
  const { q: _text, ...rest } = query
  if (cursor || !word || /\s/.test(word) || isSearch(rest))
    return api.runs(query, cursor)
  const [page, carrying] = await Promise.all([
    api.runs(query),
    // The lookup is an extra: the search stands without it.
    api.runs({ ...rest, public_id: word, limit: 5 }).catch(() => undefined),
  ])
  const seen = new Set(page.runs.map((r) => r.id))
  const first = (carrying?.runs ?? []).filter((r) => !seen.has(r.id))
  return first.length === 0
    ? page
    : {
        ...page,
        runs: [...first, ...page.runs],
        total: page.total + first.length,
      }
}

const ISSUES_PAGE = 100
/** Rows per page of the approvals queue. */
export const APPROVALS_PAGE = 50
/** The key of q.conversationWindow(s). */
export const conversationKey = (s: SessionRef) =>
  [...sessionKey(s), "conversation"] as const

/** Keys a write to a run makes stale (cancel, steer, resume). */
export const afterRunWrite = (id: string) =>
  [["run", id], ["runs"], ["stats"], ["sessions"], ["session"]] as const

/** forget drops what the Console holds of what was just deleted (the
 * runs of a chain, or a whole session) and refreshes every view that
 * listed or counted it: runs lists, stats, sessions and the session the
 * runs were turns of, the approvals, traces, the inventory, and the
 * command menu's id lookups. */
export function forget(
  qc: QueryClient,
  what:
    | { runs: readonly string[]; session?: SessionRef }
    | { session: SessionRef; runs?: undefined }
) {
  for (const id of what.runs ?? []) qc.removeQueries({ queryKey: ["run", id] })
  forgetSteps(qc, what)
  if (!what.runs) {
    // A whole session: its page and every turn's run.
    qc.removeQueries({ queryKey: sessionKey(what.session) })
    qc.removeQueries({
      predicate: (query) =>
        query.queryKey[0] === "run" &&
        sameSession(
          (query.state.data as Partial<SessionRef> | undefined) ?? {},
          what.session
        ),
    })
  }
  qc.removeQueries({ queryKey: ["jump"] })
  const stale: (readonly unknown[])[] = [
    ["runs"],
    ["stats"],
    ["sessions"],
    ["approvals"],
    ["traces"],
    ["agents"],
    ["agent"],
    ["tools"],
  ]
  if (what.runs && what.session) stale.push(sessionKey(what.session))
  for (const key of stale) void qc.invalidateQueries({ queryKey: key })
}
