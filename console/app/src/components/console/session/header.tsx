import { Link } from "@tanstack/react-router"
import { ArrowRightIcon, ExternalLinkIcon, InfoIcon } from "lucide-react"
import * as React from "react"

import { TimeLeft } from "@/components/console/approval/time-left"
import { CopyId } from "@/components/console/copy-id"
import { useNow } from "@/components/console/relative-time"
import { LivePill, StatusBadge } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import type { StreamState } from "@/lib/api/stream"
import type {
  ConversationTurn,
  RunDetail,
  SessionDetail,
} from "@/lib/api/types"
import { serverNow } from "@/lib/clock"
import { cost, costNote, count, duration, tokens, tokensOf } from "@/lib/format"
import type { CostLike } from "@/lib/format"
import { cn } from "@/lib/utils"

import { turnTimes } from "./model"
import type { Headline } from "./words"
import { useWorkspace } from "./workspace-context"

/** appUrl: the app page a run names, only when it is a web address
 * (http or https). Anything else (javascript:, data:, a relative path)
 * is not a link the Console opens. */
export function appUrl(v: unknown): string | undefined {
  if (typeof v !== "string" || !v) return undefined
  try {
    const u = new URL(v)
    return u.protocol === "http:" || u.protocol === "https:"
      ? u.toString()
      : undefined
  } catch {
    return undefined
  }
}

/** WorkspaceHeader: what was asked, the state in one sentence, the
 * recorded reason, and the one thing to do about it. */
export function WorkspaceHeader({
  title,
  id,
  agent,
  turn,
  turns,
  head,
  facts,
  runs,
  stream,
  going,
  onGo,
  actions,
}: {
  title: string
  id: string
  agent: string
  /** The newest turn. */
  turn: ConversationTurn
  /** Every turn, when all are loaded: their times are added up. */
  turns?: readonly ConversationTurn[]
  head: Headline
  /** The session's totals; absent for a run of no session. */
  facts?: SessionDetail
  /** The runs of the newest turn that are read. */
  runs: readonly RunDetail[]
  stream: StreamState
  /** Something still goes on here, or in an agent below. */
  going: boolean
  /** Go to what the head points at; absent: it points at nothing. */
  onGo?: () => void
  actions: React.ReactNode
}) {
  const { session } = useWorkspace()
  const now = Math.max(useNow(), serverNow())
  const link = appUrl(runs.at(0)?.meta["weft.page_url"])
  return (
    <header className="flex flex-none flex-col gap-1 px-4 pt-2 pb-2.5">
      <div className="flex min-h-7 flex-wrap items-center gap-x-2 gap-y-1 whitespace-nowrap md:flex-nowrap">
        <h1 className="flex max-w-full min-w-0 items-center gap-1.5 text-sm">
          <Link
            to={session ? "/sessions" : "/runs"}
            className="flex-none rounded-sm py-1 text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
          >
            {session ? "Sessions" : "Runs"}
          </Link>
          <span aria-hidden className="text-subtle-foreground">
            /
          </span>
          <span className="min-w-0 truncate font-medium" title={title}>
            {title}
          </span>
        </h1>
        <StatusBadge state={turn.status} session={!!session} />
        {turn.status === "waiting" && (
          <TimeLeft expires={turn.waiting?.expires} />
        )}
        <CopyId id={id} label={session ? "session id" : "run id"} />
        <LivePill state={stream} going={going} />
        <div className="ml-auto flex flex-none flex-wrap items-center gap-2">
          {link && (
            <Button asChild size="sm" variant="ghost">
              <a href={link} target="_blank" rel="noreferrer noopener">
                <ExternalLinkIcon />
                Open in app
              </a>
            </Button>
          )}
          {actions}
        </div>
      </div>
      <div className="flex flex-wrap items-end gap-x-6 gap-y-2">
        <div className="min-w-0 flex-1 basis-80">
          <p className="text-lg leading-6 font-semibold text-balance break-words">
            {head.text}
          </p>
          {head.reason && (
            <p
              className={cn(
                "line-clamp-3 text-sm break-words",
                (turn.status === "failed" || head.agent?.status === "failed") &&
                  "text-danger-foreground"
              )}
            >
              {head.reason}
            </p>
          )}
          <p className="line-clamp-2 text-sm break-words">
            <span className="text-muted-foreground">Asked: </span>
            {turn.input || "not recorded"}
          </p>
        </div>
        {onGo && (
          <Button onClick={onGo} className="flex-none">
            {head.goText}
            <ArrowRightIcon />
          </Button>
        )}
      </div>
      <Figures
        agent={agent}
        turn={turn}
        turns={turns}
        facts={facts}
        place={facts ? runsIn(facts) : placeOf(runs.at(-1))}
        now={now}
      />
      <Missing runs={runs} />
    </header>
  )
}

const plural = (n: number, one: string) =>
  `${count(n)} ${one}${n === 1 ? "" : "s"}`

/** runsIn: Weftbase, or the app by the name it gives itself. */
export const runsIn = (s: Pick<SessionDetail, "here" | "service">) =>
  s.here ? "Weftbase" : s.service

/** placeOf: the same for a run: one with a registered version was sent to
 * a build by Weftbase. */
const placeOf = (r: RunDetail | undefined) =>
  r && runsIn({ here: !!r.agent_version, service: r.service })

/** withoutSubagents: that the sessions under this one spent more, which its
 * own figures leave out. */
const withoutSubagents = (s: SessionDetail) => {
  const { input_tokens, output_tokens } = s.delegated_sessions_usage
  if (input_tokens + output_tokens === 0) return ""
  const theirs = cost({
    cost_usd: s.delegated_sessions_cost_usd,
    cost_known: s.delegated_sessions_cost_known,
  })
  return theirs === "unknown"
    ? " without its child sessions"
    : ` without its child sessions' ${theirs}`
}

/** Figures: the page's totals in one line that wraps. A figure nobody
 * recorded is left out, but for the cost: that it is unknown is said. */
function Figures({
  agent,
  turn,
  turns,
  facts,
  place,
  now,
}: {
  agent: string
  turn: ConversationTurn
  turns?: readonly ConversationTurn[]
  facts?: SessionDetail
  /** Where it runs, as far as that is recorded. */
  place?: string
  now: number
}) {
  const times = turns
    ?.filter((t) => t.status !== "queued" && t.run_count > 0)
    .map((t) => turnTimes(t, now))
  const sum = (pick: "own" | "waited") =>
    times?.reduce((n, t) => n + t[pick], 0) ?? 0
  const usage = facts?.usage ?? turn.usage
  const used = usage.input_tokens + usage.output_tokens
  const bill: CostLike = facts ?? turn
  const price = cost(bill)
  const subagents = facts ? withoutSubagents(facts) : ""
  const version = turn.agent_version
  const issues = turns?.reduce((n, t) => n + t.issues, 0)
  const figures: { text: string; title?: string }[] = [
    {
      text: version ? `${agent} v${version.number}` : agent,
      title: version?.id,
    },
    { text: facts ? plural(facts.turns, "turn") : plural(turn.steps, "step") },
  ]
  if (times && times.length > 0)
    figures.push({
      text: `${duration(sum("own"))} at work`,
      title: "Without the time it waited for a person",
    })
  if (turn.status === "queued")
    figures.push({ text: `${duration(turnTimes(turn, now).own)} in the queue` })
  if (sum("waited") > 0)
    figures.push({ text: `${duration(sum("waited"))} waited` })
  if (used > 0)
    figures.push(
      {
        text: `${tokensOf(used, bill)} tokens`,
        title: `${tokens(usage.input_tokens)} in, ${tokens(usage.output_tokens)} out`,
      },
      {
        text: `${price === "unknown" ? "cost unknown" : price}${subagents}`,
        title: costNote(bill),
      }
    )
  if (issues) figures.push({ text: plural(issues, "issue") })
  if (place) figures.push({ text: `runs in ${place}` })
  return (
    <ul
      aria-label="Figures"
      className="flex flex-wrap gap-x-4 gap-y-0.5 font-mono text-xs text-muted-foreground tabular-nums"
    >
      {figures.map(({ text, title }, i) => (
        <li key={i} title={title}>
          {text}
        </li>
      ))}
    </ul>
  )
}

/** Missing: what of the newest turn is not stored, in one line that
 * opens to the rest and to how to have it recorded. */
function Missing({ runs }: { runs: readonly RunDetail[] }) {
  const derived = runs.some((r) => r.derived)
  const gone = runs.at(-1)
  const holes = runs
    .flatMap((r) => r.holes)
    // A derived run's own hole says what the sentence below says.
    .filter((h) => !(derived && h.hole === "derived"))
  const over =
    gone?.ledger_only && gone.status !== "queued" && gone.status !== "running"
  const notes = [
    ...new Set([
      ...(over
        ? [
            "Only the run's place in the queue is stored: its records were deleted, or never arrived.",
          ]
        : []),
      ...(derived
        ? [
            "This was built from plain OpenTelemetry spans. They carry no messages, requests or tool arguments, so those cannot be shown.",
          ]
        : []),
      ...holes.map(
        (h) => `Some records are missing: ${h.reason.replace(/\.$/, "")}.`
      ),
    ]),
  ]
  const fixes = [
    ...new Set(
      runs.flatMap((r) => r.holes.flatMap((h) => (h.fix ? [h.fix] : [])))
    ),
  ]
  if (notes.length === 0) return null
  const line = (
    <>
      <InfoIcon
        aria-hidden
        className="mt-px size-3.5 flex-none text-subtle-foreground"
      />
      <span className="min-w-0">{notes[0]}</span>
    </>
  )
  const rest = [
    ...notes.slice(1),
    ...fixes.map((f) => `To record it: ${f.replace(/\.$/, "")}.`),
  ]
  if (rest.length === 0)
    return (
      <p className="flex items-start gap-1.5 text-xs text-muted-foreground">
        {line}
      </p>
    )
  return (
    <details className="text-xs text-muted-foreground">
      <summary className="flex w-fit cursor-pointer items-start gap-1.5 rounded-sm outline-none focus-visible:outline-2 focus-visible:outline-ring">
        {line}
        <span className="flex-none underline underline-offset-2">More</span>
      </summary>
      <ul className="flex flex-col gap-1 py-1 pl-5">
        {rest.map((t) => (
          <li key={t}>{t}</li>
        ))}
      </ul>
    </details>
  )
}
