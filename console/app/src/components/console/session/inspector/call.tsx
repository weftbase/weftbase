import { useQuery } from "@tanstack/react-query"
import * as React from "react"

import { Elsewhere } from "@/components/console/approval/app-card"
import { DecisionCard } from "@/components/console/approval/card"
import { TimeLeft } from "@/components/console/approval/time-left"
import { JsonView } from "@/components/console/json-view"
import { Facts, Fold, Inline, Muted, Text } from "@/components/console/run/fold"
import { Value, parseJson } from "@/components/console/run/messages"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { stepQuery, toolsOf } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type {
  CallLine,
  HeldCall,
  StepDoc,
  StepLine,
  ToolEntry,
} from "@/lib/api/types"
import { bytes, dateTime, duration } from "@/lib/format"

import { CallIcon } from "../call-icon"
import { SessionLink } from "../marker"
import { callStories, heldMarker, openCalls } from "../model"
import type { OpenCall } from "../model"
import { callState, outcomeOf, tookOf } from "../words"
import { useWorkspace } from "../workspace-context"
import { Frame } from "./frame"
import { Logs } from "./logs"
import { Raw } from "./raw"

const TONE = {
  ok: "succeeded",
  error: "failed",
  denied: "neutral",
  waiting: "waiting",
  running: "running",
  unknown: "neutral",
} as const satisfies Record<CallLine["status"], string>

/** What a person may do about a call whose end no record holds. */
const UNKNOWN_NEXT =
  "Look in the system the tool writes to before you do it again."

export interface StepProps {
  of: StepsOf
  line: StepLine
  label: string
  /** The agent whose step it is, when it is not the page's. */
  agent?: string
  revision: string
}

/** InspectCall: one call: the decision it waits for, what came of it,
 * what went in and what came out, and what the tool says it does. */
export function InspectCall({
  of,
  line,
  label,
  agent,
  revision,
  call: c,
  waits,
}: StepProps & {
  call: CallLine
  /** What was asked and decided about it. */
  waits: HeldCall[]
}) {
  const { session, chosen, choose } = useWorkspace()
  const doc = useQuery(stepQuery(of, line.step, revision))
  const full = doc.data?.tool_calls.find((x) => x.call_id === c.call_id)
  const tool = toolEntry(doc.data, c.name)
  const args = full ? full.args : (parseJson(c.args ?? "") ?? c.args)
  const result = full?.result
  const open = openCalls({ waits })
  // The card stays when its call is decided: it says what came of it.
  const [card, setCard] = React.useState<OpenCall>()
  const here = open.find((o) => o.decide)
  if (here && !card) setCard(here)
  const decided = callStories(waits).filter((s) => {
    const last = s[s.length - 1]
    return (
      last.state !== "waiting" &&
      (!card || last.approval_id !== card.decide?.id)
    )
  })
  const bad = c.status === "error" || c.status === "denied"
  const child = c.child
  const started = line.started ? Date.parse(line.started) : undefined
  return (
    <Frame
      icon={<CallIcon call={c} />}
      title={c.name}
      mono
      hint={agent ? `${agent} ${label}` : label}
      state={<Badge variant={TONE[c.status]}>{callState(c)}</Badge>}
    >
      {card?.decide ? (
        <DecisionCard
          key={card.decide.id}
          id={card.decide.id}
          known={card.decide}
          variant="inspector"
        />
      ) : c.status === "waiting" ? (
        <WaitsElsewhere open={open} />
      ) : (
        <div className="flex flex-col gap-1 border-b px-3 py-2.5 text-sm">
          <p className="line-clamp-4 break-words">{outcomeOf(c)}</p>
          {c.status === "unknown" && <Muted>{UNKNOWN_NEXT}</Muted>}
        </div>
      )}
      {/* The card shows them itself. */}
      {!card && (
        <Fold id="inspect.input" title="Input">
          {args === null || args === undefined ? (
            <Muted>The arguments were not recorded.</Muted>
          ) : (
            <Value value={args} depth={3} args />
          )}
          {!full && c.args_bytes > 2048 && (
            <Muted>
              {doc.error
                ? "Only the beginning could be read."
                : "The beginning; the rest is being read…"}
            </Muted>
          )}
        </Fold>
      )}
      <Fold
        id="inspect.output"
        title={bad ? "Error" : "Output"}
        hint={
          result
            ? bytes(result.bytes) + (result.truncated ? ", cut" : "")
            : undefined
        }
      >
        {result ? (
          bad ? (
            <Text mono tone="danger">
              {result.content || "The error has no text."}
            </Text>
          ) : (
            <Value value={result.content} depth={3} />
          )
        ) : (
          <Muted>
            {c.status === "waiting" ? (
              "None yet: it runs once it is approved."
            ) : c.status === "running" ? (
              "None yet: it is still running."
            ) : doc.data ? (
              "No result was recorded."
            ) : doc.error ? (
              <Unread again={() => void doc.refetch()} />
            ) : (
              "Loading…"
            )}
          </Muted>
        )}
        {result?.truncated && (
          <Muted>
            This is not the whole result: it was cut, at the agent&apos;s limit
            or on its way here.
          </Muted>
        )}
      </Fold>
      {decided.map((s, i) => {
        const m = heldMarker(s, line.started ?? "")
        return (
          <Fold key={i} title="Decision">
            <p className="text-sm">{m.text}</p>
            <Facts rows={m.facts.map((f) => [f.label, f.value] as const)} />
          </Fold>
        )
      })}
      {child && (
        <Fold title="The agent it started" hint={child.agent}>
          {child.session_id ? (
            <SessionLink
              session={{
                session_id: child.session_id,
                namespace: child.namespace ?? session?.namespace,
              }}
            />
          ) : (
            <Button
              size="sm"
              variant="secondary"
              className="w-fit"
              onClick={() => choose({ turn: chosen.turn, run: child.run_id })}
            >
              Show its steps
            </Button>
          )}
        </Fold>
      )}
      <Fold id="inspect.tool" title="What the tool says it does" open={false}>
        <AboutTool
          tool={tool}
          doc={doc.data}
          again={doc.error ? () => void doc.refetch() : undefined}
        />
      </Fold>
      <Fold id="inspect.time" title="Time" hint={tookOf(c)} open={false}>
        <Facts
          rows={[
            [
              "Started",
              c.started ? dateTime(c.started) : "no record that it started",
            ],
            [
              "After the step began",
              c.started && started !== undefined
                ? duration(Math.max(0, Date.parse(c.started) - started))
                : undefined,
            ],
            [
              "Ended",
              c.finished
                ? dateTime(c.finished)
                : c.status === "running" || c.status === "waiting"
                  ? undefined
                  : "no record of an end",
            ],
            ["Took", tookOf(c)],
          ]}
        />
      </Fold>
      <Fold title="App logs" open={false}>
        <Logs
          runs={[line.run_id, ...(child?.run_id ? [child.run_id] : [])]}
          only={(l) =>
            l.run_id === child?.run_id || l.span_id === full?.span?.id
          }
          moved={revision}
        />
      </Fold>
      <Raw of={of} line={line} callId={c.call_id} doc={doc.data} />
    </Frame>
  )
}

/** WaitsElsewhere: a call only the app of the session can answer. */
function WaitsElsewhere({ open }: { open: OpenCall[] }) {
  if (open.length === 0)
    return (
      <div className="border-b px-3 py-2.5">
        <Muted>It waits for a decision that is not recorded.</Muted>
      </div>
    )
  return open.map((o) => (
    <section
      key={o.key}
      aria-label="Waits for a decision"
      className="flex flex-col gap-2 border-b bg-surface px-3 py-2.5"
    >
      <TimeLeft expires={o.call.expires_at} />
      <Elsewhere call={o} where="its app" />
      {o.call.revision_of && <Muted>{o.noArgs}</Muted>}
      <Facts
        rows={[
          ["Needs", o.approvers],
          ["Expires", o.expires],
        ]}
      />
    </section>
  ))
}

/** Unread is said where the step's own read failed: not that nothing was
 * recorded, which nobody knows then. */
function Unread({ again }: { again: () => void }) {
  return (
    <span className="flex flex-wrap items-center gap-2">
      This could not be read.
      <Button size="sm" variant="secondary" onClick={again}>
        Try again
      </Button>
    </span>
  )
}

const toolEntry = (doc: StepDoc | undefined, name: string) =>
  toolsOf(doc)?.find((t) => t.name === name)

function AboutTool({
  tool,
  doc,
  again,
}: {
  tool: ToolEntry | undefined
  doc: StepDoc | undefined
  /** Reads it again; absent while it is read or was. */
  again?: () => void
}) {
  if (!tool)
    return (
      <Muted>
        {!doc ? (
          again ? (
            <Unread again={again} />
          ) : (
            "Loading…"
          )
        ) : toolsOf(doc) ? (
          "It was not among the tools the model was given at this step."
        ) : (
          "The tools the model was given were not recorded."
        )}
      </Muted>
    )
  return (
    <>
      <p className="text-sm">{tool.description || "It has no description."}</p>
      <Facts
        rows={[
          ["Asks a person first", tool.approval ? "yes" : "no"],
          [
            "Time limit",
            tool.timeout_ms ? duration(tool.timeout_ms) : undefined,
          ],
          [
            "Largest result",
            tool.max_result_bytes ? bytes(tool.max_result_bytes) : undefined,
          ],
          ["Comes from", tool.source],
        ]}
      />
      <Inline label="Its arguments">
        <JsonView value={tool.schema} depth={3} />
      </Inline>
    </>
  )
}
