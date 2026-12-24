import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"

import { Facts, Fold, Muted } from "@/components/console/run/fold"
import { StatusBadge } from "@/components/console/status"
import { q } from "@/lib/api/queries"
import { useSteps } from "@/lib/api/steps"
import type { StepsOf } from "@/lib/api/steps"
import type { RunDetail, StepLine, TurnRow } from "@/lib/api/types"
import {
  costNote,
  count,
  dateTime,
  duration,
  tokens,
  tokensOf,
} from "@/lib/format"
import type { CostLike } from "@/lib/format"
import { cn } from "@/lib/utils"

import { costFact } from "../model"
import { RecordedError } from "../recorded-error"
import { useWorkspace } from "../workspace-context"
import { RunConfiguration } from "./configuration"
import { Frame } from "./frame"
import { Logs } from "./logs"

type Figures = Pick<
  TurnRow,
  "started" | "finished" | "steps" | "usage" | "duration_ms"
> &
  Partial<Pick<TurnRow, "waited_ms" | "err" | "stopped_by">> &
  CostLike

/** InspectRun: a whole turn, or a whole run a call started. */
export function InspectRun({
  title,
  of,
  status,
  figures: f,
  runId,
  revision,
}: {
  title: string
  of: StepsOf
  status: TurnRow["status"]
  figures: Figures
  /** Its newest run; absent: it has none. */
  runId?: string
  revision: string
}) {
  const { session, chosen, choose } = useWorkspace()
  const steps = useSteps(of, { revision, enabled: runId !== undefined })
  const run = useQuery({ ...q.run(runId ?? ""), enabled: !!runId })
  const lines = steps.data?.steps ?? []
  const used = f.usage.input_tokens + f.usage.output_tokens
  return (
    <Frame
      title={title}
      hint={chosen.run ? "started by a call" : undefined}
      state={<StatusBadge state={status} session={!!session && !chosen.run} />}
    >
      {f.err && (
        <div
          className={cn(
            "border-b px-3 py-2.5 text-sm",
            status === "failed" && "text-danger-foreground"
          )}
        >
          <RecordedError error={f.err} />
        </div>
      )}
      <Fold title="Figures">
        <Facts
          rows={[
            ["Started", dateTime(f.started)],
            ["Ended", f.finished ? dateTime(f.finished) : undefined],
            [
              "At work",
              f.duration_ms === null ? undefined : duration(f.duration_ms),
            ],
            ["Waited", f.waited_ms ? duration(f.waited_ms) : undefined],
            ["Steps", count(steps.data?.total ?? f.steps)],
            [
              "Tokens",
              used > 0 &&
                `${tokensOf(f.usage.input_tokens, f)} in, ${tokens(f.usage.output_tokens)} out`,
            ],
            ["Cost", used > 0 && costFact(f)],
            ["About the cost", used > 0 && costNote(f)],
            ["Ended by", f.stopped_by?.replace(/_/g, " ")],
            [
              "Started by",
              run.data?.caller_run_id && (
                <Link
                  to="/runs/$runId"
                  params={{ runId: run.data.caller_run_id }}
                  className="underline underline-offset-2"
                >
                  a call of another run
                </Link>
              ),
            ],
          ]}
        />
      </Fold>
      {runId && run.data && (
        <>
          {run.data.compactions.length > 0 && (
            <Fold title="Compactions" hint={count(run.data.compactions.length)}>
              {run.data.compactions.map((c, i) => (
                <Facts
                  key={i}
                  rows={[
                    ["Messages replaced", count(c.replaced)],
                    [
                      "Tokens before",
                      c.tokens_before && tokens(c.tokens_before),
                    ],
                    ["Tokens after", c.tokens_after && tokens(c.tokens_after)],
                    ["Reason", c.reason],
                  ]}
                />
              ))}
              <Muted>What they removed is not reported by weft.</Muted>
            </Fold>
          )}
          <Fold
            id="inspect.version"
            title="Version and configuration"
            hint={
              run.data.agent_version
                ? `v${run.data.agent_version.number}`
                : undefined
            }
            open={false}
          >
            <RunConfiguration runId={runId} />
          </Fold>
          <Fold
            title="App logs"
            hint={
              logWords(run.data, runsOf(lines, runId).length > 1) ||
              (steps.data && lines.length < steps.data.total
                ? "of the steps that are loaded"
                : undefined)
            }
            open={false}
          >
            <Logs
              runs={runsOf(lines, runId)}
              moved={revision}
              onStep={(l) => {
                const at = stepAt(lines, l)
                return at === undefined
                  ? undefined
                  : () =>
                      choose({ turn: chosen.turn, run: chosen.run, step: at })
              }}
            />
          </Fold>
        </>
      )}
    </Frame>
  )
}

/** Every run that took part in the steps, or was started by a call. */
const runsOf = (lines: readonly StepLine[], last: string) => [
  ...new Set([
    ...lines.flatMap((s) => [
      ...s.restarts,
      s.run_id,
      ...s.calls.flatMap((c) => (c.child?.run_id ? [c.child.run_id] : [])),
    ]),
    last,
  ]),
]

/** stepAt: the step a line was written in: the last one of its run that
 * had begun, or the one whose call started its run. */
function stepAt(
  lines: readonly StepLine[],
  l: { run_id: string; time: string }
): number | undefined {
  const at = Date.parse(l.time)
  return lines.findLast(
    (s) =>
      s.calls.some((c) => c.child?.run_id === l.run_id) ||
      (s.run_id === l.run_id && !!s.started && Date.parse(s.started) <= at)
  )?.step
}

/** logWords: how many of its log lines the app itself called an error or a
 * warning; of several runs only the newest is counted. */
function logWords(
  run: Pick<RunDetail, "log_error" | "log_warn" | "logs_capped">,
  several: boolean
): string {
  const words = (n: number | undefined, one: string) =>
    n
      ? `${count(n)}${run.logs_capped ? "+" : ""} ${one}${n > 1 ? "s" : ""}`
      : ""
  const said = [words(run.log_error, "error"), words(run.log_warn, "warning")]
    .filter(Boolean)
    .join(", ")
  return said && several ? `${said} in its newest run` : said
}
