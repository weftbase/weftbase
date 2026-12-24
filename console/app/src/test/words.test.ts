// What the workspace says of a turn, a step and a call, where its keys
// go, and where a link to a run leads.
import { describe, expect, it } from "vitest"

import { reasonOf } from "@/components/console/session/model"
import { turnOfRun } from "@/components/console/session/run-turn"
import type { TurnItem } from "@/components/console/session/turn"
import {
  nextOf,
  problemsOf,
  waitPlaces,
} from "@/components/console/session/walk"
import {
  argsLine,
  headline,
  issueTitle,
  outcomeOf,
  stepTitle,
  stoppedAt,
  tookOf,
} from "@/components/console/session/words"
import type {
  CallLine,
  ConversationTurn,
  HeldCall,
  Issue,
  RunDetail,
  RunRow,
  StepLine,
} from "@/lib/api/types"
import { cost, tokensOf } from "@/lib/format"
import { placeOfRun } from "@/lib/run-place"
import { validateRun, validateSession } from "@/lib/search"

import { FAMILY } from "./page"

const call = (over: Partial<CallLine> = {}): CallLine => ({
  call_id: "c1",
  name: "pay_invoice",
  status: "ok",
  args: '{"amount_usd":86.4}',
  args_bytes: 19,
  result_line: '{"paid":true}',
  result_bytes: 13,
  started: "2026-01-01T00:00:01Z",
  finished: "2026-01-01T00:00:02Z",
  child: null,
  waits: [],
  ...over,
})
const line = (step: number, over: Partial<StepLine> = {}) =>
  ({ step, status: "ok", calls: [], ...over }) as StepLine
const turn = (over: Partial<ConversationTurn>) =>
  ({
    key: "k2",
    status: "succeeded",
    steps: 2,
    issues: 0,
    waits: [],
    ...over,
  }) as ConversationTurn
const issue = (over: Partial<Issue>) =>
  ({ kind: "tool_failed", step: 0, turn_key: "k2", ...over }) as Issue
const wait = (over: Partial<HeldCall> = {}): HeldCall =>
  ({
    approval_id: "a1",
    call_id: "c1",
    tool: "issue_refund",
    run_id: "r",
    step: 1,
    state: "waiting",
    requested_at: "2026-01-01T00:00:01Z",
    decisions: [],
    answer: { here: true },
    ...over,
  }) as HeldCall
const item = (position: number, over: Partial<ConversationTurn>) =>
  ({
    position,
    turn: turn({ key: `k${position}`, ...over }),
  }) as unknown as TurnItem

describe("a call in one line", () => {
  it("shows the fields of its arguments, and a cut text as it is", () => {
    expect(argsLine(call())).toBe("amount_usd 86.4")
    expect(argsLine(call({ args: '{"a":"cut' }))).toBe('{"a":"cut')
    expect(argsLine(call({ args: null }))).toBe("arguments not recorded")
  })

  it("never says that a call with no recorded outcome failed", () => {
    const started = outcomeOf(call({ status: "unknown" }))
    const not = outcomeOf(call({ status: "unknown", started: null }))
    expect(started).toBe("No record of how it ended. It may have happened.")
    expect(not).toBe("No record that it started. It may have.")
    expect(started + not).not.toMatch(/fail/i)
  })

  it("says where a waiting call is decided", () => {
    const held = (here: boolean) =>
      outcomeOf(
        call({ status: "waiting", waits: [wait({ answer: { here } })] })
      )
    expect(held(true)).toBe("waits for your decision")
    expect(held(false)).toBe("waits for a decision in its app")
  })

  it("gives no duration to a call that did not run", () => {
    expect(tookOf(call())).toBe("1.00s")
    expect(tookOf(call({ status: "waiting" }))).toBe("")
    expect(tookOf(call({ status: "denied" }))).toBe("")
  })

  it("says a refusal in the page's own word, with its reason", () => {
    const refusal = "DENIED: the order is already packed"
    expect(outcomeOf(call({ status: "denied", result_line: refusal }))).toBe(
      "Refused: the order is already packed"
    )
    expect(outcomeOf(call({ status: "denied", result_line: null }))).toBe(
      "Refused"
    )
  })

  it("says that a result or a reason is not recorded", () => {
    expect(outcomeOf(call({ result_line: null }))).toBe("result not recorded")
    expect(outcomeOf(call({ status: "error", result_line: null }))).toBe(
      "failed; no reason is recorded"
    )
  })
})

describe("a step in the outline", () => {
  it("says what it asked for, or that the model did not answer", () => {
    expect(stepTitle(line(0, { calls: [call(), call()] }))).toBe(
      "Asked for 2 calls"
    )
    expect(stepTitle(line(0, { status: "error" }))).toBe(
      "The model did not answer"
    )
    // It answered: it asked for the call the step then stopped in.
    expect(stepTitle(line(0, { status: "error", calls: [call()] }))).toBe(
      "Asked for 1 call"
    )
    expect(stepTitle(line(0))).toBe("Answered")
  })
})

describe("the head of the page", () => {
  const head = (
    t: Partial<ConversationTurn>,
    steps: StepLine[] = [],
    issues: Issue[] = []
  ) =>
    headline({
      turn: turn(t),
      position: 2,
      issues,
      steps,
      lastStep: steps.at(-1)?.step,
    })

  it("names the step that failed, as the page numbers it, and its reason", () => {
    const h = head(
      { status: "failed", err: "weft: run failed at step 1: boom" },
      [line(0), line(1, { status: "error", error: "openai: 500" })]
    )
    expect(h.text).toBe("Failed at step 2.2")
    // The step's own words: the run's count from 0.
    expect(h.reason).toBe("openai: 500")
    expect(h.go).toEqual({ turn: "k2", step: 1, call: undefined })
    expect(h.goText).toBe("Go to step 2.2")
  })

  it("goes to the call nobody knows the end of when the worker was lost", () => {
    const steps = [line(0), line(1, { calls: [call({ status: "unknown" })] })]
    const lost = head(
      {
        status: "failed",
        error_type: "worker_lost",
        err: "worker_lost: the worker disconnected",
      },
      steps
    )
    expect(lost.text).toBe(
      "The worker was lost at step 2.2. What was running may have happened."
    )
    // In words, without the code.
    expect(lost.reason).toBe("the worker disconnected")
    expect(lost.go).toEqual({ turn: "k2", step: 1, call: "c1" })
    expect(head({ status: "cancelled", cancel_cause: "user" }, steps)).toEqual(
      expect.objectContaining({
        text: "Cancelled",
        reason:
          "A person cancelled it. pay_invoice may have happened: no record says how it ended.",
      })
    )
  })

  it("says that no reason is recorded", () => {
    expect(head({ status: "failed" }, [line(0)]).reason).toBe(
      "No reason is recorded."
    )
  })

  it("says who must decide", () => {
    const here = head({ status: "waiting", waits: [wait()] })
    expect(here).toMatchObject({
      text: "Waits for your decision: issue_refund",
      goText: "Decide",
      go: { turn: "k2", step: 1, call: "c1" },
    })
    const there = head({
      status: "waiting",
      waits: [wait({ answer: { here: false, reason: "the app answers it" } })],
    })
    expect(there).toMatchObject({
      text: "Waits for a decision in its app: issue_refund",
      reason: "the app answers it",
      goText: "See the call",
    })
    expect(head({ status: "waiting" }).text).toMatch(/not recorded/)
  })

  it("does not call an answer whole while a call's outcome is unknown", () => {
    const h = head(
      { issues: 1 },
      [line(0)],
      [issue({ kind: "unknown", tool: "pay_invoice", call_id: "c1" })]
    )
    expect(h.text).toBe("Answered, with 1 issue")
    expect(h.reason).toBe(
      "pay_invoice may have happened: no record says how it ended."
    )
    expect(h.reason).not.toMatch(/fail/i)
    expect(h.go).toEqual({ turn: "k2", step: 0, call: "c1" })
  })

  it("says the limit a turn stopped at", () => {
    expect(
      head({ status: "failed", error_type: "max_steps", steps: 8 }, [line(7)])
        .text
    ).toBe("Stopped at its limit of 8 steps")
  })

  it("goes to the newest call of the id that waits", () => {
    const same = [line(0, { calls: [call()] }), line(1, { calls: [call()] })]
    const waits = [wait({ step: null })]
    expect(head({ status: "waiting", waits }, same).go).toMatchObject({
      step: 1,
      call: "c1",
    })
  })

  it.each([
    ["queued", "Waits for a worker"],
    ["running", "Working on step 2.2"],
    ["interrupted", "Stopped reporting at step 2.2. It may have gone on."],
    ["unknown", "No record says what happened after step 2.2"],
    ["ended", "Ended without an answer"],
    ["dropped", "The message was dropped before the agent read it"],
  ] as const)("a %s turn: %s", (status, text) => {
    expect(head({ status }, [line(0), line(1)]).text).toBe(text)
  })
})

describe("what went wrong", () => {
  const nowhere = stoppedAt([], undefined)

  it("lists each issue once, in the order of the page", () => {
    const items = [item(1, {}), item(2, { status: "failed" })]
    const got = problemsOf(
      items,
      [
        issue({ kind: "run_failed", turn_key: "k2", step: 1 }),
        issue({ tool: "book_dock", turn_key: "k1", step: 2, call_id: "c" }),
      ],
      true,
      nowhere
    )
    expect(got.map((p) => p.title)).toEqual(["book_dock failed", "It failed"])
    expect(got[0].at).toEqual({ turn: "k1", step: 2, call: "c" })
  })

  it("adds the turn that failed with no issue that says so", () => {
    const steps = [line(3, { calls: [call({ status: "unknown" })] })]
    const [p] = problemsOf(
      [item(1, { status: "failed", err: "worker_lost: exit 1\nmore" })],
      [],
      true,
      stoppedAt(steps, 3)
    )
    expect(p).toEqual({
      at: { turn: "k1", step: 3, call: "c1" },
      title: "The worker was lost",
      text: "exit 1",
    })
  })

  it("leaves out the step an error names: the runtime counts from 0", () => {
    const err = "weft: run failed at step 2: model stream: 500"
    const [p] = problemsOf(
      [],
      [issue({ kind: "run_failed", text: err })],
      true,
      {
        step: 2,
      }
    )
    expect(p.text).toBe("model stream: 500")
  })

  it("leaves it out too where one run tells of another", () => {
    expect(
      reasonOf(
        "weft: run failed at step 2: helper: weft: run failed at step 0: boom"
      )
    ).toBe("helper: boom")
    expect(
      reasonOf('SUBAGENT_FAILED: agent "tariffs" failed at step 1: 503')
    ).toBe('SUBAGENT_FAILED: agent "tariffs" failed: 503')
  })

  it("names a kind of a newer server by its name", () => {
    expect(issueTitle(issue({ kind: "over_budget" as never }))).toBe(
      "over budget"
    )
    expect(issueTitle(issue({ kind: "unknown", tool: "pay" }))).toBe(
      "pay may have happened"
    )
  })
})

it("shows what nobody can see in the arguments of a call, cut or not", () => {
  expect(argsLine({ args: '{"to":"a\u202Eb"}' })).toBe("to a⟨U+202E⟩b")
  expect(argsLine({ args: '{"to":"a\u202Eb' })).toBe('{"to":"a⟨U+202E⟩b')
})

describe("the next one", () => {
  const items = [item(1, {}), item(2, {})]
  const places = [
    { turn: "k1", step: 2 },
    { turn: "k2", step: 0 },
  ]
  const list = places.map((at) => ({ at }))
  it("comes after what is chosen, and after the last the first", () => {
    expect(nextOf(list, {}, items)).toBe(places[0])
    expect(nextOf(list, places[0], items)).toBe(places[1])
    expect(nextOf(list, places[1], items)).toBe(places[0])
    expect(nextOf(list, { turn: "k1", step: 4 }, items)).toBe(places[1])
  })

  it("is the agent that failed below, after the turn that led to it", () => {
    const [p] = problemsOf(
      items,
      [],
      true,
      {},
      FAMILY.filter((n) => n.agent === "tariffs").map((n) => ({
        ...n,
        from: { ...n.from!, turn_key: "k1" },
      }))
    )
    expect(p).toMatchObject({
      at: { agent: "run:rf/0/c2/0/c3" },
      title: "tariffs failed",
    })
    expect(nextOf([p, list[1]], p.at, items)).toBe(places[1])
  })
  // Some model adapters use one call id in every step.
  const freight = (over: object, id = "call_1") => {
    const n = FAMILY.find((x) => x.agent === "freight")!
    return { ...n, from: { ...n.from!, turn_key: "k1", call_id: id, ...over } }
  }
  const titles = (
    from: object,
    issues: Partial<Issue>[],
    parts?: { id: string; before: number }[]
  ) =>
    problemsOf(
      items,
      issues.map((i) => issue({ tool: "mail", call_id: "call_1", ...i })),
      !parts,
      {},
      [freight(from)],
      parts
    ).map((p) => p.title)

  it("is a helper that failed, whatever another call of its id did", () => {
    const told = { turn_key: "k1", step: 2 }
    const both = ["freight failed", "mail failed"]
    expect(titles({ step: 2 }, [told])).toEqual(["mail failed"])
    expect(titles({ step: 0 }, [told]).sort()).toEqual(both)
    expect(titles({ step: 2 }, [{ ...told, turn_key: "k2" }]).sort()).toEqual(
      both
    )
    // The records do not say which step started it.
    expect(titles({ step: null }, [told]).sort()).toEqual(both)
  })

  it("counts the steps of a run that waited and went on as one", () => {
    const parts = [
      { id: "r0", before: 0 },
      { id: "r1", before: 3 },
    ]
    const from = (run_id: string, step: number) => ({
      turn_key: undefined,
      run_id,
      step,
    })
    const told = { turn_key: undefined, run_id: "r1", step: 4 }
    expect(titles(from("r1", 1), [told], parts)).toEqual(["mail failed"])
    expect(titles(from("r0", 1), [told], parts)).toHaveLength(2)
    // A run under one of them has steps of its own.
    expect(titles(from("r1/1/x", 1), [told], parts)).toHaveLength(2)
    // The call was asked for in the last step before the wait.
    const asked = { ...told, step: null }
    expect(titles(from("r0", 2), [asked], parts)).toEqual(["mail failed"])
    expect(titles(from("r0", 1), [asked], parts)).toHaveLength(2)
  })

  it("is a call that still waits", () => {
    const waits = [
      wait({ call_id: "done", state: "approved" }),
      wait({ call_id: "open" }),
    ]
    expect(waitPlaces([item(1, { waits })], true)).toEqual([
      { at: { turn: "k1", step: 1, call: "open" } },
    ])
  })
})

describe("a run of no session", () => {
  const T = "2026-01-01T00:00:"
  const part = (id: string, over: Partial<RunDetail> = {}) =>
    ({
      id,
      status: "succeeded",
      steps: 2,
      issues: 0,
      started: `${T}00Z`,
      finished: `${T}30Z`,
      usage: { input_tokens: 1, output_tokens: 1 },
      prompt_preview: "Refund it",
      ...over,
    }) as RunDetail

  it("is one turn over all its parts, without the time it waited", () => {
    const last = part("b", {
      chain: {
        runs: [],
        status: "succeeded",
        finished: `${T}30Z`,
        usage: { input_tokens: 5, output_tokens: 5 },
        waits: [{ from: `${T}05Z`, to: `${T}15Z` }],
      } as never,
    })
    expect(turnOfRun([part("a"), last], undefined, undefined)).toMatchObject({
      first_run_id: "a",
      last_run_id: "b",
      steps: 4,
      waited_ms: 10_000,
      duration_ms: 20_000,
      input: "Refund it",
      usage: { input_tokens: 5 },
    })
  })

  it("counts at least what its parts used when one was lost", () => {
    const priced = {
      cost_usd: 0.0015,
      cost_known: true,
      delegated_cost_known: true,
    }
    const lost = part("b", {
      ...priced,
      usage: { input_tokens: 440, output_tokens: 40 },
      usage_partial: true,
    })
    const t = turnOfRun([part("a", priced), lost], undefined, undefined)
    expect(tokensOf(480, t)).toBe("at least 480")
    expect(cost(t)).toBe("at least $0.0030")
  })

  it("takes the arguments of a wait from the run's own approvals", () => {
    const { args: _, ...bare } = wait()
    const read = {
      total: 1,
      prev: null,
      next: null,
      revision: "",
      steps: [line(0, { calls: [call({ waits: [bare] })] })],
    }
    const approvals = [{ id: "a1", args: { order_id: "1042" } }] as never
    const t = turnOfRun([part("a", { approvals })], read, undefined)
    expect(t.waits[0].args).toEqual({ order_id: "1042" })
  })
})

describe("a link to a run", () => {
  const row = (over: Partial<RunRow>) =>
    ({ id: "r2", steps: 3, ...over }) as RunRow
  const inTurn = { session_id: "s", namespace: "shop", turn_key: "k" }

  it("leads to its session, at its turn and its step", () => {
    expect(placeOfRun(row({ ...inTurn, first_step: 4 }), {})).toMatchObject({
      to: "/sessions/$sessionId",
      params: { sessionId: "s" },
      search: { namespace: "shop", turn: "k", step: 4 },
    })
    // Its own step 1 is the turn's sixth.
    expect(
      placeOfRun(row({ ...inTurn, first_step: 4 }), {
        step: 1,
        call: "c",
        view: "timeline",
      })?.search
    ).toEqual({
      namespace: "shop",
      turn: "k",
      step: 5,
      call: "c",
      view: "timeline",
    })
  })

  it("leads to the turn when the run was lost before its first step", () => {
    const lost = row({ ...inTurn, first_step: 2, steps: 0 })
    expect(placeOfRun(lost, {})?.search).toEqual({
      namespace: "shop",
      turn: "k",
    })
    expect(placeOfRun(lost, { step: 0, call: "c" })?.search).toEqual({
      namespace: "shop",
      turn: "k",
    })
  })

  it("leads to the run a call started, inside the turn", () => {
    const child = row({ ...inTurn, id: "r/1/c", parent_step: 1 })
    expect(placeOfRun(child, { step: 0 })?.search).toMatchObject({
      turn: "k",
      run: "r/1/c",
      step: 0,
    })
  })

  it("leads to the run above when there is no session", () => {
    expect(
      placeOfRun(row({ id: "r/1/c/0/d", parent_run_id: "r/1/c" }), {})
    ).toMatchObject({ params: { runId: "r" }, search: { run: "r/1/c/0/d" } })
    expect(placeOfRun(row({}), {})).toBeUndefined()
  })
})

describe("what is chosen, in the address", () => {
  it("keeps what it knows, and a call only with its step", () => {
    expect(validateRun({ view: "timeline", step: "3", call: "c" })).toEqual({
      view: "timeline",
      run: undefined,
      step: 3,
      call: "c",
    })
    expect(validateRun({ call: "c", view: "raw", step: -1 })).toEqual({})
  })
  it("keeps a step only with its turn", () => {
    expect(validateSession({ step: 3, call: "c", run: "r" })).toEqual({})
    expect(validateSession({ record: 3, view: "records" })).toEqual({
      record: 3,
      view: "records",
    })
    expect(validateSession({ turn: "k", agent: "a", record: 3 })).toEqual({
      turn: "k",
    })
    // A run of no session has no records of one.
    expect(validateRun({ view: "records", agent: "a" })).toEqual({ agent: "a" })
    expect(validateSession({ turn: "k", step: 3 })).toEqual({
      turn: "k",
      step: 3,
    })
  })
})
