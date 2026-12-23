// The detail of a model call whose step has no request record. The
// server sends a badge ({badge, reason, fix}) in `request`'s place for
// a derived run, a request hole and a call whose record was never
// stored (api/http/v1/steps.go); the detail used to read
// request.body.params and take the whole run page down.
//
// The detail of a tool call that was denied: it never ran, so it is no
// tool that failed.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

import { SpanDetail } from "@/components/console/run/span-detail"
import { buildTrace } from "@/components/console/trace-waterfall/model"
import { viewOf } from "@/lib/api/chain"
import { stepRequest, stepRequestBadge } from "@/lib/api/steps"
import type {
  Approval,
  RunDetail,
  Span,
  StepDoc,
  WaitDoc,
} from "@/lib/api/types"

import step1 from "./fixtures/step-1.json"
import runFail from "./fixtures/run-fail.json"

const at = (ms: number) =>
  new Date(Date.parse("2026-01-01T00:00:00Z") + ms).toISOString()
const span = (
  id: string,
  parent: string,
  op: string,
  a: number,
  b: number,
  extra: Record<string, unknown> = {}
): Span => ({
  trace_id: "t",
  span_id: id,
  parent_span_id: parent,
  name: op,
  kind: "internal",
  start: at(a),
  end: at(b),
  status: "ok",
  status_message: "",
  service: "svc",
  attrs: { "gen_ai.operation.name": op, ...extra },
  events: [],
  run_id: "r",
})

const gap = {
  badge: "gap",
  reason: "the step called the model, but no request record of it was stored",
  fix: "…",
}

afterEach(cleanup)

describe("a step's request", () => {
  it("is the record when the server has one", () => {
    const s = step1 as unknown as StepDoc
    expect(stepRequest(s)?.step).toBe(1)
    expect(stepRequestBadge(s)).toBeUndefined()
  })
  it("is a badge when it has none", () => {
    const s = { request: gap } as StepDoc
    expect(stepRequest(s)).toBeUndefined()
    expect(stepRequestBadge(s)?.badge).toBe("gap")
  })
})

describe("SpanDetail", () => {
  const spans = [
    span("a", "", "invoke_agent", 0, 3000, { "gen_ai.agent.name": "support" }),
    span("b", "a", "chat", 0, 1000, {
      "gen_ai.request.model": "gpt",
      "weft.step.index": 0,
    }),
  ]
  const model = buildTrace({ spans, rootRunId: "r" })
  const node = model.nodes.find((n) => n.base === "model")!
  const run = { ...(runFail as unknown as RunDetail), id: "r" }
  const chain = viewOf("r", [run], spans, [], [])

  const mount = (step: unknown) => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    })
    qc.setQueryData(["run", "r", "step", 0], step)
    qc.setQueryData(["run", "r", "transcript", 0], {
      batches: [],
      messages: [],
    })
    qc.setQueryData(["run", "r", "transcript", "all"], { batches: [] })
    qc.setQueryData(["meta"], { principal: { kind: "local", id: "local" } })
    return render(
      <QueryClientProvider client={qc}>
        <SpanDetail
          node={node}
          model={model}
          chain={chain}
          onSelect={() => {}}
          onClose={() => {}}
        />
      </QueryClientProvider>
    )
  }

  it("draws a model call whose step has a badge for a request", () => {
    expect(node).toBeDefined()
    mount({ ...(step1 as object), step: 0, request: gap })
    expect(screen.getByText(/The request was not recorded/)).toBeTruthy()
    expect(screen.queryByRole("alert")).toBeNull()
  })

  it("keeps a detail that throws inside its own container", () => {
    const err = vi.spyOn(console, "error").mockImplementation(() => {})
    // attempts that is not a list: the body throws while rendering.
    mount({ ...(step1 as object), step: 0, attempts: 7 })
    expect(screen.getByRole("alert").textContent).toMatch(/could not be shown/)
    expect(screen.getByRole("button", { name: "Close detail" })).toBeTruthy()
    err.mockRestore()
  })
})

describe("the detail of a denied call", () => {
  // As the server answers it: the parked run asked for the call, the run
  // that resumed it carries the denied span, and its first step has none
  // of the call.
  const denied = (by: string) => ({
    ...span("d", "b", "execute_tool", 3000, 3000, {
      "gen_ai.tool.name": "issue_refund",
      "gen_ai.tool.call.id": "call_1",
      "error.type": "DENIED",
      "weft.step.index": 0,
      "weft.tool.denied": true,
      "weft.tool.denied_by": by,
      "weft.tool.denied_kind": "denied",
    }),
    status: "error",
    run_id: "r2",
  })
  const args = { order_id: "1090", amount_usd: 212.5 }
  const approval = {
    id: "appr_1",
    run_id: "r1",
    resumed_by: "r2",
    call_id: "call_1",
    tool: "issue_refund",
    args,
    status: "denied",
    requested_at: at(1000),
    decided_at: at(3000),
    reason: "outside the refund window",
    actor: { kind: "operator", id: "op_maria" },
  } as Approval
  const transcript = {
    batches: [
      {
        index: 0,
        step: 0,
        input: true,
        messages: [
          {
            role: "assistant",
            content: [
              { type: "tool_call", id: "call_1", name: "issue_refund", args },
            ],
          },
        ],
      },
      {
        index: 1,
        step: 0,
        input: false,
        messages: [
          {
            role: "tool",
            content: [
              {
                type: "tool_result",
                call_id: "call_1",
                name: "issue_refund",
                content: "DENIED: refunds over $200 are not allowed",
                is_error: true,
              },
            ],
          },
        ],
      },
    ],
  }

  function mount(by: string, approvals: Approval[], messages: unknown) {
    const spans = [
      { ...span("a", "", "invoke_agent", 0, 1000), run_id: "r1" },
      { ...span("b", "", "invoke_agent", 3000, 4000), run_id: "r2" },
      denied(by),
    ]
    const base = runFail as unknown as RunDetail
    const runs = [
      { ...base, id: "r1", status: "succeeded" as const },
      { ...base, id: "r2", status: "succeeded" as const },
    ]
    const waits: WaitDoc[] = approvals.length
      ? [
          {
            run: "r1",
            resumed_by: "r2",
            from: at(1000),
            to: at(3000),
            approvals,
            decided_by: [],
          },
        ]
      : []
    const model = buildTrace({ spans, rootRunId: "r1", chain: ["r1", "r2"] })
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    })
    qc.setQueryData(["run", "r2", "step", 0], {
      ...(step1 as object),
      step: 0,
      tool_calls: [],
    })
    qc.setQueryData(["run", "r2", "transcript", "all"], messages)
    qc.setQueryData(["meta"], { principal: { kind: "local", id: "local" } })
    return render(
      <QueryClientProvider client={qc}>
        <SpanDetail
          node={model.byId.get("d")!}
          model={model}
          chain={viewOf("r1", runs, spans, [], waits)}
          onSelect={() => {}}
          onClose={() => {}}
        />
      </QueryClientProvider>
    ).container
  }

  it("says it was denied and not run, by whom, why and with what arguments", () => {
    const text = mount("approval", [approval], { batches: [] }).textContent
    expect(text).toContain("Denied, not run")
    expect(text).toContain("operator op_maria")
    expect(text).toContain("outside the refund window")
    expect(text).toContain("1090")
    expect(text).not.toMatch(/Failed|ended with an error|not recorded/)
  })
  it("reads the arguments and the reason of a rule's refusal from the transcript", () => {
    const text = mount("rule", [], transcript).textContent
    expect(text).toContain("Denied, not run")
    expect(text).toContain("a rule")
    expect(text).toContain("refunds over $200 are not allowed")
    expect(text).toContain("1090")
    expect(text).not.toMatch(/Failed|ended with an error|not recorded/)
  })
  it("says nobody decided when the approval expired", () => {
    const text = mount(
      "approval",
      [
        {
          ...approval,
          status: "expired",
          reason: "approval expired",
          actor: { kind: "system" },
        },
      ],
      { batches: [] }
    ).textContent
    expect(text).toContain("nobody: the approval expired")
    expect(text).not.toContain("system")
  })
  it("claims neither who nor why when nothing says so", () => {
    const text = mount("approval", [], { batches: [] }).textContent
    expect(text).toContain("Denied, not run")
    expect(text).toContain("The arguments were not recorded.")
    expect(text).not.toMatch(/Denied by|Reason given/)
  })
})
