// The waterfall mounted: compact mode (what a session turn embeds) and
// full mode, on small trees. jsdom has no layout: every element is given
// one width, so bars have lengths to compare.
import {
  cleanup,
  fireEvent,
  render,
  screen,
  within,
} from "@testing-library/react"
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest"

import { TraceWaterfall } from "@/components/console/trace-waterfall"
import type { TraceInput } from "@/components/console/trace-waterfall"
import type { Span } from "@/lib/api/types"

const at = (ms: number) =>
  new Date(Date.parse("2026-01-01T00:00:00Z") + ms).toISOString()
const span = (
  id: string,
  parent: string,
  op: string,
  name: string,
  a: number,
  b: number,
  extra: Record<string, unknown> = {}
): Span => ({
  trace_id: "t",
  span_id: id,
  parent_span_id: parent,
  name: `${op} ${name}`,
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
const spans = [
  span("a", "", "invoke_agent", "support", 0, 3000, {
    "gen_ai.agent.name": "support",
  }),
  span("b", "a", "chat", "gpt", 0, 1000, {
    "gen_ai.request.model": "gpt",
    "weft.step.index": 0,
  }),
  span("c", "a", "execute_tool", "lookup_order", 1000, 3000, {
    "gen_ai.tool.name": "lookup_order",
    "weft.step.index": 0,
  }),
]

let pageWidth = 1000
beforeAll(() => {
  Object.defineProperty(HTMLElement.prototype, "clientWidth", {
    configurable: true,
    get: () => pageWidth,
  })
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
      unobserve() {}
    }
  )
})
afterEach(cleanup)

describe("TraceWaterfall", () => {
  it("compact: rows and ruler, no search or legend", () => {
    const onSelect = vi.fn()
    render(
      <TraceWaterfall
        compact
        trace={{ spans, rootRunId: "r" }}
        onSelect={onSelect}
      />
    )
    expect(screen.getAllByRole("treeitem")).toHaveLength(3)
    expect(screen.queryByLabelText("Search steps")).toBeNull()
    expect(screen.queryByRole("group", { name: "Show only" })).toBeNull()
    fireEvent.click(screen.getByText("lookup_order", { exact: true }))
    expect(onSelect).toHaveBeenCalledWith("c")
  })

  it("full: search filters, and nothing plays", () => {
    render(<TraceWaterfall trace={{ spans, rootRunId: "r" }} selected="c" />)
    for (const name of [/play/i, /pause/i, /restart/i, /step$/i])
      expect(screen.queryByRole("button", { name })).toBeNull()
    expect(screen.queryByRole("combobox")).toBeNull()
    expect(
      screen.getByRole("treeitem", { selected: true }).textContent
    ).toContain("lookup_order")
    fireEvent.change(screen.getByLabelText("Search steps"), {
      target: { value: "nothing like this" },
    })
    expect(screen.getByText("No matching steps")).toBeTruthy()
    fireEvent.change(screen.getByLabelText("Search steps"), {
      target: { value: "lookup" },
    })
    expect(screen.getAllByRole("treeitem")).toHaveLength(3)
  })

  it("keyboard: arrows move, Enter opens, Esc closes", () => {
    const onSelect = vi.fn()
    render(
      <TraceWaterfall
        trace={{ spans, rootRunId: "r" }}
        selected="b"
        onSelect={onSelect}
      />
    )
    const tree = screen.getByRole("tree")
    fireEvent.keyDown(tree, { key: "ArrowDown" })
    fireEvent.keyDown(tree, { key: "Enter" })
    expect(onSelect).toHaveBeenLastCalledWith("c")
    fireEvent.keyDown(tree, { key: "Escape" })
    expect(onSelect).toHaveBeenLastCalledWith(undefined)
  })

  it("says so when there are no spans", () => {
    render(
      <TraceWaterfall
        trace={{ spans: [] }}
        empty="Waiting for the first step…"
      />
    )
    expect(screen.getByText("Waiting for the first step…")).toBeTruthy()
    // Nothing to rule and nothing to count: no tick, no "1ms" readout.
    expect(screen.queryByText("0s")).toBeNull()
    expect(screen.queryByText(/^\d+ms$/)).toBeNull()
  })

  it("names every row for a screen reader and tells it where the keys are", () => {
    render(<TraceWaterfall trace={{ spans, rootRunId: "r" }} />)
    const names = screen
      .getAllByRole("treeitem")
      .map((r) => r.getAttribute("aria-label"))
    expect(names).toEqual([
      "support, 3.00s",
      "Model call, asked for 1 call, 1.00s",
      "lookup_order, 2.00s",
    ])
    const tree = screen.getByRole("tree")
    fireEvent.focus(tree)
    fireEvent.keyDown(tree, { key: "ArrowDown" })
    expect(tree.getAttribute("aria-activedescendant")).toBe(
      screen.getByRole("treeitem", { name: /^Model call/ }).id
    )
  })

  it("zooms from the keyboard, and back", () => {
    render(<TraceWaterfall trace={{ spans, rootRunId: "r" }} />)
    const tree = screen.getByRole("tree")
    fireEvent.keyDown(tree, { key: "+" })
    expect(screen.getByRole("button", { name: "Reset zoom" })).toBeTruthy()
    fireEvent.keyDown(tree, { key: "0" })
    expect(screen.queryByRole("button", { name: "Reset zoom" })).toBeNull()
  })

  it("the legend keeps its words at every width and names the agents", () => {
    render(
      <TraceWaterfall
        trace={{
          rootRunId: "r",
          spans: [
            ...spans,
            {
              ...span("d", "c", "invoke_agent", "billing", 1000, 2000, {
                "gen_ai.agent.name": "billing",
              }),
              run_id: "r/0/x",
            },
          ],
        }}
      />
    )
    const legend = screen.getByRole("group", { name: "Show only" })
    for (const word of ["Model call", "Tool call", "Failed"])
      expect(within(legend).getByText(word).className).not.toContain("sr-only")
    const agents = screen.getByRole("list", { name: "Colour is the agent" })
    expect(
      within(agents)
        .getAllByRole("listitem")
        .map((li) => li.textContent)
    ).toEqual(["support", "billing"])
  })
})

const MIN = 60_000
const row = (name: RegExp) => screen.getByRole("treeitem", { name })
const bars = (el: HTMLElement) =>
  [...el.querySelectorAll<HTMLElement>("[data-bar]")].map((b) => b.dataset.bar)
const width = (el: HTMLElement) =>
  parseFloat(el.querySelector<HTMLElement>("[data-bar]")!.style.width)

describe("a wait for a person", () => {
  const parked: TraceInput = {
    rootRunId: "r",
    waits: [{ run: "r", from: Date.parse(at(1000)), to: null }],
    now: Date.parse(at(1000 + 12 * MIN)),
    spans: [
      spans[0],
      spans[1],
      span("w", "a", "execute_tool", "issue_refund", 1000, 1000, {
        "gen_ai.tool.name": "issue_refund",
        "weft.step.index": 0,
        "gen_ai.tool.call.id": "c1",
        "weft.tool.pending": true,
      }),
    ],
  }
  const decided: TraceInput = {
    ...parked,
    chain: ["r", "r2"],
    waits: [
      {
        run: "r",
        from: Date.parse(at(1000)),
        to: Date.parse(at(1000 + 12 * MIN)),
      },
    ],
    spans: [
      ...parked.spans,
      {
        ...span(
          "x",
          "",
          "execute_tool",
          "issue_refund",
          1000 + 12 * MIN,
          3000 + 12 * MIN,
          {
            "gen_ai.tool.name": "issue_refund",
            "weft.step.index": 0,
            "gen_ai.tool.call.id": "c1",
          }
        ),
        run_id: "r2",
      },
    ],
  }

  it("is cut out of the ruler once, with its true length written", () => {
    const { container } = render(<TraceWaterfall trace={decided} />)
    expect(container.querySelectorAll("[data-cut]")).toHaveLength(1)
    expect(screen.getAllByText("waited 12 min")).toHaveLength(1)
  })

  it("is hatched on the row of the call, before the call itself", () => {
    render(<TraceWaterfall trace={decided} />)
    expect(bars(row(/^issue_refund/))).toEqual(["waiting", "tool"])
    // The label is the time the tool took.
    expect(row(/^issue_refund/).getAttribute("aria-label")).toBe(
      "issue_refund, waited 12m 00s, 2.00s"
    )
  })
})

describe("a refused call", () => {
  it("did not run, and has no time", () => {
    render(
      <TraceWaterfall
        trace={{
          rootRunId: "r",
          spans: spans.map((s) =>
            s.span_id === "c"
              ? {
                  ...s,
                  status: "error",
                  attrs: {
                    ...s.attrs,
                    "error.type": "DENIED",
                    "weft.tool.denied": true,
                  },
                }
              : s
          ),
        }}
      />
    )
    expect(row(/^lookup_order/).getAttribute("aria-label")).toBe(
      "lookup_order, denied, did not run"
    )
  })
})

describe("a model call that was tried again", () => {
  it("draws the failed attempt as its own piece, then the one that worked", () => {
    const attempt = (
      id: string,
      n: number,
      a: number,
      b: number,
      status: string
    ) => ({
      ...span(id, "b", "", "attempt", a, b),
      attrs: { "weft.attempt.index": n },
      status,
    })
    render(
      <TraceWaterfall
        trace={{
          rootRunId: "r",
          spans: [
            ...spans,
            attempt("b1", 1, 0, 300, "error"),
            attempt("b2", 2, 600, 1000, "ok"),
          ],
        }}
      />
    )
    const model = row(/^Model call/)
    expect(bars(model)).toEqual(["failed", "pause", "model"])
    expect(model.getAttribute("aria-label")).toContain("1 failed attempt")
  })
})

describe("a call whose outcome is not known", () => {
  it("has its own bar and its own word, and never the word failed", () => {
    render(
      <TraceWaterfall
        trace={{
          rootRunId: "r",
          spans: spans.map((s) =>
            s.span_id === "c" ? { ...s, status: "error" } : s
          ),
          unknown: [
            { runId: "r", kind: "tool", label: "lookup_order", step: 0 },
          ],
        }}
      />
    )
    const call = row(/^lookup_order/)
    expect(bars(call)).toEqual(["unknown"])
    expect(call.textContent).toContain("outcome unknown")
    expect(call.outerHTML).not.toMatch(/failed/i)
    expect(screen.getByRole("button", { name: "Outcome unknown" })).toBeTruthy()
  })
})

describe("what the bars measure", () => {
  const two: TraceInput = {
    rootRunId: "r",
    spans: [
      ...spans.map((s) =>
        s.span_id === "b"
          ? {
              ...s,
              attrs: {
                ...s.attrs,
                "gen_ai.usage.input_tokens": 900,
                "gen_ai.usage.output_tokens": 100,
              },
            }
          : s
      ),
      span("d", "a", "chat", "gpt", 3000, 3100, {
        "weft.step.index": 1,
        "gen_ai.usage.input_tokens": 1500,
        "gen_ai.usage.output_tokens": 500,
        "weft.model.tool_calls": 0,
      }),
    ],
  }
  const asked = /^Model call, asked/
  const answered = /^Model call, answered/

  it("tokens: a bar is its share of the largest, a tool has an empty row", () => {
    render(<TraceWaterfall measure="tokens" trace={two} />)
    expect(width(row(answered)) / width(row(asked))).toBeCloseTo(2, 1)
    expect(row(asked).textContent).toContain("900 in · 100 out")
    const tool = row(/^lookup_order/)
    expect(bars(tool)).toEqual([])
    expect(tool.textContent).toBe("lookup_order")
  })

  it("cost: an unknown price says so and draws no bar", () => {
    render(
      <TraceWaterfall
        measure="cost"
        trace={{
          ...two,
          stepCosts: new Map([
            ["r/0", { cost_usd: 0.25, cost_known: true }],
            ["r/1", { cost_usd: null, cost_known: false }],
          ]),
        }}
      />
    )
    expect(bars(row(asked))).toEqual(["model"])
    expect(row(asked).textContent).toContain("$0.25")
    expect(bars(row(answered))).toEqual([])
    expect(row(answered).textContent).toContain("cost unknown")
    expect(row(answered).textContent).not.toContain("$0")
  })

  it("only time has waits to cut out", () => {
    const { container } = render(
      <TraceWaterfall
        measure="tokens"
        trace={{
          ...two,
          waits: [
            { run: "r", from: Date.parse(at(4000)), to: Date.parse(at(MIN)) },
          ],
        }}
      />
    )
    expect(container.querySelector("[data-cut]")).toBeNull()
  })
})

describe("a very long run", () => {
  it("draws only the rows on screen, and a bounded summary", () => {
    const many = [spans[0]]
    for (let i = 0; i < 10_000; i++)
      many.push(
        span(`m${i}`, "a", "chat", "gpt", i * 20, i * 20 + 10, {
          "weft.step.index": i,
        }),
        span(`t${i}`, "a", "execute_tool", "look", i * 20 + 10, i * 20 + 20, {
          "gen_ai.tool.name": "look",
          "weft.step.index": i,
        })
      )
    const { container } = render(
      <TraceWaterfall trace={{ spans: many, rootRunId: "r" }} />
    )
    expect(screen.getAllByRole("treeitem").length).toBeLessThan(60)
    // The run's own bar has 20,000 calls on some 800 pixels.
    expect(container.querySelectorAll("*").length).toBeLessThan(3000)
  })
})

describe("on a phone", () => {
  afterEach(() => {
    pageWidth = 1000
  })
  it("keeps the names and short labels, and says the rest to a reader", () => {
    pageWidth = 314
    render(
      <TraceWaterfall
        trace={{
          rootRunId: "r",
          spans,
          costs: new Map([["r", { cost_usd: 0.5, cost_known: true }]]),
          unknown: [
            { runId: "r", kind: "tool", label: "lookup_order", step: 0 },
          ],
        }}
      />
    )
    expect(row(/^support/).textContent).toBe("support3.00s")
    expect(row(/^Model call/).textContent).toBe("Model call1.00s")
    expect(row(/^lookup_order/).textContent).toBe("lookup_orderunknown")
    expect(row(/^lookup_order/).getAttribute("aria-label")).toContain(
      "outcome unknown"
    )
  })
})
