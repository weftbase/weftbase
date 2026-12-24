import { createFileRoute } from "@tanstack/react-router"
import * as React from "react"

import { SessionWorkspace } from "@/components/console/session/session-workspace"
import type { SessionRef } from "@/lib/api/types"
import { validateSession } from "@/lib/search"

// A session. `?namespace=` is part of which session it is; what is
// chosen on the page is in the address too (lib/search.ts).
export const Route = createFileRoute("/sessions/$sessionId")({
  validateSearch: validateSession,
  head: ({ params }) => ({
    meta: [{ title: `${params.sessionId.slice(-8)} · Sessions · weftbase` }],
  }),
  component: SessionPage,
})

function SessionPage() {
  const { sessionId } = Route.useParams()
  const search = Route.useSearch()
  const { namespace } = search
  const session = React.useMemo<SessionRef>(
    () => ({ session_id: sessionId, namespace }),
    [sessionId, namespace]
  )
  // Another session is another page: nothing of the last one is kept.
  return (
    <SessionWorkspace
      key={JSON.stringify([namespace, sessionId])}
      session={session}
      search={search}
    />
  )
}
