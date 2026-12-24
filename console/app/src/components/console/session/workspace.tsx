import { useNavigate } from "@tanstack/react-router"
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
import { Button } from "@/components/ui/button"
import { STATUS_LABEL } from "@/lib/api/status"
import { useSteps } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { StreamState } from "@/lib/api/stream"
import type {
  ConversationTurn,
  RunDetail,
  SessionDetail,
  SessionRef,
} from "@/lib/api/types"
import { usePref } from "@/lib/prefs"
import type { RunSearch, Selection } from "@/lib/search"

import { RunActions } from "./actions"
import { Conversation } from "./conversation"
import { Drawer } from "./drawer"
import { FIND_STEP } from "./find-step"
import { WorkspaceHeader } from "./header"
import { Inspector } from "./inspector"
import type { Issues } from "./issue-list"
import { WorkspaceMenu } from "./menu"
import type { MenuRun } from "./menu"
import type { Item } from "./model"
import { Outline } from "./outline"
import { TurnTimeline } from "./timeline"
import type { TurnItem } from "./turn"
import { nextOf, problemsOf, waitPlaces } from "./walk"
import { headline, stoppedAt } from "./words"
import {
  WorkspaceProvider,
  findPlace,
  placeId,
  useWorkspace,
} from "./workspace-context"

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
        })) as never,
        // The conversation goes to what is chosen itself.
        resetScroll: false,
      }),
    [navigate]
  )
  const context = React.useMemo(
    () => ({ session, stepsOf, chosen, choose }),
    [session, stepsOf, chosen, choose]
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
}: WorkspaceProps) {
  const { chosen, choose } = useWorkspace()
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
  const head = headline({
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
    stoppedAt(steps?.steps ?? [], lastStep)
  )
  const waits = waitPlaces(turnItems, !!session)
  const go = (list: readonly Selection[]) =>
    list.length > 0 ? () => choose(nextOf(list, chosen, turnItems)) : undefined
  const onNextProblem = go(problems.map((p) => p.at))
  const onNextWait = go(waits)
  const onKey = React.useEffectEvent((e: KeyboardEvent) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return
    const el = e.target as HTMLElement
    if (el.closest("input, textarea, select, [contenteditable]")) return
    // A dialog or a menu that is open has the keys, but for the drawers.
    if (el.closest("[role=menu]")) return
    const dialog = el.closest("[role=dialog]")
    if (dialog && !drawer) return
    if (e.key === "Escape" && !nothing && !dialog) close()
    else if (e.key === "n") onNextProblem?.()
    else if (e.key === "w") onNextWait?.()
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

  const outline = (
    <Outline
      items={turnItems}
      issues={issues}
      problems={problems}
      onNextProblem={onNextProblem}
      onNextWait={onNextWait}
    />
  )
  const inspected = <Inspector item={item} rest={rest} />
  const outlineOpen = beside.outline && outlinePref === "open"
  const last = turn.last_run_id ?? runs.at(-1)?.id

  return (
    <div className="flex h-full min-h-0 flex-col">
      <p role="status" className="sr-only">
        {STATUS_LABEL[turn.status]}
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
        onGo={(at) => {
          choose(at)
          // To the answer: it is in the inspector.
          requestAnimationFrame(() => inspector.current?.focus())
        }}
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
                className="px-2"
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
                ]}
              />
              {!beside.inspector && (
                <Button
                  size="sm"
                  variant="ghost"
                  className="mr-2 ml-auto"
                  onClick={() => setDrawer("inspector")}
                >
                  <InfoIcon />
                  Details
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

/** viewLink: this page with another middle; what is chosen stays. */
const viewLink = (view: RunSearch["view"]) =>
  ({
    to: ".",
    search: ((was: object) => ({ ...was, view })) as never,
    resetScroll: false,
  }) as const

/** useWidth: the width of an element; undefined until it is known. */
function useWidth(ref: React.RefObject<HTMLElement | null>) {
  const [width, setWidth] = React.useState<number>()
  React.useLayoutEffect(() => {
    const el = ref.current
    if (!el || typeof ResizeObserver === "undefined") return
    setWidth(el.clientWidth)
    const ro = new ResizeObserver(() => setWidth(el.clientWidth))
    ro.observe(el)
    return () => ro.disconnect()
  }, [ref])
  return width
}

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
