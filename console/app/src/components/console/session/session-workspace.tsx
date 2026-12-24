import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query"
import * as React from "react"

import { useSessionLive } from "@/lib/api/live"
import { conversationKey, q } from "@/lib/api/queries"
import {
  TURNS_PAGE,
  loadBackTo,
  loadEarlier,
  mergeEarlier,
} from "@/lib/api/sessions"
import type { ConversationView } from "@/lib/api/sessions"
import type { Conversation, SessionRef } from "@/lib/api/types"
import type { SessionSearch } from "@/lib/search"

import { SessionFacts } from "./inspector/session-facts"
import { buildItems, grantsOf, sessionTitle } from "./model"
import type { TurnItem } from "./turn"
import { Unread, Workspace } from "./workspace"

/** SessionWorkspace: the workspace of a session. It opens on the newest
 * turns; a live tick reads those again and nothing else. The turns
 * before are read once and put at the top of the same cached list. */
export function SessionWorkspace({
  session,
  search,
}: {
  session: SessionRef
  search: SessionSearch
}) {
  const qc = useQueryClient()
  const stream = useSessionLive(session)
  const conversation = useQuery(q.conversationWindow(session))
  const facts = useQuery(q.session(session)).data
  const view = conversation.data
  // After the turns: in a session of thousands of runs the two reads
  // would slow each other down, and the turns are what is waited for.
  const issues = useInfiniteQuery({
    ...q.sessionIssues(session),
    enabled: !!view,
  })

  const family = useQuery({ ...q.family(session), enabled: !!view })

  const earlier = useMutation({
    mutationFn: (read: () => Promise<Conversation[]>) => read(),
    onSuccess: (pages) =>
      qc.setQueryData<ConversationView>(conversationKey(session), (v) =>
        v ? mergeEarlier(v, pages) : v
      ),
  })
  const { mutate, isPending: reading, isError: stuck } = earlier
  // A link to a turn that is not loaded: everything from it on is read.
  // It is named by its key or by a run of it, as a queued turn's key is.
  const { turn: wanted, run, step, call, agent, record } = search
  const offset = view?.offset ?? 0
  const turnKey =
    view?.turns.find(
      (t) =>
        wanted !== undefined &&
        [t.key, t.first_run_id, t.last_run_id].includes(wanted)
    )?.key ?? wanted
  const missing =
    wanted !== undefined &&
    offset > 0 &&
    !view?.turns.some((t) => t.key === turnKey)
  const sought = React.useRef<string>(undefined)
  React.useEffect(() => {
    if (missing && !reading && !stuck && sought.current !== wanted)
      mutate(async () => {
        const pages = await loadBackTo(session, wanted, offset)
        sought.current = wanted
        return pages
      })
  }, [missing, reading, stuck, mutate, session, wanted, offset])

  const forkedFrom = facts?.forked_from_session
  const items = React.useMemo(
    () => (view ? buildItems(view, { forkedFrom }) : []),
    [view, forkedFrom]
  )
  const grants = React.useMemo(
    () =>
      view
        ? grantsOf(
            [...view.sessionMarks, ...view.turns.flatMap((t) => t.marks)].sort(
              (a, b) => Date.parse(a.at) - Date.parse(b.at)
            )
          )
        : [],
    [view]
  )
  const newest = view?.turns.at(-1)
  const over = newest && newest.finished !== null
  // A queued turn has no run on record: its key is its run's id.
  const firstId =
    newest?.first_run_id ??
    (newest?.status === "queued" ? newest.key : undefined)
  const lastId = newest?.last_run_id ?? undefined
  // The first run says where the app shows it, the last one what of it
  // is missing.
  const first = useQuery({ ...q.run(firstId ?? ""), enabled: !!firstId }).data
  const last = useQuery({
    ...q.run(lastId ?? ""),
    enabled: !!over && !!lastId,
  }).data
  const runs = React.useMemo(
    () =>
      [first, last].flatMap((r, i) => (r && !(i && r === first) ? [r] : [])),
    [first, last]
  )
  const stepsOf = React.useCallback(
    (turn: string) => ({ session, turn }),
    [session]
  )
  const chosen = React.useMemo(
    () => ({ turn: turnKey, run, step, call, agent, record }),
    [turnKey, run, step, call, agent, record]
  )

  if (!view || view.turns.length === 0)
    return (
      <Unread
        what="The session"
        id={session.session_id}
        session={session}
        empty={!!view}
        error={conversation.error}
        onRetry={() => void conversation.refetch()}
      />
    )
  const { pages = [] } = issues.data ?? {}
  return (
    <Workspace
      session={session}
      id={session.session_id}
      title={sessionTitle(
        facts ?? { title: view.title, first_prompt: view.turns[0].input }
      )}
      agent={view.agent}
      items={items}
      all={view.offset === 0 ? view.turns : undefined}
      marksCapped={view.marksCapped}
      earlier={{
        read: () =>
          mutate(() => loadEarlier(session, offset - TURNS_PAGE, offset)),
        pending: reading,
        failed: stuck,
      }}
      stepsOf={stepsOf}
      issues={{
        total: pages.at(-1)?.total,
        list: pages.flatMap((p) => p.issues),
        more: issues.hasNextPage
          ? () => void issues.fetchNextPage()
          : undefined,
        failed: issues.isError && !issues.data,
      }}
      facts={facts}
      runs={runs}
      menuRun={menuRun}
      stream={stream}
      view={search.view}
      chosen={chosen}
      family={family}
      rest={
        facts ? (
          <SessionFacts
            session={facts}
            newest={newest}
            grants={grants}
            whole={view.offset === 0 && !view.marksCapped}
          />
        ) : null
      }
    />
  )
}

/** menuRun: what the menu offers for a turn: its newest run. The turns
 * of some apps are many runs, each of them a step or so. */
function menuRun({ turn, position }: TurnItem) {
  const id = turn.last_run_id
  if (!id) return undefined
  return {
    ids: [...new Set([turn.first_run_id ?? id, id])],
    title:
      turn.run_count > 1
        ? `The last run of turn ${position}`
        : `The run of turn ${position}`,
    hasChildren: true,
  }
}
