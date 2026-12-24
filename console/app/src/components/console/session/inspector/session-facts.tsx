import { Link } from "@tanstack/react-router"
import * as React from "react"

import { CopyId } from "@/components/console/copy-id"
import { RelativeTime } from "@/components/console/relative-time"
import { SESSION_LABEL, STATUS_HINT } from "@/lib/api/status"
import type {
  ConversationTurn,
  SessionDetail,
  SessionRow,
} from "@/lib/api/types"
import { DASH, cost, costNote, count, dateTime, tokens } from "@/lib/format"
import { cn } from "@/lib/utils"

import { SessionLink } from "../marker"
import { runsIn } from "../header"
import { apartOf, costWords, forkOrigin } from "../model"
import type { Grant } from "../model"
import { OutcomeStrip } from "../outcome-strip"
import { Frame } from "./frame"

function Group({
  title,
  children,
}: {
  title: string
  children: React.ReactNode
}) {
  return (
    <section className="flex flex-col gap-1.5 border-b px-3 py-3 last:border-b-0">
      <h3 className="table-head">{title}</h3>
      <dl className="grid grid-cols-[84px_minmax(0,1fr)] items-center gap-x-2 gap-y-1 text-xs">
        {children}
      </dl>
    </section>
  )
}

function Row({
  label,
  children,
  title,
  mono = false,
}: {
  label: string
  children: React.ReactNode
  title?: string
  mono?: boolean
}) {
  return (
    <>
      <dt className="text-muted-foreground">{label}</dt>
      <dd
        title={title}
        className={cn(
          "flex min-h-5 min-w-0 items-center",
          mono && "font-mono tabular-nums"
        )}
      >
        {children}
      </dd>
    </>
  )
}

function statusWords(s: SessionRow): string {
  const extra: string[] = []
  if (s.waiting)
    extra.push(
      `${count(s.waiting.count)} ${s.waiting.count === 1 ? "call waits" : "calls wait"} for a decision` +
        (s.waiting.expires
          ? `, the first until ${dateTime(s.waiting.expires)}`
          : "")
    )
  if (s.failed_turns) extra.push(`${count(s.failed_turns)} failed`)
  if (s.cancelled_turns) extra.push(`${count(s.cancelled_turns)} cancelled`)
  if (s.ended_turns) extra.push(`${count(s.ended_turns)} ended early`)
  return extra.join(" · ")
}

/** Grants: the calls that were decided in advance. */
function Grants({
  grants,
  whole,
}: {
  grants: readonly Grant[]
  whole: boolean
}) {
  return (
    <section className="flex flex-col gap-1.5 border-b px-3 py-3 text-xs">
      <h3 className="table-head">Decided in advance</h3>
      <ul className="flex flex-col gap-2">
        {grants.map((g) => (
          <li key={g.id} title={`Grant ${g.id}`} className="break-words">
            <span className="font-mono font-medium">
              {g.tool ?? "A tool that is not recorded"}
            </span>{" "}
            {g.deny ? "is refused" : "may run"} without asking
            {g.reason && `: ${g.reason}`}
            <span className="block text-muted-foreground">
              {grantWords(g).join(" · ")}
            </span>
          </li>
        ))}
      </ul>
      {!whole && (
        <p className="text-muted-foreground">
          Of the turns that are loaded; the Records tab has them all.
        </p>
      )}
    </section>
  )
}

function grantWords(g: Grant): string[] {
  const times = (n: number) => `${count(n)} ${n === 1 ? "time" : "times"}`
  return [
    g.made
      ? `Made ${dateTime(g.made)}${g.by ? ` by ${g.by}` : ""}`
      : "The record that made it is not loaded",
    ...(g.uses === undefined
      ? []
      : g.most !== undefined
        ? [`Used ${count(g.uses)} of ${times(g.most)}`]
        : [g.uses === 0 ? "Never used" : `Used ${times(g.uses)}`]),
    ...(g.expiry ? [`Until ${dateTime(g.expiry)}`] : []),
    ...(g.end ? [g.end === "revoked" ? "Revoked" : "Used up"] : []),
    ...(g.conditions
      ? [
          `${count(g.conditions)} ${g.conditions === 1 ? "condition" : "conditions"} on the arguments, which weft does not report`,
        ]
      : []),
  ]
}

/** SessionFacts: the session's facts, when nothing is chosen. A fact
 * that is not known has no row. Each fact lives here once: the agent and
 * the version it runs, how the turns went, the totals, when, the ids,
 * and where the session came from. */
export function SessionFacts({
  session,
  newest,
  grants,
  whole,
}: {
  session: SessionDetail
  /** The newest loaded turn: the version the session runs now. */
  newest: ConversationTurn | undefined
  /** The decisions given for later calls. */
  grants: readonly Grant[]
  /** Those are all of them: every record is loaded. */
  whole: boolean
}) {
  const s = session
  const v = newest?.agent_version
  const lastRun = newest?.last_run_id
  const fork = s.forked_from_session
    ? forkOrigin(s.forked_from_session)
    : undefined
  const words = statusWords(s)
  // Every session under this one, at any depth; when a part of that has
  // no price, what is known of those right below it is the least it is.
  const apart = apartOf({
    ...s,
    ...(s.delegated_usage && {
      delegated_usage: s.delegated_sessions_usage,
      delegated_cost: {
        cost_usd: s.delegated_sessions_cost_usd,
        cost_known: s.delegated_sessions_cost_known,
        cost_reason: s.delegated_sessions_cost_reason,
        cost_partial: s.delegated_cost?.cost_known
          ? { usd: s.delegated_cost.cost_usd ?? 0, priced: 1, of: 1 }
          : s.delegated_cost?.cost_partial,
      },
    }),
  })
  const used = s.usage.input_tokens + s.usage.output_tokens
  return (
    <Frame title="This session">
      <Group title="Agent">
        {s.agent && (
          <Row label="Agent">
            <Link
              to="/agents/$name"
              params={{ name: s.agent }}
              className="truncate rounded-sm py-1 font-medium underline-offset-2 outline-none hover:underline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring"
            >
              {s.agent}
            </Link>
          </Row>
        )}
        {v && (
          <Row
            label="Version"
            title={`${v.id}: the version of the newest turn`}
          >
            <span className="flex min-w-0 items-center gap-1.5">
              <span className="font-mono">v{v.number}</span>
              {(v.labels ?? []).map((l) => (
                <span
                  key={l}
                  className="rounded-sm border px-1 text-[11px] leading-4 text-muted-foreground"
                >
                  {l}
                </span>
              ))}
            </span>
          </Row>
        )}
        {runsIn(s) && <Row label="Runs in">{runsIn(s)}</Row>}
        <Row label="Status">
          <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span title={STATUS_HINT[s.status]}>{SESSION_LABEL[s.status]}</span>
            <OutcomeStrip session={s} />
          </span>
        </Row>
        {words && (
          <Row label="">
            <span className="text-muted-foreground">{words}</span>
          </Row>
        )}
      </Group>

      {grants.length > 0 && <Grants grants={grants} whole={whole} />}

      <Group title="Totals">
        <Row label="Turns" mono title={`${count(s.runs)} runs`}>
          {count(s.turns)}
        </Row>
        <Row label="Tokens" mono>
          <span>
            {tokens(s.usage.input_tokens + s.usage.output_tokens)}
            <span className="ml-1.5 font-sans text-muted-foreground">
              {tokens(s.usage.input_tokens)} in ·{" "}
              {tokens(s.usage.output_tokens)} out
            </span>
          </span>
        </Row>
        <Row label="Cost" mono title={costNote(s)}>
          {used === 0 ? DASH : cost(s)}
        </Row>
        {used > 0 && !s.cost_known && costNote(s) && (
          <Row label="">
            <span className="text-muted-foreground">{costNote(s)}</span>
          </Row>
        )}
      </Group>

      {apart.length > 0 && (
        <Group title="Not in the totals">
          {apart.map((a) => (
            <Row
              key={a.label}
              label={a.label}
              mono
              title={[a.title, costNote(a.cost)].filter(Boolean).join("\n")}
            >
              <span>
                {tokens(a.usage.input_tokens + a.usage.output_tokens)}
                <span className="ml-1.5 font-sans text-muted-foreground">
                  {a.cost ? costWords(a.cost) : "cost unknown"}
                </span>
              </span>
            </Row>
          ))}
        </Group>
      )}

      <Group title="Time">
        <Row label="Started">
          <RelativeTime time={s.first_seen} />
        </Row>
        <Row label="Last activity">
          <RelativeTime time={s.last_seen} />
        </Row>
      </Group>

      <Group title="Identifiers">
        <Row label="Session">
          <CopyId id={s.session_id} label="session id" className="-ml-1" />
        </Row>
        {s.namespace && (
          <Row label="Namespace">
            <CopyId id={s.namespace} full label="namespace" className="-ml-1" />
          </Row>
        )}
        {s.public_id && (
          <Row label="Public id">
            <CopyId id={s.public_id} label="public id" className="-ml-1" />
          </Row>
        )}
        {lastRun && (
          <Row label="Newest run">
            <CopyId id={lastRun} label="run id" className="-ml-1" />
          </Row>
        )}
      </Group>

      {(fork || s.parent_session) && (
        <Group title="Lineage">
          {fork && (
            <Row
              label="Fork of"
              title={fork.entry ? `Forked at entry ${fork.entry}` : undefined}
            >
              <SessionLink
                session={{
                  session_id: fork.session,
                  namespace: s.namespace,
                }}
              />
            </Row>
          )}
          {s.parent_session && (
            <Row
              label="Started by"
              title={
                s.parent_turn
                  ? "The session, at the turn that started this one"
                  : undefined
              }
            >
              <SessionLink
                session={{
                  session_id: s.parent_session,
                  namespace: s.namespace,
                }}
                at={{ turn: s.parent_turn_key }}
              />
            </Row>
          )}
        </Group>
      )}
    </Frame>
  )
}
