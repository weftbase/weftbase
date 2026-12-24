import { useQuery, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import { isNotFound } from "@/lib/api/errors"
import { useOutboxState, useRunLive } from "@/lib/api/live"
import { q } from "@/lib/api/queries"
import {
  isQueued,
  partsRefetch,
  runPartsQuery,
  statusOf,
  stepParts,
} from "@/lib/api/run-parts"
import { useSteps } from "@/lib/api/steps"
import type { RunSearch } from "@/lib/search"

import { InspectRun } from "./inspector/run"
import { openCalls, turnMarkers } from "./model"
import type { Item } from "./model"
import { turnOfRun } from "./run-turn"
import { Unread, Workspace } from "./workspace"

/** How much of the message a run's row brings. */
const PREVIEW = 200
const NO_EARLIER = { read: () => {}, pending: false, failed: false }

/** RunWorkspace: the workspace of a run that is no turn of a session. */
export function RunWorkspace({
  id,
  search,
}: {
  id: string
  search: RunSearch
}) {
  const qc = useQueryClient()
  const outbox = useOutboxState()
  const query = useQuery({
    ...runPartsQuery(id),
    retry: (n, e) => !isNotFound(e) && n < 2,
    refetchInterval: (r) => partsRefetch(r.state.data, outbox),
  })
  const parts = query.data
  const last = parts?.at(-1)
  const status = parts && statusOf(parts)
  const going = status === "running" || status === "queued"

  // The run that moves is the newest part. While it waits, the one to
  // watch for is the run that will go on from it.
  const lastId = last?.id ?? id
  const stream = useRunLive(lastId, {
    enabled: !!parts && !isQueued(parts) && (going || status === "waiting"),
    keys: lastId === id ? [id] : [id, lastId],
  })
  // Its last records are written a moment after its row says it ended,
  // when the stream has closed: read again, twice.
  const wasGoing = React.useRef(false)
  React.useEffect(() => {
    const ended = wasGoing.current && !going
    wasGoing.current = going
    if (!ended) return
    const again = () => void qc.invalidateQueries({ queryKey: ["run", id] })
    const timers = [setTimeout(again, 1200), setTimeout(again, 4000)]
    return () => timers.forEach(clearTimeout)
  }, [going, qc, id])

  const at = React.useMemo(
    () => stepParts(parts ?? []),
    // The same places as long as the parts have the same steps.
    [parts?.map((r) => `${r.id} ${r.steps}`).join()]
  )
  const of = React.useMemo(
    () => ({ runs: at.length > 0 ? at : [{ id, before: 0 }] }),
    [at, id]
  )
  const revision = parts
    ? parts
        .map((r) => [r.status, r.steps, r.last_seen, r.settling].join())
        .join(" ")
    : ""
  const recorded = !!parts && !(parts.length === 1 && last?.ledger_only)
  const steps = useSteps(of, {
    revision,
    want: search.run ? undefined : search.step,
    enabled: recorded,
  })
  const issues = useQuery({ ...q.runIssues(of.runs), enabled: recorded })
  const family = useQuery({ ...q.runFamily(lastId), enabled: recorded })
  const first = parts?.[0]
  const cut = (first?.prompt_preview?.length ?? 0) >= PREVIEW
  const seen = useQuery({
    ...q.transcript(first?.id ?? "", first?.own_first_step ?? 0),
    enabled: cut,
  })
  const input = seen.data?.messages
    ?.find((m) => m.role === "user")
    ?.content.flatMap((c) => (c.type === "text" ? [c.text] : []))
    .join("\n")

  const read = steps.data
  const turn = React.useMemo(
    () => parts && turnOfRun(parts, read, input),
    [parts, read, input]
  )
  const items = React.useMemo<Item[]>(
    () =>
      turn
        ? [
            {
              type: "turn",
              key: turn.key,
              turn,
              position: 1,
              markers: turnMarkers(turn),
              open: openCalls(turn),
              // The page's head says why there is no answer.
              note: null,
              offPath: false,
              revision,
            },
          ]
        : [],
    [turn, revision]
  )
  const stepsOf = React.useCallback(() => of, [of])

  const { run, step, call, agent } = search
  const chosen = React.useMemo(
    // Without records there is nothing in it to choose.
    () => (recorded ? { run, step, call, agent } : {}),
    [recorded, run, step, call, agent]
  )

  if (!parts || !last || !turn)
    return (
      <Unread
        what="The run"
        id={id}
        error={query.error}
        onRetry={() => void query.refetch()}
      />
    )
  return (
    <Workspace
      id={id}
      title={turn.input.split("\n")[0] || last.agent}
      agent={last.agent}
      items={items}
      all={[turn]}
      earlier={NO_EARLIER}
      stepsOf={stepsOf}
      issues={{
        total: recorded ? issues.data?.total : 0,
        list: issues.data?.issues ?? [],
        failed: issues.isError,
      }}
      runs={parts}
      menuRun={() => ({
        ids: parts.map((r) => r.id),
        title: "This run",
        hasChildren: parts.some((r) => r.children.length > 0),
      })}
      stream={stream}
      view={search.view}
      chosen={chosen}
      family={family}
      rest={
        <InspectRun
          title="This run"
          of={of}
          status={turn.status}
          figures={turn}
          runId={last.id}
          revision={revision}
        />
      }
    />
  )
}
