import { useQuery, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import { Input } from "@/components/ui/input"
import { findStepsQuery, stepsKey } from "@/lib/api/steps"
import type { StepsWindow } from "@/lib/api/steps"
import { count } from "@/lib/format"

import type { TurnItem } from "./turn"
import { argsLine } from "./words"
import { stepLabel, useWorkspace } from "./workspace-context"

/** The id of the box, for the key that goes to it. */
export const FIND_STEP = "find-step"

/** FindStep: a step number goes to that step; a part of a tool's name
 * lists the steps that called it. Of one turn: the one that is chosen,
 * else the newest; "2.3" names the turn itself. */
export function FindStep({
  item,
  items,
}: {
  item: TurnItem
  items: readonly TurnItem[]
}) {
  const qc = useQueryClient()
  const { session, stepsOf, choose } = useWorkspace()
  const { turn, position } = item
  const turnKey = session ? turn.key : undefined
  const [text, setText] = React.useState("")
  const typed = text.trim()
  const [, ofTurn, digits] = /^(?:(\d+)\.)?(\d[\d,]*)$/.exec(typed) ?? []
  const number = digits ? Number(digits.replaceAll(",", "")) : undefined
  const target =
    session && ofTurn
      ? items.find((i) => i.position === Number(ofTurn))?.turn
      : turn
  // The records may hold a step more than the turn counts.
  const steps =
    target &&
    Math.max(
      target.steps,
      qc.getQueryData<StepsWindow>(stepsKey(stepsOf(target.key)))?.total ?? 0
    )
  const tool = React.useDeferredValue(number === undefined ? typed : "")
  const found = useQuery({
    ...findStepsQuery(stepsOf(turn.key), tool),
    enabled: tool !== "",
  })
  const outside =
    number !== undefined && (!steps || number < 1 || number > steps)
  const said =
    typed === ""
      ? undefined
      : number !== undefined
        ? outside
          ? target
            ? `There is no such step: ${count(steps ?? 0)} so far.`
            : `Turn ${ofTurn} is not on this page.`
          : "Enter goes to it."
        : found.error
          ? "The steps could not be searched."
          : !found.data
            ? "Searching…"
            : found.data.total === 0
              ? `No step of ${session ? `turn ${position}` : "this run"} called such a tool.`
              : `${count(found.data.total)} ${found.data.total === 1 ? "step" : "steps"} called it${found.data.next_from === null ? "" : `, the first ${count(found.data.steps.length)} here`}:`
  return (
    <form
      role="search"
      className="flex flex-none flex-col gap-1 border-t px-2 py-2"
      onSubmit={(e) => {
        e.preventDefault()
        if (number !== undefined && !outside)
          choose({ turn: session && target?.key, step: number - 1 })
      }}
      onKeyDown={(e) => {
        if (e.key !== "Escape" || text === "") return
        e.stopPropagation()
        setText("")
      }}
    >
      <Input
        id={FIND_STEP}
        value={text}
        onChange={(e) => setText(e.target.value)}
        aria-label={`Find a step ${session ? `of turn ${position}` : "of this run"}: its number or a tool`}
        placeholder={
          session
            ? `Find in turn ${position}: number or tool`
            : "Number or tool"
        }
        autoComplete="off"
      />
      <p
        role="status"
        className="px-1 text-xs text-muted-foreground empty:hidden"
      >
        {said}
      </p>
      {tool !== "" && found.data && found.data.steps.length > 0 && (
        <ul className="max-h-48 overflow-auto">
          {found.data.steps.flatMap((s) =>
            s.calls
              .filter((c) => c.name.toLowerCase().includes(tool.toLowerCase()))
              .map((c) => (
                <li key={`${s.step}/${c.call_id}`}>
                  <button
                    type="button"
                    onClick={() =>
                      choose({ turn: turnKey, step: s.step, call: c.call_id })
                    }
                    className="flex h-6 w-full min-w-0 items-center gap-1.5 rounded-sm px-1 text-left text-xs outline-none hover:bg-muted focus-visible:outline-2 focus-visible:outline-ring"
                  >
                    <span className="flex-none font-mono text-subtle-foreground">
                      {stepLabel(session ? position : undefined, s.step)}
                    </span>
                    <span className="flex-none font-mono">{c.name}</span>
                    <span className="min-w-0 truncate text-muted-foreground">
                      {argsLine(c)}
                    </span>
                  </button>
                </li>
              ))
          )}
        </ul>
      )}
    </form>
  )
}
