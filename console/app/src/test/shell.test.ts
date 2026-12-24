// The shell's one toast: when an approval is already in front of the
// person, and who an expired approval was decided by.
import { QueryClient } from "@tanstack/react-query"
import { describe, expect, it } from "vitest"

import { approvalOnScreen } from "@/components/console/app-shell"
import { conversationKey } from "@/lib/api/queries"
import { runPartsQuery } from "@/lib/api/run-parts"
import type { RunDetail } from "@/lib/api/types"

const on = (
  routeId: string,
  params: Record<string, unknown> = {},
  search: object = {}
) => [
  { routeId: "__root__", params, search },
  { routeId, params, search },
]

describe("the approval toast", () => {
  const qc = new QueryClient()

  it("is not raised on the inbox, whatever the run", () => {
    expect(approvalOnScreen(on("/approvals/"), "run_a", qc)).toBe(true)
  })

  it("is not raised on the page of the run that asks", () => {
    const page = on("/runs/$runId", { runId: "run_a" })
    expect(approvalOnScreen(page, "run_a", qc)).toBe(true)
    // A subagent's approval shows on its parent's page.
    expect(approvalOnScreen(page, "run_a/2/call_billing", qc)).toBe(true)
    expect(approvalOnScreen(page, "run_b", qc)).toBe(false)
  })

  it("knows a run that continues the one on the page", () => {
    qc.setQueryData(runPartsQuery("run_a").queryKey, [
      { id: "run_a" },
      { id: "run_a2" },
    ] as RunDetail[])
    const page = on("/runs/$runId", { runId: "run_a" })
    expect(approvalOnScreen(page, "run_a2", qc)).toBe(true)
    expect(approvalOnScreen(page, "run_c", qc)).toBe(false)
  })

  it("is not raised on the page of the session that asks", () => {
    const session = { session_id: "s1", namespace: "shop" }
    qc.setQueryData(conversationKey(session), {
      turns: [{ first_run_id: "run_s", last_run_id: "run_s2" }],
    })
    const page = (namespace?: string) =>
      on("/sessions/$sessionId", { sessionId: "s1" }, { namespace })
    expect(approvalOnScreen(page("shop"), "run_s2", qc)).toBe(true)
    expect(approvalOnScreen(page("shop"), "run_b", qc)).toBe(false)
    // The same id in another namespace is another session.
    expect(approvalOnScreen(page(), "run_s2", qc)).toBe(false)
  })

  it("is raised everywhere else", () => {
    expect(approvalOnScreen(on("/runs/"), "run_a", qc)).toBe(false)
    expect(approvalOnScreen(on("/"), "run_a", qc)).toBe(false)
    expect(
      approvalOnScreen(on("/sessions/$sessionId", { sessionId: "s" }), "", qc)
    ).toBe(false)
  })
})
