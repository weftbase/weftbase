// The run page's "Issues" cell: every call that went wrong counts once,
// whatever else the run's row or its logs say about the same call.
import { describe, expect, it } from "vitest"

import { issuesOf } from "@/components/console/run/issues"
import { buildTrace, statsAt } from "@/components/console/trace-waterfall/model"
import { viewOf } from "@/lib/api/chain"
import type { RunDetail, Span } from "@/lib/api/types"

import runFail from "./fixtures/run-fail.json"

const T0 = Date.parse("2026-01-01T00:00:00Z")
const span = (
  id: string,
  parent: string,
  op: string,
  at: number,
  extra: Partial<Span> = {}
): Span => ({
  trace_id: "t",
  span_id: id,
  parent_span_id: parent,
  name: op || "layer mw.Audit",
  kind: "internal",
  start: new Date(T0 + at).toISOString(),
  end: new Date(T0 + at + 10).toISOString(),
  status: "ok",
  status_message: "",
  service: "svc",
  events: [],
  run_id: "r",
  ...extra,
  attrs: { ...(op ? { "gen_ai.operation.name": op } : {}), ...extra.attrs },
})
const root = span("root", "", "invoke_agent", 0)
const failedTool = (id: string, at: number) =>
  span(id, "root", "execute_tool", at, {
    status: "error",
    attrs: { "gen_ai.tool.name": "update_address", "error.type": "INTERNAL" },
  })
const deniedTool = (id: string, at: number) =>
  span(id, "root", "execute_tool", at, {
    status: "error",
    attrs: {
      "gen_ai.tool.name": "issue_refund",
      "error.type": "DENIED",
      "weft.tool.denied": true,
      "weft.tool.denied_by": "approval",
    },
  })

function issues(run: Partial<RunDetail>, spans: Span[], at = Infinity) {
  const r = { ...(runFail as unknown as RunDetail), id: "r", ...run }
  const chain = viewOf("r", [r], spans, [], [])
  const model = buildTrace({ spans, rootRunId: "r" })
  return issuesOf(chain, statsAt(model, at), at !== Infinity)
}

describe("the issues of a run", () => {
  it("counts a failed call once, though it also wrote a log error", () => {
    const got = issues({ status: "failed", tool_errors: 4, log_error: 4 }, [
      root,
      ...[1, 2, 3, 4].map((n) => failedTool(`f${n}`, n * 100)),
    ])
    expect(got.count).toBe(4)
    expect(got.lines).toContain("4 failed calls")
    expect(got.logs).toBe("4 log errors")
    expect(got.tone).toBe("danger")
  })
  it("counts a denied call once, as a denial and not as a failure", () => {
    const got = issues({ status: "succeeded", denied: 1 }, [
      root,
      deniedTool("d", 100),
    ])
    expect(got.count).toBe(1)
    expect(got.lines).toEqual(["1 denied call"])
    expect(got.tone).toBe("warning")
  })
  it("counts a failed call once, whatever failed inside it", () => {
    const got = issues({ status: "succeeded", tool_errors: 1 }, [
      root,
      failedTool("f", 100),
      span("layer", "f", "", 101, { status: "error" }),
    ])
    expect(got.count).toBe(1)
    const refused = issues({ status: "succeeded", denied: 1 }, [
      root,
      deniedTool("d", 100),
      span("layer", "d", "", 101, { status: "error" }),
    ])
    expect(refused.lines).toEqual(["1 denied call"])
  })
  it("adds what is not about a failed or denied call", () => {
    const got = issues({ status: "succeeded", attempts_retried: 2 }, [
      root,
      failedTool("f", 100),
      deniedTool("d", 200),
    ])
    expect(got.count).toBe(4)
    expect(got.lines).toEqual([
      "1 failed call",
      "1 denied call",
      "2 retried attempts",
    ])
  })
  it("counts a run that failed with no failed call", () => {
    const got = issues({ status: "failed", error_type: "max_steps" }, [root])
    expect(got.count).toBe(1)
    expect(got.lines).toEqual(["the run failed (max_steps)"])
  })
  it("counts up to the playhead while playing", () => {
    const spans = [root, failedTool("f", 100), deniedTool("d", 200)]
    const run = { status: "succeeded", denied: 1, attempts_retried: 2 } as const
    expect(issues(run, spans, T0 + 150).count).toBe(1)
    expect(issues(run, spans, T0 + 250).count).toBe(2)
  })
})
