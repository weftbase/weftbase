import { useQuery } from "@tanstack/react-query"
import { CircleCheckIcon, CircleXIcon, SparklesIcon } from "lucide-react"
import * as React from "react"

import { JsonView } from "@/components/console/json-view"
import { Facts, Fold, Inline, Muted, Text } from "@/components/console/run/fold"
import { Messages, newFrom } from "@/components/console/run/messages"
import { Badge } from "@/components/ui/badge"
import { q } from "@/lib/api/queries"
import {
  promptOf,
  stepQuery,
  stepRequest,
  stepRequestBadge,
  toolsOf,
  triedStepQuery,
} from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { Message, StepDoc, StepLine, Transcript } from "@/lib/api/types"
import {
  costNote,
  count,
  dateTime,
  duration,
  shortId,
  tokens,
} from "@/lib/format"
import { cn } from "@/lib/utils"

import { LongText } from "../long-text"
import { costFact, costWords } from "../model"
import { RecordedError } from "../recorded-error"
import { firstLine, stepTitle, triedBy } from "../words"
import { useWorkspace } from "../workspace-context"
import type { StepProps } from "./call"
import { RunConfiguration } from "./configuration"
import { Frame } from "./frame"
import { Logs } from "./logs"
import { Raw } from "./raw"

const STATE = {
  ok: ["succeeded", "Done"],
  error: ["failed", "Failed"],
  waiting: ["waiting", "Waits"],
  running: ["running", "Running"],
  unknown: ["neutral", "Not known"],
} as const satisfies Record<StepLine["status"], readonly [string, string]>

/** InspectStep: one model step: the attempts it took, what the model
 * wrote and what it had seen, and what it cost. */
export function InspectStep({ of, line, label, agent, revision }: StepProps) {
  const doc = useQuery(stepQuery(of, line.step, revision))
  const d = doc.data
  const [tone, word] = STATE[line.status]
  const attempts = d?.attempts ?? []
  const used = line.usage.input_tokens + line.usage.output_tokens
  const end = line.finished ? Date.parse(line.finished) : Infinity
  return (
    <Frame
      icon={
        <SparklesIcon
          aria-hidden
          className="size-3.5 flex-none text-subtle-foreground"
        />
      }
      title={`Step ${label}`}
      hint={agent}
      state={<Badge variant={tone}>{word}</Badge>}
    >
      <Sentence line={line} read={d?.messages_in.count} />
      {line.restarts.length > 0 && (
        <Fold title="Runs that tried it">
          <p className="text-sm">{triedBy(line, label)}.</p>
          <Muted>Why is not recorded. The page shows the last one.</Muted>
          {(d?.turn?.attempts ?? line.restarts)
            .slice(0, line.restarts.length)
            .map((id, i) => (
              <Inline key={id} label={`Run ${i + 1} · ${shortId(id)}`}>
                <Tried of={of} step={line.step} attempt={i + 1} />
              </Inline>
            ))}
        </Fold>
      )}
      {(line.tries > 1 || line.status === "error") && (
        <Fold
          id="inspect.attempts"
          title="Attempts"
          hint={attempts.length > 0 ? count(attempts.length) : undefined}
        >
          {doc.isLoading ? (
            <Muted>Loading…</Muted>
          ) : attempts.length > 0 ? (
            <Attempts attempts={attempts} requested={line.model.requested} />
          ) : line.error ? (
            <div className="text-sm text-danger-foreground">
              <RecordedError error={line.error} />
            </div>
          ) : (
            <Muted>No reason is recorded.</Muted>
          )}
        </Fold>
      )}
      <Fold id="inspect.wrote" title="What it wrote">
        {line.text ? (
          <LongText text={line.text} />
        ) : (
          <Muted>
            {line.text === null
              ? "It was not recorded."
              : line.calls.length > 0
                ? "No text, only calls."
                : line.status === "running"
                  ? "Nothing yet."
                  : "No text."}
          </Muted>
        )}
        {line.status !== "running" && (
          <Inline
            label={
              line.text_bytes > 4096
                ? "All of it, as recorded"
                : "As recorded, with its reasoning"
            }
          >
            <Reply runId={line.run_id} step={d?.step} />
          </Inline>
        )}
      </Fold>
      <Fold
        id="inspect.saw"
        title="What the model saw"
        hint={
          d
            ? `${count(d.messages_in.count)} ${d.messages_in.count === 1 ? "message" : "messages"}`
            : undefined
        }
        open={false}
      >
        {d ? (
          <Seen of={of} line={line} doc={d} />
        ) : (
          <Muted>{doc.error ? "This could not be read." : "Loading…"}</Muted>
        )}
      </Fold>
      <Fold
        id="inspect.usage"
        title="Time, tokens and cost"
        hint={
          used > 0 ? `${tokens(used)} tokens · ${costWords(line)}` : undefined
        }
      >
        <Facts
          rows={[
            ["Started", line.started ? dateTime(line.started) : undefined],
            [
              "Model took",
              line.latency_ms === null ? undefined : duration(line.latency_ms),
            ],
            ["First word after", d?.ttft_ms && duration(d.ttft_ms)],
            [
              "Tokens",
              used > 0 &&
                `${tokens(line.usage.input_tokens)} in, ${tokens(line.usage.output_tokens)} out`,
            ],
            [
              "Read from cache",
              line.usage.cached_input_tokens &&
                tokens(line.usage.cached_input_tokens),
            ],
            [
              "Written to cache",
              line.usage.cache_write_tokens &&
                tokens(line.usage.cache_write_tokens),
            ],
            [
              "Reasoning tokens",
              line.usage.reasoning_tokens &&
                tokens(line.usage.reasoning_tokens),
            ],
            ["Cost", used > 0 && costFact(line)],
            ["About the cost", used > 0 && costNote(line)],
            ["Ended because", d?.reason?.replace(/_/g, " ")],
          ]}
        />
      </Fold>
      <Fold
        id="inspect.version"
        title="Version and configuration"
        hint={line.agent_version ? `v${line.agent_version.number}` : undefined}
        open={false}
      >
        <Facts
          rows={[
            ["Model", modelWords(line)],
            [
              "Settings",
              settingsOf(d) && (
                <span className="font-mono">{settingsOf(d)}</span>
              ),
            ],
          ]}
        />
        <RunConfiguration runId={line.run_id} />
      </Fold>
      <Fold title="App logs" open={false}>
        <Logs
          runs={[line.run_id, ...line.restarts]}
          only={(l) => {
            const at = Date.parse(l.time)
            return (
              at >= Date.parse(line.started ?? "") &&
              at <= Math.max(end, ...line.calls.map(endOf))
            )
          }}
          moved={revision}
        />
      </Fold>
      <Raw of={of} line={line} doc={d} />
    </Frame>
  )
}

/** Tried: what an earlier run that began the step got to. */
function Tried({
  of,
  step,
  attempt,
}: {
  of: StepsOf
  step: number
  attempt: number
}) {
  const { data: d, error } = useQuery(triedStepQuery(of, step, attempt))
  if (error) return <Muted>It could not be read.</Muted>
  if (!d) return <Muted>Loading…</Muted>
  return (
    <>
      <Facts
        rows={[
          ["Run", <span className="font-mono">{d.run_id}</span>],
          ["Started", d.started ? dateTime(d.started) : "not recorded"],
          ["Ended", d.finished ? dateTime(d.finished) : "not recorded"],
        ]}
      />
      {d.attempts.length > 0 && (
        <Attempts attempts={d.attempts} requested={d.model.requested} />
      )}
      {d.tool_calls.length === 0 ? (
        <Muted>It asked for no call, as far as its records say.</Muted>
      ) : (
        <ul className="flex flex-col gap-1 text-xs">
          {d.tool_calls.map((c) => (
            <li key={c.call_id} className="min-w-0 break-words">
              <span className="font-mono font-medium">{c.name}</span>:{" "}
              {c.result
                ? (firstLine(c.result.content) ?? "an empty result")
                : "No record of how it ended. It may have happened."}
            </li>
          ))}
        </ul>
      )}
    </>
  )
}

const endOf = (c: { finished: string | null }) =>
  c.finished ? Date.parse(c.finished) : Infinity

const modelWords = ({ model: m }: StepLine) =>
  m.answered && m.answered !== m.requested
    ? `${m.requested}, answered by ${m.answered}`
    : m.requested

const settingsOf = (d: StepDoc | undefined) => {
  const params = stepRequest(d)?.body.params
  return params && Object.keys(params).length > 0
    ? JSON.stringify(params)
    : undefined
}

function Sentence({ line, read }: { line: StepLine; read?: number }) {
  const { chosen, choose } = useWorkspace()
  return (
    <p className="border-b px-3 py-2.5 text-sm">
      {read !== undefined &&
        `The model read ${count(read)} ${read === 1 ? "message" : "messages"}. `}
      {line.calls.length === 0 ? (
        <>{stepTitle(line)}.</>
      ) : (
        <>
          It asked for{" "}
          {line.calls.map((c, i) => (
            <React.Fragment key={c.call_id}>
              {i > 0 && ", "}
              <button
                type="button"
                onClick={() => choose({ ...chosen, call: c.call_id })}
                className="rounded-sm font-mono text-xs underline underline-offset-2 outline-none focus-visible:outline-2 focus-visible:outline-ring"
              >
                {c.name}
              </button>
            </React.Fragment>
          ))}
          .
        </>
      )}
    </p>
  )
}

function Attempts({
  attempts,
  requested,
}: {
  attempts: StepDoc["attempts"]
  requested: string
}) {
  return (
    <ol className="flex flex-col gap-1.5">
      {attempts.map((a) => {
        const ok = a.outcome === "ok"
        const took =
          a.started && a.finished
            ? duration(Date.parse(a.finished) - Date.parse(a.started))
            : undefined
        return (
          <li
            key={a.attempt}
            className="flex min-w-0 flex-col gap-0.5 rounded-input border px-2 py-1.5 text-xs"
          >
            <span className="flex min-w-0 items-center gap-1.5">
              {ok ? (
                <CircleCheckIcon
                  aria-hidden
                  className="size-3.5 flex-none text-success-foreground"
                />
              ) : (
                <CircleXIcon
                  aria-hidden
                  className="size-3.5 flex-none text-danger-foreground"
                />
              )}
              <span className="flex-none font-medium">Attempt {a.attempt}</span>
              <span className="min-w-0 truncate font-mono text-muted-foreground">
                {a.model}
              </span>
              {a.model !== requested && (
                <span className="flex-none text-muted-foreground">
                  another model
                </span>
              )}
              <span className="ml-auto flex-none font-mono text-subtle-foreground tabular-nums">
                {took}
              </span>
            </span>
            <span
              className={cn(
                "pl-5 break-words",
                ok ? "text-muted-foreground" : "text-danger-foreground"
              )}
            >
              {ok ? (
                "It answered."
              ) : (
                <>
                  {a.http_status !== undefined &&
                    !a.error?.startsWith(String(a.http_status)) && (
                      <b className="font-semibold">HTTP {a.http_status} </b>
                    )}
                  {a.error ??
                    a.error_type?.replace(/_/g, " ") ??
                    "No reason is recorded."}
                </>
              )}
            </span>
            {a.wait_ms !== undefined && a.wait_ms > 0 && (
              <span className="pl-5 text-muted-foreground">
                Then a pause of {duration(a.wait_ms)}.
              </span>
            )}
          </li>
        )
      })}
    </ol>
  )
}

const replyOf = (t: Transcript, step: number): Message | undefined =>
  t.batches
    .filter((b) => b.step === step && !b.input)
    .flatMap((b) => b.messages ?? [])
    .find((m) => m.role === "assistant")

/** Reply reads the run's messages when its line is opened. */
function Reply({ runId, step }: { runId: string; step?: number }) {
  const all = useQuery({
    ...q.transcript(runId, step),
    enabled: step !== undefined,
  })
  if (all.error) return <Muted>The messages could not be read.</Muted>
  if (!all.data || step === undefined) return <Muted>Loading…</Muted>
  const reply = replyOf(all.data, step)
  if (!reply)
    return <Muted>{all.data.reason ?? "What it wrote was not recorded."}</Muted>
  return <Messages messages={[reply]} />
}

/** Seen: what went to the model: the prompt, the messages and the tools,
 * and which of them changed since the step before. */
function Seen({
  of,
  line,
  doc,
}: {
  of: StepsOf
  line: StepLine
  doc: StepDoc
}) {
  const seen = useQuery(q.transcript(line.run_id, doc.step))
  const before = useQuery({
    ...stepQuery(of, line.step - 1),
    enabled: line.step > 0,
  })
  const req = stepRequest(doc)
  const was = stepRequest(before.data)
  const missing = stepRequestBadge(doc)
  const prompt = promptOf(doc)
  const tools = toolsOf(doc)
  const messages = seen.data?.messages ?? []
  const promptChanged = !!req && !!was && req.system_hash !== was.system_hash
  const toolsChanged = !!req && !!was && req.catalog_hash !== was.catalog_hash
  return (
    <>
      {missing && (
        <Muted>
          The request was not recorded
          {missing.reason ? `: ${missing.reason}` : ""}.
        </Muted>
      )}
      {req && was && (
        <Muted>
          {promptChanged && toolsChanged
            ? "The prompt and the tools changed since the step before."
            : promptChanged
              ? "The prompt changed since the step before."
              : toolsChanged
                ? "The tools changed since the step before."
                : "The same prompt and tools as the step before."}
        </Muted>
      )}
      {prompt !== undefined && (
        <Inline label="Prompt">
          <Text>{prompt || "(empty)"}</Text>
        </Inline>
      )}
      {promptChanged && (
        <Inline label="Prompt of the step before">
          <Text>{promptOf(before.data) ?? "It was not recorded."}</Text>
        </Inline>
      )}
      {tools && (
        <Inline label={`Tools · ${tools.length}`}>
          <ul className="flex flex-col gap-1">
            {tools.map((t) => (
              <li key={t.name}>
                <Inline
                  label={
                    <>
                      <span className="font-mono font-medium text-foreground">
                        {t.name}
                      </span>{" "}
                      {t.description}
                    </>
                  }
                >
                  <JsonView value={t.schema} depth={3} />
                </Inline>
              </li>
            ))}
          </ul>
        </Inline>
      )}
      {toolsChanged && (
        <Inline label="Tools of the step before">
          <p className="font-mono text-xs">
            {toolsOf(before.data)
              ?.map((t) => t.name)
              .join(", ") ?? "They were not recorded."}
          </p>
        </Inline>
      )}
      {seen.isLoading ? (
        <Muted>Loading the messages…</Muted>
      ) : seen.error ? (
        <Muted>The messages could not be read.</Muted>
      ) : messages.length === 0 ? (
        <Muted>
          {seen.data?.reason ?? "No messages were recorded for this step."}
        </Muted>
      ) : (
        <Messages messages={messages} fold={newFrom(messages)} />
      )}
    </>
  )
}
