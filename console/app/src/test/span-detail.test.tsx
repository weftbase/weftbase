// The detail of a span of a raw trace: a call that was denied never ran,
// so it is no call that failed; a span the detail cannot draw does not
// take the page down.
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

import { SpanDetail } from "@/components/console/span-detail"
import { buildTrace } from "@/components/console/trace-waterfall/model"
import type { Span } from "@/lib/api/types"

const at = (ms: number) =>
  new Date(Date.parse("2026-01-01T00:00:00Z") + ms).toISOString()
const span = (id: string, op: string, over: Partial<Span> = {}): Span => ({
  trace_id: "t",
  span_id: id,
  parent_span_id: "",
  name: op,
  kind: "internal",
  start: at(0),
  end: at(1000),
  status: "ok",
  status_message: "",
  service: "svc",
  events: [],
  run_id: "r",
  ...over,
  attrs: { "gen_ai.operation.name": op, ...over.attrs },
})
const mount = (s: Span) => {
  const model = buildTrace({ spans: [span("a", "invoke_agent"), s] })
  render(
    <SpanDetail
      node={model.byId.get(s.span_id)!}
      model={model}
      onClose={() => {}}
    />
  )
}

afterEach(cleanup)

describe("SpanDetail", () => {
  it("shows the error of a span that failed", () => {
    mount(
      span("f", "execute_tool", { status: "error", status_message: "no slot" })
    )
    expect(screen.getByText("Failed")).toBeTruthy()
    expect(screen.getByText("no slot")).toBeTruthy()
  })
  it("does not say that a denied call failed", () => {
    mount(
      span("d", "execute_tool", {
        status: "error",
        attrs: { "error.type": "DENIED", "weft.tool.denied": true },
      })
    )
    expect(screen.getByText("Refused")).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/Failed|Done/)
  })
  it("keeps a detail that throws inside its own container", () => {
    const err = vi.spyOn(console, "error").mockImplementation(() => {})
    const model = buildTrace({ spans: [span("a", "invoke_agent")] })
    const node = { ...model.byId.get("a")!, spans: 7 as never }
    render(<SpanDetail node={node} model={model} onClose={() => {}} />)
    expect(screen.getByRole("alert").textContent).toMatch(/could not be shown/)
    expect(screen.getByRole("button", { name: /Close/ })).toBeTruthy()
    err.mockRestore()
  })
})
