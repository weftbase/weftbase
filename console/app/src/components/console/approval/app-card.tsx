import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import * as React from "react"

import { Facts, Muted } from "@/components/console/run/fold"
import { stepQuery, toolsOf } from "@/lib/api/steps"
import type { AppWait } from "@/lib/api/types"
import { argsSummary } from "@/lib/approval-view"
import { dateTime } from "@/lib/format"
import { sessionLink } from "@/lib/search"

import { openCalls } from "../session/model"
import type { OpenCall } from "../session/model"
import { ExactArgs } from "./card"
import { CardShell, Part, useCardKeys } from "./parts"

/** AppCard: a call that waits in an app's own session. It is shown, and
 * answered there: nothing here can. */
export function AppCard({
  wait: listed,
  focus = false,
}: {
  /** undefined: it is not among the calls that wait. */
  wait: AppWait | undefined
  focus?: boolean
}) {
  const [shown, setShown] = React.useState(listed)
  if (listed && listed !== shown) setShown(listed)
  const card = React.useRef<HTMLElement>(null)
  const title = React.useRef<HTMLHeadingElement>(null)
  const [asked, setAsked] = React.useState(false)
  const session = shown && {
    session_id: shown.session_id,
    namespace: shown.namespace,
  }
  const step = shown?.wait.step ?? undefined
  const doc = useQuery({
    ...stepQuery(
      { session: session ?? { session_id: "" }, turn: shown?.turn_key ?? "" },
      step ?? 0
    ),
    enabled: step !== undefined,
  })
  const drawn = shown !== undefined
  React.useEffect(() => {
    if (focus && drawn) title.current?.focus()
  }, [focus, drawn])
  useCardKeys(card, drawn, (key) => {
    if (key === "Escape") return false
    setAsked(true)
    return true
  })
  if (!shown || !session)
    return (
      <p className="p-6 text-sm text-muted-foreground">
        This call no longer waits, or it is not one this Console can show.
      </p>
    )
  const [call] = openCalls({ waits: [shown.wait] })
  const tool = shown.wait.tool ?? "a tool"
  const where = shown.service ?? "its app"
  // The query may hold another step while the own one is not known.
  const read = step === undefined ? undefined : doc.data
  const args = read?.tool_calls.find(
    (c) => c.call_id === shown.wait.call_id
  )?.args
  const about = toolsOf(read)?.find((t) => t.name === tool)?.description
  const reading = doc.isLoading ? "Reading…" : undefined
  return (
    <CardShell
      ref={card}
      title={title}
      variant="page"
      agent={shown.agent}
      asks={listed ? "asks to run" : "asked to run"}
      tool={tool}
      args={shown.wait.revision_of ? "" : argsSummary(args)}
      expires={listed && shown.wait.expires_at}
      heard={
        !listed
          ? "This call no longer waits."
          : asked
            ? `This call is answered in ${where}, not here.`
            : ""
      }
      left={
        <Part title="What led to it">
          <p className="text-sm">
            <Link
              {...sessionLink(session, {
                turn: shown.turn_key,
                step,
                call: step === undefined ? undefined : shown.wait.call_id,
              })}
              className="rounded-sm underline underline-offset-4 outline-none focus-visible:outline-2 focus-visible:outline-ring"
            >
              Open its session at this call
            </Link>
          </p>
        </Part>
      }
      right={
        <>
          <Part title="Exact arguments">
            {shown.wait.revision_of ? (
              <Muted>
                They were edited after the agent asked. The new ones are not
                recorded.
              </Muted>
            ) : args === undefined || args === null ? (
              <Muted>{reading ?? "Not recorded."}</Muted>
            ) : (
              <ExactArgs args={args} />
            )}
          </Part>
          <Part title="What the tool says it does">
            {about ? (
              <p className="text-sm break-words">{about}</p>
            ) : (
              <Muted>{reading ?? "Not recorded."}</Muted>
            )}
          </Part>
          <Facts
            rows={[
              [
                "Asked",
                shown.wait.requested_at && dateTime(shown.wait.requested_at),
              ],
              ["Expires", call?.expires],
              ["Needs", call?.approvers],
              ["Session", shown.namespace && `in namespace ${shown.namespace}`],
            ]}
          />
        </>
      }
      foot={
        listed && call ? (
          <Elsewhere call={call} where={where} />
        ) : (
          <p className="text-sm font-semibold">
            It no longer waits. Its session says what came of it.
          </p>
        )
      }
    />
  )
}

/** Elsewhere: where a call is answered that cannot be answered here. */
export function Elsewhere({
  call,
  where,
}: {
  call: OpenCall
  /** The app, by its service name. */
  where: string
}) {
  return (
    <div className="flex flex-col gap-1">
      <p className="text-sm font-semibold">
        This is answered in {where}, not here.
      </p>
      <Muted>{call.elsewhere}</Muted>
    </div>
  )
}
