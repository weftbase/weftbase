import { XIcon } from "lucide-react"

import { DetailBoundary } from "@/components/console/detail-boundary"
import { JsonView } from "@/components/console/json-view"
import type {
  TraceModel,
  TraceNode,
} from "@/components/console/trace-waterfall"
import { workOf } from "@/components/console/trace-waterfall/model"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { dateTime, duration, offset } from "@/lib/format"

import { Facts, Fold, Muted, Text } from "./run/fold"

interface SpanDetailProps {
  node: TraceNode
  model: TraceModel
  onClose: () => void
}

/** SpanDetail: one row of a raw trace: when it ran, its error, and its
 * span as stored. One it cannot draw says so in the detail; it never
 * takes the page down with it. */
export function SpanDetail(props: SpanDetailProps) {
  return (
    <DetailBoundary key={props.node.id} onClose={props.onClose}>
      <SpanDetailBody {...props} />
    </DetailBoundary>
  )
}

function SpanDetailBody({ node, model, onClose }: SpanDetailProps) {
  const s = node.span
  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden rounded-alert border bg-card">
      <div className="flex h-9 flex-none items-center gap-2 border-b pr-1.5 pl-3">
        <h2 className="min-w-0 truncate text-sm font-semibold">{node.label}</h2>
        {node.failed ? (
          <Badge variant="failed">Failed</Badge>
        ) : node.denied ? (
          <Badge variant="neutral">Refused</Badge>
        ) : (
          <Badge variant="succeeded">Done</Badge>
        )}
        <Button
          size="icon-sm"
          variant="ghost"
          className="ml-auto"
          aria-label="Close"
          onClick={onClose}
        >
          <XIcon />
        </Button>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto">
        {node.failed && (
          <Fold id="detail.error" title="Error">
            <Text mono tone="danger">
              {s?.status_message || "The span ended with an error."}
            </Text>
          </Fold>
        )}
        <Fold id="detail.timing" title="Time">
          <Facts
            rows={[
              ["Took", duration(workOf(node))],
              ["Started", dateTime(new Date(node.start).toISOString())],
              ["Into the trace", offset(node.start - model.t0)],
              ["Service", s?.service],
              ["Span kind", s?.kind],
              ["Note", node.note],
            ]}
          />
        </Fold>
        <Fold id="detail.raw" title="As recorded">
          {node.spans.length === 0 && <Muted>No span is stored for it.</Muted>}
          {node.spans.map((x) => (
            <JsonView key={x.span_id} value={x} depth={2} />
          ))}
        </Fold>
      </div>
    </div>
  )
}
