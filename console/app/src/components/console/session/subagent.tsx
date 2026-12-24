import { useQuery } from "@tanstack/react-query"
import * as React from "react"

import { useSessionLive } from "@/lib/api/live"
import { q } from "@/lib/api/queries"
import type { CallLine, SessionRef } from "@/lib/api/types"

import { buildItems } from "./model"
import type { TurnItem } from "./turn"
import {
  WorkspaceProvider,
  useSession,
  useWorkspace,
} from "./workspace-context"

// A session a call started, shown in place inside the one that started
// it. It has a page of its own: what is chosen in it is shown there.

/** childSession: the session a call started. One that names no namespace
 * is in that of the session around it. */
export const childSession = (
  c: Pick<CallLine, "child">,
  around: SessionRef | undefined
): SessionRef | undefined =>
  c.child?.session_id
    ? {
        session_id: c.child.session_id,
        namespace: c.child.namespace ?? around?.namespace,
      }
    : undefined

export function InSession({
  session: { session_id, namespace },
  children,
}: {
  session: SessionRef
  children: React.ReactNode
}) {
  const { visit } = useWorkspace()
  const value = React.useMemo(() => {
    const session = { session_id, namespace }
    return {
      session,
      stepsOf: (turn: string) => ({ session, turn }),
      chosen: {},
      choose: (at = {}) => visit({ session, at }, "detail"),
      visit,
    }
  }, [session_id, namespace, visit])
  return <WorkspaceProvider value={value}>{children}</WorkspaceProvider>
}

/** useSubagentTurns: the newest turns of the session around the caller. */
export function useSubagentTurns() {
  const session = useSession()
  useSessionLive(session)
  const { data, error } = useQuery(q.conversationWindow(session))
  const turns = React.useMemo(
    () =>
      data && buildItems(data).filter((i): i is TurnItem => i.type === "turn"),
    [data]
  )
  return { turns, earlier: data?.offset ?? 0, error }
}
