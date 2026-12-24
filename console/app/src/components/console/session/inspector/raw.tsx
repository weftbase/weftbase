import { useQuery } from "@tanstack/react-query"
import * as React from "react"

import { JsonView } from "@/components/console/json-view"
import { Fold, Inline, Muted } from "@/components/console/run/fold"
import { stepRequest, stepSpansQuery } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { StepDoc, StepLine } from "@/lib/api/types"

/** Raw: the records behind a step or one of its calls, as stored. */
export function Raw({
  of,
  line,
  callId,
  doc,
}: {
  of: StepsOf
  line: StepLine
  /** Only this call's. */
  callId?: string
  doc: StepDoc | undefined
}) {
  const request = callId === undefined ? stepRequest(doc) : undefined
  const events = doc?.events.filter(
    ({ event: e }) =>
      callId === undefined || e.id === callId || e.call_id === callId
  )
  return (
    <Fold title="Raw records" open={false}>
      {request && (
        <Inline label="The request as recorded">
          <JsonView value={request.body} depth={2} />
        </Inline>
      )}
      {request?.raw !== null && request?.raw !== undefined ? (
        <Inline label="The HTTP request and response">
          <JsonView value={request.raw} depth={1} />
        </Inline>
      ) : (
        request?.raw_reason && (
          <Muted>
            The HTTP bodies were not captured: {request.raw_reason}.
          </Muted>
        )
      )}
      <Inline label="Spans">
        <Spans of={of} step={line.step} callId={callId} />
      </Inline>
      {events && events.length > 0 ? (
        <Inline label={`Run events · ${events.length}`}>
          <JsonView value={events} depth={2} />
        </Inline>
      ) : (
        doc && <Muted>No run events were recorded.</Muted>
      )}
    </Fold>
  )
}

/** Spans is mounted when its line opens, so the read starts then. */
function Spans({
  of,
  step,
  callId,
}: {
  of: StepsOf
  step: number
  callId?: string
}) {
  const page = useQuery(stepSpansQuery(of, step))
  if (page.error) return <Muted>The spans could not be read.</Muted>
  if (!page.data) return <Muted>Loading…</Muted>
  const spans = (page.data.spans ?? []).filter(
    (s) => callId === undefined || s.attrs["gen_ai.tool.call.id"] === callId
  )
  if (spans.length === 0) return <Muted>No span was recorded.</Muted>
  return spans.map((s) => (
    <React.Fragment key={s.span_id}>
      <span className="font-mono text-xs text-muted-foreground">{s.name}</span>
      <JsonView value={s} depth={2} />
    </React.Fragment>
  ))
}
