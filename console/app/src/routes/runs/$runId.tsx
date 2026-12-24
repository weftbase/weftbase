import { useQuery } from "@tanstack/react-query"
import { Navigate, createFileRoute } from "@tanstack/react-router"

import { RunWorkspace } from "@/components/console/session/run-workspace"
import { Unread } from "@/components/console/session/workspace"
import { isNotFound } from "@/lib/api/errors"
import { q } from "@/lib/api/queries"
import { placeOfRun } from "@/lib/run-place"
import { validateRun } from "@/lib/search"

// A run. One that is a turn of a session, or a part of one, is shown on
// the session's page; every link to a run stays good.
export const Route = createFileRoute("/runs/$runId")({
  validateSearch: validateRun,
  head: ({ params }) => ({
    meta: [{ title: `${params.runId.slice(-8)} · Runs · weftbase` }],
  }),
  component: RunPage,
})

function RunPage() {
  const { runId } = Route.useParams()
  const search = Route.useSearch()
  const run = useQuery({
    ...q.run(runId),
    retry: (n, e) => !isNotFound(e) && n < 2,
  })
  if (!run.data)
    return (
      <Unread
        what="The run"
        id={runId}
        error={run.error}
        onRetry={() => void run.refetch()}
      />
    )
  const place = placeOfRun(run.data, search)
  if (place) return <Navigate {...place} replace />
  // Another run is another page: what was open on the last is closed.
  return <RunWorkspace key={runId} id={runId} search={search} />
}
