import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, createFileRoute } from "@tanstack/react-router"
import { GitForkIcon } from "lucide-react"
import * as React from "react"

import { CopyId } from "@/components/console/copy-id"
import {
  EmptyState,
  ErrorState,
  LoadingRows,
} from "@/components/console/empty-state"
import { Page, PageHeader } from "@/components/console/page-header"
import { useNow } from "@/components/console/relative-time"
import { MarkerLine } from "@/components/console/session/marker"
import {
  buildItems,
  positionOfTurn,
  sessionTitle,
} from "@/components/console/session/model"
import { SessionRail } from "@/components/console/session/rail"
import { SessionMenu } from "@/components/console/session/session-menu"
import { TurnBlock, turnAnchor } from "@/components/console/session/turn"
import { LivePill, StatusBadge } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import { useMe } from "@/lib/actor"
import { useSessionLive } from "@/lib/api/live"
import { conversationKey, q } from "@/lib/api/queries"
import { TURNS_PAGE, loadEarlier, mergeEarlier } from "@/lib/api/sessions"
import type { ConversationView } from "@/lib/api/sessions"
import type { SessionRef } from "@/lib/api/types"
import { count } from "@/lib/format"
import { sessionLink, useSetSearch, validateSession } from "@/lib/search"
import type { SessionSearch } from "@/lib/search"

// A session: ONE conversation, read top to bottom. Per turn the user's
// message, one collapsed line of what the agent did (it opens that
// turn's waterfall in place) and the agent's reply; what happened on
// the way (a wait on a person, a compaction, a fork) is a one-line
// marker where it happened. The session's facts are in a slim rail.
// Turns are numbered by position (1, 2, 3…). `?turn=` is the turn whose
// waterfall is open, by its key; `?namespace=` is part of which session
// the page shows.
export const Route = createFileRoute("/sessions/$sessionId")({
  validateSearch: validateSession,
  head: () => ({ meta: [{ title: "Session · weftbase" }] }),
  component: SessionPage,
})

function SessionPage() {
  const { sessionId } = Route.useParams()
  const { namespace } = Route.useSearch()
  // Another session is another page: nothing of the last one is kept.
  return (
    <Session
      key={JSON.stringify([namespace, sessionId])}
      sessionId={sessionId}
      namespace={namespace}
    />
  )
}

function Session({
  sessionId,
  namespace,
}: {
  sessionId: string
  namespace: string | undefined
}) {
  const session = React.useMemo<SessionRef>(
    () => ({ session_id: sessionId, namespace }),
    [sessionId, namespace]
  )
  const search = Route.useSearch()
  const set = useSetSearch<SessionSearch>(Route.fullPath)
  const qc = useQueryClient()
  const stream = useSessionLive(session)
  const now = useNow()
  const me = useMe()

  // One list with a live window at its end: the page opens on the newest
  // turns, and a live tick reads those again and nothing else. "Earlier
  // turns" are read once and put at the top of the same cached list;
  // they are finished turns, so no tick reads them again.
  const conversation = useQuery(q.conversationWindow(session))
  // The session's own row: its totals, its cost and where it came from.
  const facts = useQuery(q.session(session))
  const view = conversation.data
  const earlier = useMutation({
    mutationFn: ({ from, to }: { from: number; to: number }) =>
      loadEarlier(session, from, to),
    onSuccess: (pages) =>
      qc.setQueryData<ConversationView>(conversationKey(session), (v) =>
        v ? mergeEarlier(v, pages) : v
      ),
  })
  const readBackTo = (from: number) => {
    if (!view || earlier.isPending || from >= view.offset) return
    earlier.mutate({ from: Math.max(0, from), to: view.offset })
  }

  const s = facts.data
  const forkedFrom = s?.forked_from_session
  const items = React.useMemo(
    () =>
      view
        ? buildItems(view, Math.max(now, Date.now()), { me, forkedFrom })
        : [],
    [view, now, me, forkedFrom]
  )

  // A link to a turn that is not loaded: read back to it, page by page.
  const wanted = search.turn
  const has =
    wanted === undefined ||
    items.some((i) => i.type === "turn" && i.turn.key === wanted)
  const reading = earlier.isPending
  const stuck = earlier.isError
  const offset = view?.offset
  const readBack = React.useEffectEvent(readBackTo)
  React.useEffect(() => {
    if (has || offset === undefined || offset === 0 || reading || stuck) return
    readBack(offset - TURNS_PAGE)
  }, [has, offset, reading, stuck, wanted])

  // Open at the newest turn (or the linked one), and stay at the end
  // while new turns arrive, unless the reader scrolled up.
  const scroller = React.useRef<HTMLDivElement>(null)
  const atEnd = React.useRef(true)
  const placed = React.useRef(false)
  const turnCount = view?.turns.length ?? 0
  const lastStatus = view?.turns.at(-1)?.status
  React.useLayoutEffect(() => {
    const el = scroller.current
    if (!el || !view) return
    if (!placed.current) {
      if (wanted !== undefined) {
        const target = document.getElementById(turnAnchor(wanted))
        if (!target && !has) return // still reading back to it
        if (!target) return
        target.scrollIntoView({ block: "start" })
        atEnd.current = false
      } else el.scrollTop = el.scrollHeight
      placed.current = true
      return
    }
    if (atEnd.current) el.scrollTop = el.scrollHeight
    // Only when a turn arrives or the newest one changes state.
  }, [view === undefined, turnCount, lastStatus])

  const title = sessionTitle(
    s ??
      (view
        ? { title: view.title, first_prompt: view.turns[0]?.input }
        : undefined)
  )
  const total = view?.totalTurns
  const error = conversation.error

  return (
    <Page
      flush
      className="flex overflow-hidden"
      header={
        <PageHeader
          title={
            <span className="flex min-w-0 items-center gap-1.5">
              <Link
                to="/sessions"
                className="font-normal text-muted-foreground hover:text-foreground"
              >
                Sessions
              </Link>
              <span className="font-normal text-subtle-foreground">›</span>
              <span className="min-w-0 truncate">{title}</span>
            </span>
          }
          status={view && <StatusBadge state={view.status} />}
          id={<CopyId id={sessionId} label="session id" />}
          meta={
            // The pill appears once the stream is open: a quiet session's
            // stream answers with its first frame, which can take a while.
            stream !== "connecting" && <LivePill state={stream} />
          }
          actions={view && <SessionMenu session={session} turns={total} />}
        />
      }
    >
      {error && !view ? (
        <div className="flex-1">
          <ErrorState
            error={error}
            what="The session"
            onRetry={() => void conversation.refetch()}
          />
        </div>
      ) : !view ? (
        <div className="flex-1">
          <LoadingRows rows={8} />
        </div>
      ) : (
        <>
          <div
            ref={scroller}
            onScroll={(e) => {
              const el = e.currentTarget
              atEnd.current =
                el.scrollHeight - el.scrollTop - el.clientHeight < 48
            }}
            onKeyDown={(e) => {
              // ↑/↓ or j/k move between the turns' summary lines.
              if (e.metaKey || e.ctrlKey || e.altKey) return
              const down = e.key === "ArrowDown" || e.key === "j"
              const up = e.key === "ArrowUp" || e.key === "k"
              const at = (e.target as HTMLElement).closest("[data-turn-line]")
              if ((!down && !up) || !at) return
              const all = Array.from(
                e.currentTarget.querySelectorAll<HTMLElement>(
                  "[data-turn-line]"
                )
              )
              const next = all[all.indexOf(at as HTMLElement) + (down ? 1 : -1)]
              if (!next) return
              e.preventDefault()
              next.focus()
            }}
            className="min-w-0 flex-1 overflow-auto"
          >
            {/* Too narrow for the rail beside the conversation: its facts
                are a block that opens above it. */}
            {s && (
              <details className="hidden border-b text-xs max-[900px]:block">
                <summary className="flex h-8 cursor-pointer items-center px-4 font-medium text-muted-foreground select-none hover:text-foreground">
                  Session facts
                </summary>
                <SessionRail
                  session={s}
                  newest={view.turns.at(-1)}
                  className="border-t"
                />
              </details>
            )}
            <div className="mx-auto flex w-full max-w-[840px] flex-col gap-4 px-4 pt-4 pb-10">
              {view.marksCapped && (
                <p className="text-xs text-muted-foreground">
                  This session has more marks than one answer reads: the markers
                  shown are its first ones only.
                </p>
              )}
              {items.length === 0 && (
                <EmptyState title="No turns yet">
                  The conversation appears here with the session&apos;s first
                  run.
                </EmptyState>
              )}
              {items.map((item) => {
                switch (item.type) {
                  case "older":
                    return (
                      <div
                        key={item.key}
                        className="flex items-center justify-center gap-2 text-xs text-muted-foreground"
                      >
                        <Button
                          size="sm"
                          variant="secondary"
                          disabled={earlier.isPending}
                          onClick={() => readBackTo(view.offset - TURNS_PAGE)}
                        >
                          {earlier.isPending
                            ? "Loading…"
                            : `Show ${count(Math.min(TURNS_PAGE, item.count))} earlier ${Math.min(TURNS_PAGE, item.count) === 1 ? "turn" : "turns"}`}
                        </Button>
                        <span>
                          {earlier.isError
                            ? "The earlier turns could not be read."
                            : `${count(item.count)} of ${count(view.totalTurns)} not shown`}
                        </span>
                      </div>
                    )
                  case "origin":
                    return (
                      <ForkedFrom
                        key={item.key}
                        session={{ session_id: item.session, namespace }}
                        turn={item.turn}
                      />
                    )
                  case "gap":
                    return (
                      <p
                        key={item.key}
                        className="pl-9 text-xs text-subtle-foreground"
                      >
                        {item.text}
                      </p>
                    )
                  case "mark":
                    return (
                      <div key={item.key} className="pl-9">
                        <MarkerLine
                          marker={item.marker}
                          namespace={namespace}
                        />
                      </div>
                    )
                  case "turn": {
                    const { key } = item.turn
                    return (
                      <TurnBlock
                        key={item.key}
                        item={item}
                        session={session}
                        stream={stream}
                        agent={view.agent}
                        open={wanted === key}
                        onToggle={() =>
                          set({ turn: wanted === key ? undefined : key })
                        }
                      />
                    )
                  }
                }
              })}
            </div>
          </div>
          {s && (
            <SessionRail
              session={s}
              newest={view.turns.at(-1)}
              className="w-[272px] flex-none overflow-auto border-l max-[900px]:hidden"
            />
          )}
        </>
      )}
    </Page>
  )
}

/** ForkedFrom: where a forked session came from, said once above its
 * first turn. The origin is asked which of its turns the fork was made
 * after; the line stands without it until (or unless) it is known. */
function ForkedFrom({ session, turn }: { session: SessionRef; turn?: number }) {
  const origin = useQuery({
    ...q.conversationWindow(session),
    enabled: turn !== undefined,
    retry: false,
  })
  const at =
    turn !== undefined && origin.data
      ? positionOfTurn(origin.data, turn)
      : undefined
  return (
    <p className="flex min-w-0 items-center gap-1.5 pl-9 text-xs text-muted-foreground">
      <GitForkIcon aria-hidden className="size-3.5 flex-none" />
      <span className="flex-none">Forked from</span>
      <Link
        {...sessionLink(session, at?.key)}
        className="min-w-0 truncate font-mono text-foreground underline-offset-2 hover:underline"
      >
        {session.session_id}
      </Link>
      {at && <span className="flex-none">at its turn {at.position}</span>}
    </p>
  )
}
