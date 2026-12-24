import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import { TriangleAlertIcon } from "lucide-react"
import * as React from "react"

import { CopyId } from "@/components/console/copy-id"
import { ErrorState, LoadingRows } from "@/components/console/empty-state"
import { JsonView } from "@/components/console/json-view"
import { RelativeTime } from "@/components/console/relative-time"
import { Facts, Muted } from "@/components/console/run/fold"
import { Button } from "@/components/ui/button"
import { deciderOf } from "@/lib/api/approvals"
import { isNotFound } from "@/lib/api/errors"
import { useDecidedLive } from "@/lib/api/live"
import { q } from "@/lib/api/queries"
import type { Approval, ApprovalContext, StepLine } from "@/lib/api/types"
import {
  approvalState,
  approvalVersion,
  argsSummary,
} from "@/lib/approval-view"
import { useAhead } from "@/lib/clock"
import { count, dateTime, shortId } from "@/lib/format"
import { sessionLink } from "@/lib/search"
import { cn } from "@/lib/utils"

import { CallIcon } from "../session/call-icon"
import { LongText } from "../session/long-text"
import { argsLine, firstLine, outcomeOf, stepTitle } from "../session/words"
import { stepLabel } from "../session/workspace-context"
import { DecideFoot, fateOf, useDecision } from "./decide"
import type { Drawn } from "./decide"
import { CardShell, Part, useCardKeys } from "./parts"
import type { CardVariant } from "./parts"
import { useLeft } from "./time-left"
import { cameOf, verdictOf } from "./words"

/** How much of a text the server sends. */
const TEXT_SENT = 4096

/** How often the server is asked about a call whose time seems over. */
const ASK_MS = 2000
/** A call that the server says waits this long after its time does wait:
 * then the clock here is wrong. The server closes one in a second or two. */
const STILL_MS = 5000

export interface DecisionCardProps {
  id: string
  /** The approval as another list has it: enough to decide by, should its
   * own document not be readable. */
  known?: Drawn & Partial<Approval>
  variant: CardVariant
  /** Whether a and d are this card's. */
  keys?: boolean
  /** Give the title the focus, once. */
  focus?: boolean
  /** In a queue: go to the next call that waits; null: none does. */
  onNext?: (() => void) | null
}

/** DecisionCard: one call that waits for a decision here, or did: what
 * led to it, exactly what would run, the answer, and what came of it.
 * Key it by the id. What it was drawn with stays: a live update changes
 * its state, never the call it is about. */
export function DecisionCard({
  id,
  known,
  variant,
  keys = true,
  focus = false,
  onNext,
}: DecisionCardProps) {
  const one = useQuery(q.approval(id))
  const read = one.data
  const [drawn, setDrawn] = React.useState<Drawn | undefined>(known ?? read)
  if (!drawn && (known ?? read)) setDrawn(known ?? read)
  /** The answer given here, before the document has it. */
  const [mine, setMine] = React.useState<Approval>()
  const card = React.useRef<HTMLElement>(null)
  const title = React.useRef<HTMLHeadingElement>(null)
  const next = React.useRef<HTMLButtonElement>(null)

  const newest =
    mine && (!read || read.status === "pending") ? mine : (read ?? known)
  const status = newest?.status ?? "pending"
  const context = read?.context
  const gone = isNotFound(one.error)
  const left = useLeft(newest?.expires_at)
  const readAt = one.dataUpdatedAt + useAhead()
  const past = status === "pending" && left !== undefined && left <= 0
  const still =
    past &&
    read !== undefined &&
    readAt > Date.parse(newest?.expires_at ?? "") + STILL_MS
  const decision = useDecision(
    drawn ?? { id, tool: "", args: undefined, args_sha256: "" },
    setMine
  )
  // Nothing is over while an answer from here may have counted.
  const over = past && !still && !decision.busy && !decision.unsure
  const settled = read !== undefined || one.error !== null
  const open = settled && status === "pending" && !over && !gone
  useDecidedLive(
    id,
    status === "pending" ? undefined : (newest?.resumed_by ?? undefined)
  )

  // Whether it is over, the server says: it may have been decided in the
  // same second.
  const { refetch } = one
  React.useEffect(() => {
    if (!over) return
    const ask = () => void refetch({ cancelRefetch: false })
    ask()
    const timer = setInterval(ask, ASK_MS)
    return () => clearInterval(timer)
  }, [over, refetch])

  const shown = drawn !== undefined
  React.useEffect(() => {
    if (focus) title.current?.focus()
  }, [focus, shown])

  // What had the focus may go with the question or the buttons. It then
  // goes to what the person does next, or stays with the card.
  const inside = React.useRef(false)
  React.useEffect(() => {
    if (open || !inside.current || document.activeElement !== document.body)
      return
    const to = mine ? (next.current ?? title.current) : title.current
    to?.focus()
  }, [open, mine, onNext])

  useCardKeys(card, keys && open, (key) => {
    if (key === "Escape") {
      if (!decision.asking) return false
      decision.back()
    } else decision.ask(key === "a" ? "approve" : "deny")
    return true
  })

  /** It waited when it was first shown here. */
  const [waited, setWaited] = React.useState(false)
  if (open && !waited) setWaited(true)

  if (!drawn || !newest)
    return one.error ? (
      <ErrorState
        error={one.error}
        what="This call"
        onRetry={() => void refetch()}
      />
    ) : (
      <LoadingRows rows={6} />
    )

  const { tool } = drawn
  const agent = newest.agent ?? "The agent"
  const who = deciderOf(newest)
  const closed = gone
    ? {
        verdict: "This call is gone",
        text: "Its run was deleted. Nobody can decide it any more.",
      }
    : status !== "pending"
      ? {
          verdict: verdictOf({ status }, status === "expired" ? "" : who),
          text: settled
            ? cameOf({ ...newest, status, agent }, context)
            : "Reading what came of it…",
        }
      : over
        ? {
            verdict: "Its time is over",
            text: "No answer counts as no.",
          }
        : undefined
  const fate = closed && !gone && fateOf(decision, false)
  const heard = !waited
    ? ""
    : closed
      ? `${fate ? `${fate} ` : ""}${closed.verdict}. ${closed.text}`
      : left !== undefined && left <= 60_000
        ? "Less than a minute is left to decide."
        : ""
  return (
    <div
      className="contents"
      onFocus={() => {
        inside.current = true
      }}
      onBlur={(e) => {
        if (e.target.isConnected) inside.current = false
      }}
    >
      <CardShell
        ref={card}
        title={title}
        variant={variant}
        agent={agent}
        asks={closed ? "asked to run" : "asks to run"}
        tool={tool}
        args={argsSummary(drawn.args)}
        expires={closed || still ? undefined : newest.expires_at}
        state={
          closed &&
          !over && (
            <span className="font-medium">
              {gone ? "Deleted" : approvalState({ status }).label}
            </span>
          )
        }
        heard={heard}
        left={
          context ? (
            <Evidence
              context={context}
              agent={agent}
              runId={newest.run_id ?? ""}
            />
          ) : one.error ? (
            <div className="flex flex-wrap items-center gap-2 rounded-input border border-warning/40 bg-warning-muted px-3 py-2 text-sm">
              <TriangleAlertIcon
                aria-hidden
                className="size-4 flex-none text-warning-foreground"
              />
              <p className="min-w-0 flex-1 basis-60">
                What led to this call could not be read: the user&apos;s
                message, the steps before it, and what the tool says it does.
                The arguments are the exact ones.
              </p>
              <Button
                size="sm"
                variant="secondary"
                onClick={() => void refetch()}
              >
                {one.isFetching ? "Reading…" : "Try again"}
              </Button>
            </div>
          ) : (
            <LoadingRows rows={4} />
          )
        }
        right={
          <>
            <Part title="Exact arguments">
              <ExactArgs args={drawn.args} />
            </Part>
            {context && (
              <Part title="What the tool says it does">
                <p className="text-sm break-words">
                  {context.tool_description ?? <Missing />}
                </p>
              </Part>
            )}
            {context && context.others.length > 0 && (
              <Part title="Other calls of this run">
                <ul className="flex flex-col gap-1 text-sm">
                  {context.others.map((o) => (
                    <li key={o.id} className="flex items-baseline gap-2">
                      <Link
                        to="/approvals"
                        search={{
                          id: o.id,
                          status:
                            o.status === "pending" ? undefined : "decided",
                        }}
                        className="min-w-0 rounded-sm font-mono text-xs break-words underline underline-offset-4 outline-none focus-visible:outline-2 focus-visible:outline-ring"
                      >
                        {o.tool}
                      </Link>
                      <span className="flex-none text-muted-foreground">
                        {approvalState({ status: o.status }).label}
                      </span>
                    </li>
                  ))}
                </ul>
              </Part>
            )}
            <CallFacts
              approval={newest}
              context={context}
              open={!closed}
              variant={variant}
            />
          </>
        }
        foot={
          closed ? (
            <div className="flex flex-col gap-1.5">
              {fate && <p className="text-sm text-danger-foreground">{fate}</p>}
              <p className="text-sm font-semibold">
                {closed.verdict}
                {newest.decided_at && !gone && (
                  <span className="font-normal text-muted-foreground">
                    {" "}
                    <RelativeTime time={newest.decided_at} sentence />
                  </span>
                )}
                .
              </p>
              <p className="max-h-32 overflow-y-auto text-sm break-words">
                {closed.text}
              </p>
              {status !== "expired" && newest.reason && (
                <Said label="Reason">
                  {approvalState({ status, reason: newest.reason }).why ??
                    newest.reason}
                </Said>
              )}
              {newest.content && (
                <Said label="Result given">{newest.content}</Said>
              )}
              {onNext ? (
                <Button ref={next} className="mt-1 w-fit" onClick={onNext}>
                  Next call that waits
                </Button>
              ) : (
                onNext === null && <Muted>Nothing else waits for you.</Muted>
              )}
            </div>
          ) : open ? (
            <DecideFoot
              of={decision}
              drawn={drawn}
              agent={agent}
              others={context?.others}
            />
          ) : (
            <Muted>Reading what led to this call. Then you can decide.</Muted>
          )
        }
      />
    </div>
  )
}

const Said = ({
  label,
  children,
}: {
  label: string
  children: React.ReactNode
}) => (
  <p className="max-h-32 overflow-y-auto text-sm break-words whitespace-pre-wrap">
    <span className="text-muted-foreground">{label}: </span>
    {children}
  </p>
)

const Missing = () => (
  <span className="text-muted-foreground">Not recorded.</span>
)

/** ExactArgs: the arguments as they are stored. */
export function ExactArgs({ args }: { args: unknown }) {
  return (
    <>
      <JsonView value={args} depth={6} />
      {tooLong(args) && (
        <p className="text-xs text-warning-foreground">
          A number here is longer than this page can show: its last digits may
          differ.
        </p>
      )}
    </>
  )
}

/** Whether a number in it is past what JavaScript holds exactly. */
const tooLong = (v: unknown): boolean =>
  typeof v === "number"
    ? Number.isInteger(v) && !Number.isSafeInteger(v)
    : typeof v === "object" && v !== null && Object.values(v).some(tooLong)

/** Evidence: what the user wrote, what the agent wrote, and the steps
 * before the call. */
function Evidence({
  context: c,
  agent,
  runId,
}: {
  context: ApprovalContext
  agent: string
  runId: string
}) {
  const link = placeIn(c, runId)
  return (
    <>
      <Part title="The user wrote">
        {c.input === null ? (
          <Missing />
        ) : (
          <div className="rounded-input bg-muted px-3 py-2">
            <LongText text={c.input} />
            {c.input_bytes > TEXT_SENT && <Cut />}
          </div>
        )}
      </Part>
      <Part title={`${agent} wrote`}>
        {c.text === null ? (
          <Missing />
        ) : c.text === "" ? (
          <Muted>Nothing with this call.</Muted>
        ) : (
          <>
            <LongText text={c.text} />
            {c.text_bytes > TEXT_SENT && <Cut />}
          </>
        )}
      </Part>
      <Part title="Steps before">
        {c.before_more > 0 && (
          <Muted>
            {count(c.before_more)} earlier{" "}
            {c.before_more === 1 ? "step" : "steps"}, not listed here.
          </Muted>
        )}
        {c.before.length === 0 && (
          <Muted>
            {c.step === null
              ? "The step that asked is not stored."
              : "None: this was its first step."}
          </Muted>
        )}
        <ul className="flex flex-col">
          {c.before.flatMap((s, i) => {
            const n = stepIn(c, i)
            const label = stepLabel(c.position, n)
            return s.calls.length === 0
              ? [
                  <Line
                    key={n}
                    link={link(n)}
                    label={label}
                    head={stepTitle(s)}
                    text={firstLine(s.text)}
                  />,
                ]
              : s.calls.map((call) => (
                  <Line
                    key={`${n} ${call.call_id}`}
                    link={link(n, call.call_id)}
                    label={label}
                    icon={<CallIcon call={call} className="mt-0.5" />}
                    head={
                      <>
                        <span className="font-mono text-foreground">
                          {call.name}
                        </span>{" "}
                        {argsLine(call)}
                      </>
                    }
                    text={outcomeOf(call)}
                  />
                ))
          })}
        </ul>
      </Part>
    </>
  )
}

const Cut = () => (
  <Muted>This is the beginning. The whole text is in the session.</Muted>
)

/** The index of a step before the call: in the turn, or in all the parts
 * of its run when there is no turn (each part counts from 0 there). */
const stepIn = (c: ApprovalContext, i: number): number =>
  c.turn_key ? c.before[i].step : c.before_more + i

/** placeIn: the link to a step or a call, in the session or the run. */
const placeIn =
  (c: ApprovalContext | undefined, runId: string) =>
  (step?: number, call?: string) =>
    c?.session_id && c.turn_key
      ? sessionLink(
          { session_id: c.session_id, namespace: c.namespace },
          { turn: c.turn_key, step, call }
        )
      : ({
          to: "/runs/$runId",
          params: { runId },
          search: { step, call },
        } as const)

function Line({
  link,
  label,
  icon,
  head,
  text,
}: {
  link: ReturnType<ReturnType<typeof placeIn>>
  label: string
  icon?: React.ReactNode
  head: React.ReactNode
  text: StepLine["text"] | undefined
}) {
  return (
    <li className="border-b last:border-b-0">
      <Link
        {...link}
        className="flex min-w-0 gap-2 rounded-sm py-1.5 text-xs outline-none hover:bg-muted focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
      >
        <span className="flex w-4 flex-none justify-center">{icon}</span>
        <span className="min-w-0 flex-1">
          <span className="line-clamp-2 break-words text-muted-foreground">
            {head}
          </span>{" "}
          {text && (
            <span className="line-clamp-3 text-sm break-words">{text}</span>
          )}
        </span>
        <span className="flex-none font-mono text-subtle-foreground tabular-nums">
          <span className="sr-only">step </span>
          {label}
        </span>
      </Link>
    </li>
  )
}

function CallFacts({
  approval: a,
  context: c,
  open,
  variant,
}: {
  approval: Drawn & Partial<Approval>
  context: ApprovalContext | undefined
  open: boolean
  variant: CardVariant
}) {
  const version = approvalVersion(a.agent_version)
  const step =
    c && c.step !== null
      ? c.turn_key
        ? c.step
        : c.before_more + c.before.length
      : undefined
  const place =
    variant === "page" && a.run_id
      ? placeIn(c, a.run_id)(step, step === undefined ? undefined : a.call_id)
      : undefined
  return (
    <Facts
      rows={[
        ["Asked", a.requested_at && dateTime(a.requested_at)],
        [
          "Expires",
          a.expires_at
            ? `${dateTime(a.expires_at)}${open ? ", then it counts as no" : ""}`
            : open && a.requested_at
              ? "never: it waits until somebody decides"
              : undefined,
        ],
        open && ["Who may decide", "anyone signed in here, or a secret key"],
        version && [
          "Version",
          <Link
            key="v"
            to="/agents/$name"
            params={{ name: a.agent ?? "" }}
            search={{ v: version.number }}
            className={LINK}
          >
            {a.agent} v{version.number}
            {version.labels.length > 0 && ` (${version.labels.join(", ")})`}
          </Link>,
        ],
        !!a.resumed_by && [
          "Went on as",
          <Link
            key="r"
            to="/runs/$runId"
            params={{ runId: a.resumed_by }}
            className={cn(LINK, "font-mono")}
          >
            {shortId(a.resumed_by)}
          </Link>,
        ],
        !!a.call_id && [
          "Call",
          <CopyId key="c" id={a.call_id} label="call id" />,
        ],
        place && [
          c?.turn_key ? "Session" : "Run",
          <Link key="s" {...place} className={LINK}>
            Open it at this call
          </Link>,
        ],
      ]}
    />
  )
}

const LINK =
  "rounded-sm underline underline-offset-4 outline-none focus-visible:outline-2 focus-visible:outline-ring"
