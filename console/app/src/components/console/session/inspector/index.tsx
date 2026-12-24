import { useQuery } from "@tanstack/react-query"
import * as React from "react"

import { DetailBoundary } from "@/components/console/detail-boundary"
import { ErrorState } from "@/components/console/empty-state"
import { Muted } from "@/components/console/run/fold"
import { q } from "@/lib/api/queries"
import { revisionOf, runSteps, useSteps } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type {
  CallLine,
  FamilyNode,
  HeldCall,
  RunRow,
  StepLine,
} from "@/lib/api/types"

import type { TurnItem } from "../turn"
import { withArgs } from "../run-turn"
import { placeId, stepLabel, useWorkspace } from "../workspace-context"
import { InspectAgent } from "./agent"
import { InspectCall } from "./call"
import { Frame } from "./frame"
import { InspectRecord } from "./record"
import { InspectRun } from "./run"
import { InspectStep } from "./step"

/** Inspector: everything recorded of what is chosen. A call, a model
 * step, a run a call started, or a turn; with nothing chosen, `rest`. */
export function Inspector({
  item,
  rest,
  nodes = [],
}: {
  /** The turn that is chosen; the newest when none is. */
  item: TurnItem
  rest: React.ReactNode
  /** The agents that worked together. */
  nodes?: readonly FamilyNode[]
}) {
  const { chosen, choose, session } = useWorkspace()
  if (chosen.record !== undefined) return <InspectRecord n={chosen.record} />
  if (chosen.agent !== undefined) {
    const node = nodes.find((n) => n.id === chosen.agent)
    return node ? (
      <InspectAgent nodes={nodes} node={node} />
    ) : (
      <Frame title="Agent">
        <div className="p-3">
          <Muted>It is not among the agents that are read.</Muted>
        </div>
      </Frame>
    )
  }
  if (chosen.step === undefined && !chosen.turn && !chosen.run) return rest
  return (
    <DetailBoundary key={placeId(chosen)} onClose={() => choose(undefined)}>
      {chosen.run ? (
        <OfRun id={chosen.run} />
      ) : (
        <OfTurn item={item} position={session ? item.position : undefined} />
      )}
    </DetailBoundary>
  )
}

function OfTurn({ item, position }: { item: TurnItem; position?: number }) {
  const { stepsOf, chosen } = useWorkspace()
  const { turn } = item
  const of = React.useMemo(() => stepsOf(turn.key), [stepsOf, turn.key])
  if (chosen.step === undefined)
    return (
      <InspectRun
        title={`Turn ${item.position}`}
        of={of}
        status={turn.status}
        figures={turn}
        runId={turn.last_run_id ?? undefined}
        revision={item.revision}
      />
    )
  return (
    <OfStep
      of={of}
      revision={item.revision}
      position={position}
      waitsOf={(c, step) =>
        turn.waits.filter(
          (w) =>
            w.call_id === c.call_id &&
            // Without a step only the call that waits now is known.
            (w.step ?? (c.status === "waiting" ? step : undefined)) === step
        )
      }
    />
  )
}

function OfRun({ id }: { id: string }) {
  const { chosen } = useWorkspace()
  const row = useQuery(q.run(id))
  const of = React.useMemo(() => runSteps(id), [id])
  if (row.error)
    return (
      <Frame title="Run">
        <ErrorState error={row.error} what="The run" />
      </Frame>
    )
  if (!row.data) return <Reading />
  if (chosen.step === undefined)
    return (
      <InspectRun
        title={row.data.agent}
        of={of}
        status={row.data.status}
        figures={runFigures(row.data)}
        runId={id}
        revision={revisionOf(row.data)}
      />
    )
  return (
    <OfStep
      of={of}
      revision={revisionOf(row.data)}
      agent={row.data.agent}
      waitsOf={(c) => withArgs(c.waits, [row.data])}
    />
  )
}

const runFigures = (r: RunRow) => ({
  ...r,
  duration_ms: r.finished
    ? Date.parse(r.finished) - Date.parse(r.started)
    : null,
})

function OfStep({
  of,
  revision,
  position,
  agent,
  waitsOf,
}: {
  of: StepsOf
  revision: string
  position?: number
  /** The agent whose step it is, when it is not the page's. */
  agent?: string
  /** What was asked and decided about a call, with its arguments: the
   * line of the step has none. */
  waitsOf: (call: CallLine, step: number) => HeldCall[]
}) {
  const { chosen } = useWorkspace()
  const step = chosen.step ?? 0
  const steps = useSteps(of, { revision, want: step })
  const line = steps.data?.steps.find((s) => s.step === step)
  const label = stepLabel(position, step)
  if (!line)
    return steps.error ? (
      <Frame title={`Step ${label}`}>
        <ErrorState error={steps.error} what="The step" />
      </Frame>
    ) : steps.isFetching || !steps.data ? (
      <Reading />
    ) : (
      <Frame title={`Step ${label}`}>
        <div className="p-3">
          <Muted>
            There is no such step. {steps.data.total} are recorded so far.
          </Muted>
        </div>
      </Frame>
    )
  const call = line.calls.find((c) => c.call_id === chosen.call)
  const shared = { of, line, label, agent, revision: lineRevision(line) }
  if (chosen.call !== undefined && call)
    return <InspectCall {...shared} call={call} waits={waitsOf(call, step)} />
  return <InspectStep {...shared} />
}

/** What of a line says that its document may have changed. */
const lineRevision = (s: StepLine) =>
  [
    s.status,
    s.finished,
    ...s.calls.map((c) =>
      [c.status, c.finished, c.result_bytes, c.waits.length].join()
    ),
  ].join(" ")

const Reading = () => (
  <Frame title="">
    <div className="p-3">
      <Muted>Loading…</Muted>
    </div>
  </Frame>
)
