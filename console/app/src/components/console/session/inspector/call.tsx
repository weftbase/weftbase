import { useQuery } from "@tanstack/react-query"

import { JsonView } from "@/components/console/json-view"
import { Facts, Fold, Inline, Muted, Text } from "@/components/console/run/fold"
import { Value, parseJson } from "@/components/console/run/messages"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { useMe } from "@/lib/actor"
import { stepQuery, stepRequest } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type {
  CallLine,
  Catalog,
  HeldCall,
  StepDoc,
  StepLine,
  ToolEntry,
} from "@/lib/api/types"
import { bytes, dateTime, duration } from "@/lib/format"

import { CallIcon } from "../call-icon"
import { SessionLink } from "../marker"
import { callStories, heldMarker } from "../model"
import { CALL_STATE, outcomeOf, tookOf } from "../words"
import { useWorkspace } from "../workspace-context"
import { Decision } from "./decision"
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
  const me = useMe()
  const doc = useQuery(stepQuery(of, line.step, revision))
  const full = doc.data?.tool_calls.find((x) => x.call_id === c.call_id)
  const tool = toolEntry(doc.data, c.name)
  const args = full ? full.args : (parseJson(c.args ?? "") ?? c.args)
  const result = full?.result
  const decided = callStories(waits).filter(
    (s) => s[s.length - 1].state !== "waiting"
  )
  const bad = c.status === "error" || c.status === "denied"
  const child = c.child
  const started = line.started ? Date.parse(line.started) : undefined
  return (
    <Frame
      icon={<CallIcon call={c} />}
      title={c.name}
      mono
      hint={agent ? `${agent} ${label}` : label}
      state={<Badge variant={TONE[c.status]}>{CALL_STATE[c.status]}</Badge>}
    >
      {c.status === "waiting" ? (
        <Decision waits={waits} />
      ) : (
        <div className="flex flex-col gap-1 border-b px-3 py-2.5 text-sm">
          <p className="line-clamp-4 break-words">{outcomeOf(c)}</p>
          {c.status === "unknown" && <Muted>{UNKNOWN_NEXT}</Muted>}
        </div>
      )}
      {/* A decision shows them itself. */}
      {!(c.status === "waiting" && waits.some((w) => w.args !== undefined)) && (
        <Fold id="inspect.input" title="Input">
          {args === null || args === undefined ? (
            <Muted>The arguments were not recorded.</Muted>
          ) : (
            <Value value={args} depth={3} />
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
            {c.status === "waiting"
              ? "None yet: it runs once it is approved."
              : c.status === "running"
                ? "None yet: it is still running."
                : doc.isLoading
                  ? "Loading…"
                  : "No result was recorded."}
          </Muted>
        )}
      </Fold>
      {decided.map((s, i) => {
        const m = heldMarker(s, line.started ?? "", me)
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
        <AboutTool tool={tool} doc={doc.data} loading={doc.isLoading} />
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

const isCatalog = (v: unknown): v is Catalog =>
  !!v && typeof v === "object" && Array.isArray((v as Catalog).tools)

/** toolsOf: the tools the model was given at a step. */
export function toolsOf(doc: StepDoc | undefined): ToolEntry[] | undefined {
  const t = stepRequest(doc)?.tools
  return isCatalog(t) ? t.tools : undefined
}

const toolEntry = (doc: StepDoc | undefined, name: string) =>
  toolsOf(doc)?.find((t) => t.name === name)

function AboutTool({
  tool,
  doc,
  loading,
}: {
  tool: ToolEntry | undefined
  doc: StepDoc | undefined
  loading: boolean
}) {
  if (!tool)
    return (
      <Muted>
        {loading
          ? "Loading…"
          : doc && toolsOf(doc)
            ? "It was not among the tools the model was given at this step."
            : "The tools the model was given were not recorded."}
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
