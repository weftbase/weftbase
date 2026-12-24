import { useQuery } from "@tanstack/react-query"

import { ErrorState } from "@/components/console/empty-state"
import { JsonView } from "@/components/console/json-view"
import { Facts, Fold, Muted } from "@/components/console/run/fold"
import { Button } from "@/components/ui/button"
import { useMe } from "@/lib/actor"
import { entriesQuery, entryQuery } from "@/lib/api/entries"
import { count } from "@/lib/format"

import { SessionLink } from "../marker"
import { markFacts, recordText } from "../model"
import { useSession, useWorkspace } from "../workspace-context"
import { Frame } from "./frame"

/** InspectRecord: one record of the session, with every field of it. */
export function InspectRecord({ n }: { n: number }) {
  const session = useSession()
  const { choose } = useWorkspace()
  const me = useMe()
  const loaded = useQuery({ ...entriesQuery(session), enabled: false }).data
  const held = loaded?.entries.at(n)
  const one = useQuery({ ...entryQuery(session, n), enabled: !held })
  const m = held ?? one.data
  if (!m)
    return (
      <Frame title="Record" hint={count(n + 1)}>
        {one.error ? (
          <ErrorState error={one.error} what="The record" />
        ) : (
          <div className="p-3">
            <Muted>
              {one.data === null ? "There is no such record." : "Loading…"}
            </Muted>
          </div>
        )}
      </Frame>
    )
  const line = recordText(m, me)
  const { turn_key: turn } = m
  return (
    <Frame title={m.kind} mono hint={`record ${count(n + 1)}`}>
      <div className="flex flex-col items-start gap-2 border-b px-3 py-2.5 text-sm">
        <p className="max-w-full break-words">{line.text}</p>
        {line.kind === "other" && (
          <Muted>Its fields are shown as they were written.</Muted>
        )}
        {line.session && (
          <SessionLink
            session={{
              session_id: line.session,
              namespace: session.namespace,
            }}
          />
        )}
        {turn && (
          <Button
            size="sm"
            variant="secondary"
            onClick={() => choose({ turn })}
          >
            Show its turn
          </Button>
        )}
      </div>
      <Fold title="What it holds">
        <Facts
          rows={markFacts(m, me).map((f) => [f.label, f.value] as const)}
        />
      </Fold>
      <Fold title="As recorded" open={false}>
        <JsonView value={m} depth={2} />
      </Fold>
    </Frame>
  )
}
