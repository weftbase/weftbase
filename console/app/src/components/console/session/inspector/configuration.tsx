import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"

import { CopyId } from "@/components/console/copy-id"
import { JsonView } from "@/components/console/json-view"
import { Facts, Inline, Muted } from "@/components/console/run/fold"
import { Badge } from "@/components/ui/badge"
import { q } from "@/lib/api/queries"
import { chosenBy, runPartsQuery } from "@/lib/api/run-parts"
import type { PosEvent, RunDetail } from "@/lib/api/types"
import { count, duration } from "@/lib/format"

type Obj = Record<string, unknown>
const obj = (v: unknown): Obj | undefined =>
  v && typeof v === "object" && !Array.isArray(v) ? (v as Obj) : undefined
const str = (v: unknown) => (typeof v === "string" && v ? v : undefined)
const list = (v: unknown): unknown[] => (Array.isArray(v) ? v : [])

const words = (k: string) =>
  k.replace(/_/g, " ").replace(/^./, (c) => c.toUpperCase())

/** settings: a manifest's settings as rows. */
const settings = (o: Obj | undefined) =>
  Object.entries(o ?? {}).map(
    ([k, v]) =>
      [
        words(k),
        v === null || v === undefined ? undefined : typeof v === "object" ? (
          <span className="font-mono">{JSON.stringify(v)}</span>
        ) : (
          String(v)
        ),
      ] as const
  )

/** RunConfiguration: what one run ran with: its version and how that was
 * chosen, its settings and tools, its ids and its records. */
export function RunConfiguration({ runId }: { runId: string }) {
  const run = useQuery(q.run(runId))
  if (run.error) return <Muted>The run could not be read.</Muted>
  if (!run.data) return <Muted>Loading…</Muted>
  return <Configuration run={run.data} />
}

function Configuration({ run }: { run: RunDetail }) {
  const manifest = useQuery({
    ...q.manifest(run.manifest_hash),
    enabled: !!run.manifest_hash && run.manifest_available !== false,
  })
  const agent = list(obj(manifest.data?.manifest)?.agents)
    .map(obj)
    .find((a) => a?.name === run.agent)
  const tools = list(agent?.tools)
    .map(obj)
    .filter((t) => t !== undefined)
  const subagents = list(agent?.subagents)
  const v = run.agent_version
  const parts = useQuery({
    ...runPartsQuery(run.id),
    enabled: run.resolved_via === "pin" && (run.chain?.runs.length ?? 0) > 1,
  }).data
  const meta = Object.entries(run.meta).filter(
    ([k]) => !k.startsWith("weftbase.")
  )
  return (
    <>
      <Facts
        rows={[
          [
            "Version",
            v ? (
              <span className="flex flex-wrap items-center gap-1.5">
                <span className="font-mono">v{v.number}</span>
                {(v.labels ?? []).map((l) => (
                  <Badge key={l} variant="secondary">
                    {l}
                  </Badge>
                ))}
                <CopyId id={v.id} label="version id" />
              </span>
            ) : (
              "none: the app ran it itself"
            ),
          ],
          ["Chosen by", (parts && chosenBy(parts, run.id)) ?? run.resolved_via],
          [
            "Manifest",
            run.manifest_drift
              ? "not the one its version was registered with"
              : undefined,
          ],
          ["Service", run.service],
          ["weft", run.weft_version],
          ...settings(obj(agent?.policy)),
          ...settings(obj(agent?.params)),
        ]}
      />
      {!agent && (
        <Muted>
          {manifest.isLoading
            ? "Loading its settings…"
            : "Its manifest is not stored, so its limits and settings cannot be shown."}
        </Muted>
      )}
      {agent && (
        <Inline label={`Tools it has · ${tools.length + subagents.length}`}>
          <ul className="flex flex-col gap-0.5 text-xs">
            {tools.map((t) => (
              <li key={String(t.name)}>
                <span className="font-mono">{String(t.name)}</span>{" "}
                <span className="text-muted-foreground">
                  {str(t.description)}
                  {t.approval === true || t.needs_approval === true
                    ? " (asks a person first)"
                    : ""}
                </span>
              </li>
            ))}
            {subagents.map((s, i) => (
              <li key={`agent-${i}`}>
                <span className="font-mono">
                  {str(obj(s)?.name) ?? str(s) ?? "an agent"}
                </span>{" "}
                <span className="text-muted-foreground">an agent</span>
              </li>
            ))}
            {tools.length + subagents.length === 0 && <li>None.</li>}
          </ul>
        </Inline>
      )}
      {meta.length > 0 && (
        <Inline label="What the app said about it">
          <Facts
            rows={meta.map(
              ([k, value]) =>
                [
                  k,
                  <span key={k} className="font-mono">
                    {value}
                  </span>,
                ] as const
            )}
          />
        </Inline>
      )}
      <Inline label="Ids and records">
        <Facts
          rows={[
            ["Run", <CopyId key="r" id={run.id} full label="run id" />],
            [
              "Trace",
              run.trace_id && (
                <span className="flex flex-wrap items-center gap-x-2">
                  <CopyId id={run.trace_id} full label="trace id" />
                  <Link
                    to="/traces/$traceId"
                    params={{ traceId: run.trace_id }}
                    className="underline underline-offset-2"
                  >
                    Open the whole trace
                  </Link>
                </span>
              ),
            ],
            [
              "Tenant",
              run.meta["weftbase.tenant_id"] && (
                <CopyId
                  id={run.meta["weftbase.tenant_id"]}
                  full
                  label="tenant id"
                />
              ),
            ],
            [
              "Manifest",
              run.manifest_hash && (
                <CopyId id={run.manifest_hash} label="manifest hash" />
              ),
            ],
            ["Fork of", run.forked_from],
          ]}
        />
        <Inline
          label={`${count(run.event_count)} run ${run.event_count === 1 ? "event" : "events"}`}
        >
          <Events run={run} />
        </Inline>
        <Inline label="The run as the server returns it">
          <JsonView value={run} depth={1} />
        </Inline>
      </Inline>
    </>
  )
}

/** Events is mounted when its line opens, so the read starts then. */
function Events({ run }: { run: RunDetail }) {
  const ev = useQuery(q.events(run.id))
  if (ev.error) return <Muted>The events could not be read.</Muted>
  if (!ev.data) return <Muted>Loading…</Muted>
  if (ev.data.events.length === 0)
    return <Muted>{ev.data.reason ?? "No events were recorded."}</Muted>
  const t0 = Date.parse(run.started)
  return (
    <ol className="max-h-96 overflow-auto rounded-input border font-mono text-xs leading-[18px]">
      {ev.data.events.map((e) => (
        <li
          key={e.pos}
          className="flex gap-3 border-b px-2 py-0.5 last:border-b-0"
        >
          <span
            className="w-16 flex-none text-right text-subtle-foreground tabular-nums"
            title={e.time}
          >
            +{duration(Math.max(0, Date.parse(e.time) - t0))}
          </span>
          <span className="flex-none">{e.event.type}</span>
          <span className="min-w-0 flex-1 truncate text-muted-foreground">
            {eventSummary(e)}
          </span>
        </li>
      ))}
    </ol>
  )
}

const SAID = ["name", "call_id", "index", "reason", "stopped_by", "error"]
const eventSummary = ({ event }: PosEvent) =>
  SAID.filter((k) => event[k] !== undefined && event[k] !== "")
    .map((k) => `${k}=${String(event[k])}`)
    .join(" ")
