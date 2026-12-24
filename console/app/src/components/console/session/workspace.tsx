import { useLocation, useNavigate } from "@tanstack/react-router"
import { InfoIcon, PanelLeftIcon } from "lucide-react"
import * as React from "react"

import { CopyId } from "@/components/console/copy-id"
import {
  EmptyState,
  ErrorState,
  LoadingRows,
} from "@/components/console/empty-state"
import { LinkTabs, Page, PageHeader } from "@/components/console/page-header"
import { SplitPane } from "@/components/console/split-pane"
import { useWidth } from "@/components/console/use-width"
import { Button } from "@/components/ui/button"
import { SESSION_LABEL, STATUS_LABEL } from "@/lib/api/status"
import { useSteps } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { StreamState } from "@/lib/api/stream"
import type {
  ConversationTurn,
  Family,
  FamilyNode,
  RunDetail,
  SessionDetail,
  SessionRef,
} from "@/lib/api/types"
import { usePref } from "@/lib/prefs"
import { sessionLink } from "@/lib/search"
import type { RunSearch, Selection } from "@/lib/search"

import { RunActions } from "./actions"
import { Agents } from "./agents"
import { Conversation } from "./conversation"
import { Drawer } from "./drawer"
import { belowOf, messageOf, nodeAt, pathTo, placeOf } from "./family"
import type { Place } from "./family"
import { FIND_STEP } from "./find-step"
import { WorkspaceHeader } from "./header"
import { Inspector } from "./inspector"
import type { Issues } from "./issue-list"
import { WorkspaceMenu } from "./menu"
import type { MenuRun } from "./menu"
import { isOpen } from "./model"
import type { Item } from "./model"
import { Outline } from "./outline"
import { Path } from "./path"
import { Records } from "./records"
import { TurnTimeline } from "./timeline"
import type { TurnItem } from "./turn"
import { nextOf, problemsOf, waitPlaces } from "./walk"
import type { Stop } from "./walk"
import { headline, stoppedAt } from "./words"
import {
  WorkspaceProvider,
  findPlace,
  placeId,
  useWorkspace,
} from "./workspace-context"
import type { Arrival } from "./workspace-context"

/** The widths under which a side is a drawer: the page's own width, the
 * navigation beside it does not count. */
const OUTLINE_FROM = 1000
const INSPECTOR_FROM = 720

export interface WorkspaceProps {
  session?: SessionRef
  /** The id in the address. */
  id: string
  title: string
  agent: string
  /** The conversation, top to bottom; it has a turn. */
  items: readonly Item[]
  /** Every turn, when all are loaded. */
  all?: readonly ConversationTurn[]
  marksCapped?: boolean
  earlier: { read: () => void; pending: boolean; failed: boolean }
  stepsOf: (turnKey: string) => StepsOf
  issues: Issues
  /** The session's own row, once it is read. */
  facts?: SessionDetail
  /** The runs of the newest turn that are read, oldest first. */
  runs: readonly RunDetail[]
  /** What the menu offers for the run of the turn on screen. */
  menuRun: (item: TurnItem) => MenuRun | undefined
  stream: StreamState
  view: RunSearch["view"]
  chosen: Selection
  /** What the inspector shows while nothing is chosen. */
  rest: React.ReactNode
  /** The agents that worked together, this one among them. */
  family: { data?: Family; isError: boolean }
}

declare module "@tanstack/react-router" {
  interface HistoryState {
    /** Set by a link that takes the focus along. */
    arrive?: Arrival
  }
}

/** Workspace: one session, or one run of no session, on one page: its
 * state and what to do about it, the outline, the conversation or the
 * timeline, and everything recorded of what is chosen. */
export function Workspace(props: WorkspaceProps) {
  const { session, stepsOf, chosen } = props
  const navigate = useNavigate()
  const choose = React.useCallback(
    (at: Selection | undefined) =>
      void navigate({
        to: ".",
        search: ((was: object) => ({
          ...was,
          turn: at?.turn,
          run: at?.run,
          step: at?.step,
          call: at?.call,
          agent: at?.agent,
          record: at?.record,
        })) as never,
        // The conversation goes to what is chosen itself.
        resetScroll: false,
      }),
    [navigate]
  )
  const visit = React.useCallback(
    (place: Place, focus: Arrival) =>
      void navigate({
        ...("session" in place
          ? sessionLink(place.session, place.at)
          : {
              to: "/runs/$runId" as const,
              params: { runId: place.run },
              search: place.at,
            }),
        state: { arrive: focus },
        resetScroll: false,
      }),
    [navigate]
  )
  const context = React.useMemo(
    () => ({ session, stepsOf, chosen, choose, visit }),
    [session, stepsOf, chosen, choose, visit]
  )
  return (
    <WorkspaceProvider value={context}>
      <Body {...props} />
    </WorkspaceProvider>
  )
}

function Body({
  session,
  id,
  title,
  agent,
  items,
  all,
  marksCapped = false,
  earlier,
  stepsOf,
  issues,
  facts,
  runs,
  menuRun,
  stream,
  view,
  rest,
  family,
}: WorkspaceProps) {
  const { chosen, choose, visit } = useWorkspace()
  const turnItems = React.useMemo(
    () => items.filter((i): i is TurnItem => i.type === "turn"),
    [items]
  )
  const newest = turnItems[turnItems.length - 1]
  const item = turnItems.find((i) => i.turn.key === chosen.turn) ?? newest
  const { turn } = newest

  // The newest steps of the newest turn: what the head speaks of.
  const newestOf = React.useMemo(() => stepsOf(turn.key), [stepsOf, turn.key])
  const steps = useSteps(newestOf, {
    revision: newest.revision,
    want:
      chosen.turn === (session ? turn.key : undefined) && !chosen.run
        ? chosen.step
        : undefined,
    enabled: turn.run_count > 0,
  }).data
  const lastStep = steps
    ? steps.total > 0
      ? steps.total - 1
      : undefined
    : turn.steps > 0
      ? turn.steps - 1
      : undefined
  const ofTurn = issues.list.filter((i) => !session || i.turn_key === turn.key)
  const { nodes = NOBODY } = family.data ?? {}
  const runIds = runs.map((r) => r.id).join()
  const { mine, here, path, below } = React.useMemo(() => {
    const page = session ? { session } : { runs: runIds.split(",") }
    const at = nodeAt(nodes, page, {})
    const node = nodeAt(nodes, page, { agent: chosen.agent, run: chosen.run })
    return {
      mine: at,
      here: node,
      path: node ? pathTo(nodes, node) : [],
      below: at ? belowOf(nodes, at).failed : [],
    }
  }, [nodes, session, runIds, chosen.agent, chosen.run])
  const agents = React.useMemo(
    () => mine && belowOf(nodes, mine, session ? turn.key : undefined),
    [nodes, mine, session, turn.key]
  )
  const message = here && messageOf(nodes, here)
  const toMessage = message && (() => visit(message, "place"))
  const head = headline({
    agents,
    turn,
    position: session ? newest.position : undefined,
    issues: ofTurn,
    lastStep,
    steps: steps?.steps ?? [],
  })

  // ── The sides ───────────────────────────────────────────────────────
  const root = React.useRef<HTMLDivElement>(null)
  const width = useWidth(root)
  const beside = {
    outline: width === undefined || width >= OUTLINE_FROM,
    inspector: width === undefined || width >= INSPECTOR_FROM,
  }
  const [outlinePref, setOutlinePref] = usePref("wb.outline", "open")
  const [drawer, setDrawer] = React.useState<"outline" | "inspector">()
  const chosenId = placeId(chosen)
  const nothing = chosenId === placeId({})
  // What is chosen opens where it is read: the inspector, over the page
  // when there is no room beside it.
  const shown = React.useRef(chosenId)
  const over = !beside.inspector
  React.useEffect(() => {
    if (shown.current === chosenId && !nothing) return
    shown.current = chosenId
    if (over) setDrawer(nothing ? undefined : "inspector")
  }, [chosenId, nothing, over])

  // ── The way around by keys ──────────────────────────────────────────
  const inspector = React.useRef<HTMLDivElement>(null)
  /** The last thing that was chosen. */
  const recent = React.useRef(chosen)
  if (!nothing) recent.current = chosen
  /** Give the focus to where that is on the page. */
  const focusRecent = () => {
    const hit = root.current && findPlace(root.current, recent.current)
    const to = hit?.matches("button")
      ? hit
      : hit?.querySelector<HTMLElement>("button")
    to?.focus()
  }
  /** Close what is chosen; the focus goes back to where it was chosen. */
  const close = React.useEffectEvent(() => {
    const inside = inspector.current?.contains(document.activeElement)
    choose(undefined)
    if (inside) focusRecent()
  })
  const problems = problemsOf(
    turnItems,
    issues.list,
    !!session,
    stoppedAt(steps?.steps ?? [], lastStep),
    below,
    "runs" in newestOf ? newestOf.runs : undefined
  )
  const waits = waitPlaces(turnItems, !!session)
  const go = (list: readonly Stop[]) =>
    list.length > 0 ? () => choose(nextOf(list, chosen, turnItems)) : undefined
  const onNextProblem = go(problems)
  const onNextWait = go(waits)
  const onKey = React.useEffectEvent((e: KeyboardEvent) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return
    // A key that is held is one press.
    if (e.repeat) return
    const el = e.target as HTMLElement
    if (el.closest("input, textarea, select, [contenteditable]")) return
    // A dialog or a menu that is open has the keys, but for the drawers.
    if (el.closest("[role=menu]")) return
    const dialog = el.closest("[role=dialog]")
    if (dialog && !drawer) return
    if (e.key === "Escape" && !nothing && !dialog) close()
    else if (e.key === "n") onNextProblem?.()
    else if (e.key === "w") onNextWait?.()
    else if (e.key === "u") toMessage?.()
    else if (e.key === "/") {
      if (!beside.outline) setDrawer("outline")
      else setOutlinePref("open")
      // The box may only come with the outline.
      requestAnimationFrame(() => document.getElementById(FIND_STEP)?.focus())
    } else return
    e.preventDefault()
  })
  React.useEffect(() => {
    const on = (e: KeyboardEvent) => onKey(e)
    window.addEventListener("keydown", on)
    return () => window.removeEventListener("keydown", on)
  }, [])

  // ── Coming from another place ───────────────────────────────────────
  const { arrive, __TSR_key: visitKey } = useLocation({
    select: (l) => l.state,
  })
  const arrivedAt = React.useEffectEvent((): HTMLElement | undefined => {
    if (arrive === "detail") return inspector.current ?? undefined
    const hit = root.current && findPlace(root.current, chosen)
    return hit?.dataset.place === chosenId
      ? (hit.querySelector<HTMLElement>("button") ?? undefined)
      : undefined
  })
  const makeRoom = React.useEffectEvent(() => {
    shown.current = chosenId
    if (over) setDrawer(arrive === "detail" ? "inspector" : undefined)
  })
  React.useEffect(() => {
    if (!arrive) return
    makeRoom()
    return focusOnce(() => arrivedAt())
  }, [arrive, visitKey])

  const outline = (
    <Outline
      items={turnItems}
      issues={issues}
      problems={problems}
      below={family.data ? "read" : family.isError ? "failed" : "reading"}
      onNextProblem={onNextProblem}
      onNextWait={onNextWait}
    />
  )
  const inspected = <Inspector item={item} rest={rest} nodes={nodes} />
  const outlineOpen = beside.outline && outlinePref === "open"
  const last = turn.last_run_id ?? runs.at(-1)?.id

  return (
    <div className="flex h-full min-h-0 flex-col">
      <p role="status" className="sr-only">
        {(session ? SESSION_LABEL : STATUS_LABEL)[turn.status]}
      </p>
      <WorkspaceHeader
        title={title}
        id={id}
        agent={agent}
        turn={turn}
        turns={all}
        head={head}
        facts={facts}
        runs={runs}
        stream={stream}
        going={isOpen(turn) || nodes.some(isOpen)}
        onGo={
          head.agent
            ? () => visit(placeOf(nodes, head.agent!), "detail")
            : head.go &&
              (() => {
                choose(head.go)
                // To the answer: it is in the inspector.
                requestAnimationFrame(() => inspector.current?.focus())
              })
        }
        actions={
          <>
            {/* Weftbase stops only the runs it started. */}
            {last && turn.agent_version && (
              <RunActions runId={last} status={turn.status} />
            )}
            <WorkspaceMenu
              session={session}
              turns={facts?.turns}
              run={menuRun(item)}
            />
          </>
        }
      />
      <div ref={root} className="flex min-h-0 flex-1 border-t">
        {outlineOpen && (
          <div className="w-[264px] flex-none border-r">{outline}</div>
        )}
        <SplitPane
          id="workspace"
          className="flex-1"
          defaultWidth={400}
          minMain={360}
          detail={
            beside.inspector && (
              <div
                ref={inspector}
                tabIndex={-1}
                className="h-full outline-none focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
              >
                {inspected}
              </div>
            )
          }
        >
          <div className="flex h-full min-h-0 flex-col">
            {toMessage && (
              <Path nodes={nodes} path={path} onMessage={toMessage} />
            )}
            <div className="flex flex-none items-center gap-1 border-b pl-2">
              <Button
                size="icon-sm"
                variant="ghost"
                aria-label="Outline"
                aria-expanded={beside.outline ? outlineOpen : undefined}
                onClick={() =>
                  beside.outline
                    ? setOutlinePref(outlineOpen ? "closed" : "open")
                    : setDrawer("outline")
                }
              >
                <PanelLeftIcon />
              </Button>
              <LinkTabs
                className="min-w-0 flex-initial px-2 max-md:gap-x-2 max-md:px-1"
                tabs={[
                  {
                    label: "Conversation",
                    active: view === undefined,
                    link: viewLink(undefined),
                  },
                  {
                    label: "Timeline",
                    active: view === "timeline",
                    link: viewLink("timeline"),
                  },
                  ...(nodes.length > 1
                    ? [
                        {
                          label: "Agents",
                          active: view === "agents",
                          link: viewLink("agents"),
                          count: nodes.length,
                        },
                      ]
                    : []),
                  ...(session
                    ? [
                        {
                          label: "Records",
                          active: view === "records",
                          link: viewLink("records"),
                        },
                      ]
                    : []),
                ]}
              />
              {!beside.inspector && (
                <Button
                  size="sm"
                  variant="ghost"
                  className="mr-1 ml-auto flex-none"
                  onClick={() => setDrawer("inspector")}
                >
                  <InfoIcon />
                  <span className="max-md:sr-only">Details</span>
                </Button>
              )}
            </div>
            <div className="min-h-0 flex-1">
              {view === "timeline" ? (
                <TurnTimeline
                  key={item.turn.key}
                  item={item}
                  items={turnItems}
                  runs={session ? undefined : runs}
                  stream={stream}
                />
              ) : view === "records" ? (
                <Records items={turnItems} />
              ) : view === "agents" ? (
                <AgentsView family={family} current={here} />
              ) : (
                <Conversation
                  items={items}
                  marksCapped={marksCapped}
                  earlier={earlier}
                />
              )}
            </div>
          </div>
        </SplitPane>
      </div>
      <Drawer
        side="left"
        label="Outline"
        open={drawer === "outline" && !beside.outline}
        onClose={() => setDrawer(undefined)}
      >
        {outline}
      </Drawer>
      <Drawer
        side="right"
        label="Details"
        open={drawer === "inspector" && !beside.inspector}
        onClose={() => {
          setDrawer(undefined)
          if (!nothing) choose(undefined)
        }}
        onLost={focusRecent}
      >
        {inspected}
      </Drawer>
    </div>
  )
}

const NOBODY: FamilyNode[] = []

/** focusOnce gives the focus to what `find` finds, once it is there. A
 * reader who does something first keeps it. */
function focusOnce(find: () => HTMLElement | undefined) {
  const watch = new MutationObserver(() => look())
  const stop = () => {
    watch.disconnect()
    window.removeEventListener("keydown", stop, true)
    window.removeEventListener("pointerdown", stop, true)
  }
  const look = () => {
    const el = find()
    if (!el) return
    stop()
    el.focus({ preventScroll: true })
  }
  watch.observe(document.body, { childList: true, subtree: true })
  window.addEventListener("keydown", stop, true)
  window.addEventListener("pointerdown", stop, true)
  look()
  return stop
}

/** AgentsView: the agents, also at a link to them before they are read,
 * or when there is only the one. */
function AgentsView({
  family: { data, isError },
  current,
}: {
  family: WorkspaceProps["family"]
  current?: FamilyNode
}) {
  if (!data)
    return isError ? (
      <EmptyState title="The agents could not be read">
        The page reads them again when something moves, or when it is reloaded.
      </EmptyState>
    ) : (
      <LoadingRows rows={4} />
    )
  if (data.nodes.length < 2)
    return <EmptyState title="One agent">It started no other agent.</EmptyState>
  return <Agents nodes={data.nodes} more={data.more} current={current} />
}

/** viewLink: this page with another middle; what is chosen stays. */
const viewLink = (view: RunSearch["view"]) =>
  ({
    to: ".",
    search: ((was: object) => ({ ...was, view })) as never,
    resetScroll: false,
  }) as const

/** Unread: the page of a session or a run before it is read, when it
 * cannot be, or while there is nothing of it. */
export function Unread({
  what,
  id,
  session,
  empty = false,
  error,
  onRetry,
}: {
  what: "The session" | "The run"
  id: string
  /** What can be deleted though nothing is in it. */
  session?: SessionRef
  empty?: boolean
  error: unknown
  onRetry: () => void
}) {
  const name = what === "The run" ? "Run" : "Session"
  return (
    <Page
      header={
        <PageHeader
          title={name}
          id={<CopyId id={id} label={`${name.toLowerCase()} id`} />}
          actions={empty && session && <WorkspaceMenu session={session} />}
        />
      }
    >
      {error ? (
        <ErrorState error={error} what={what} onRetry={onRetry} />
      ) : empty ? (
        <EmptyState title="No turns yet">
          The conversation appears here with the session&apos;s first message.
        </EmptyState>
      ) : (
        <LoadingRows rows={8} />
      )}
    </Page>
  )
}
