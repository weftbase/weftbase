// The conversation's logic on the server's own documents.
//
// conversation-*.json, session-desk.json and sessions-demo.json are
// bodies of GET /v1/sessions/{id}/conversation, /v1/sessions/{id} and
// /v1/sessions taken from the demo; session-timeline.json is the
// server's golden, whose records (marks) hold what the demo's sessions
// do not: an approval for every later call, a revoked grant, a label, a
// pin. All of them are taken by `make console-fixtures`.
//
// desk is a session weft keeps itself, in the namespace storefront; the
// fork of it waits on a call only the app can answer.
import { afterEach, describe, expect, it, vi } from "vitest"

import {
  buildItems,
  callStories,
  heldMarker,
  markMarkers,
  recordText,
  offPath,
  openCalls,
  outcomeStrip,
  positionOfTurn,
  sessionTitle,
  summaryParts,
  summaryTitle,
  turnTimes,
  turnMarkers,
  turnNote,
} from "@/components/console/session/model"
import type { Item } from "@/components/console/session/model"
import { deleteError } from "@/components/console/session/menu"
import { timelineOf } from "@/components/console/session/timeline-input"
import { amountOf } from "@/components/console/trace-waterfall/measure"
import type { TraceNode } from "@/components/console/trace-waterfall/model"
import { ApiError, NO_CODE } from "@/lib/api/errors"
import {
  loadSessions,
  mergeEarlier,
  mergeSessions,
  mergeTail,
  refreshConversation,
  toSessionsQuery,
} from "@/lib/api/sessions"
import type { ConversationView } from "@/lib/api/sessions"
import type {
  Conversation,
  ConversationTurn,
  Family,
  HeldCall,
  SessionDetail,
  SessionMark,
  SessionsPage,
} from "@/lib/api/types"

import forkDoc from "./fixtures/conversation-desk-fork.json"
import deskDoc from "./fixtures/conversation-desk.json"
import failedDoc from "./fixtures/conversation-failed.json"
import queuedDoc from "./fixtures/conversation-queued.json"
import refundsDoc from "./fixtures/conversation-refunds.json"
import waitingDoc from "./fixtures/conversation-waiting.json"
import deskSessionDoc from "./fixtures/session-desk.json"
import familyDesk from "./fixtures/family-desk.json"
import timelineDoc from "./fixtures/session-timeline.json"
import sessionsDemo from "./fixtures/sessions-demo.json"
import sessionsGolden from "./fixtures/sessions.json"

const refunds = refundsDoc as unknown as Conversation
const failed = failedDoc as unknown as Conversation
const waiting = waitingDoc as unknown as Conversation
const queued = queuedDoc as unknown as Conversation
const desk = deskDoc as unknown as Conversation
const fork = forkDoc as unknown as Conversation
const deskSession = deskSessionDoc as unknown as SessionDetail
const { marks } = timelineDoc as unknown as { marks: SessionMark[] }
const demo = sessionsDemo as unknown as SessionsPage
const golden = sessionsGolden as unknown as SessionsPage

const NOW = Date.parse("2026-11-10T11:30:00Z")

const view = (c: Conversation, over: Partial<ConversationView> = {}) => ({
  ...mergeTail(undefined, [c]),
  ...over,
})

const turn = (over: Partial<ConversationTurn>): ConversationTurn => ({
  ...refunds.turns[1],
  ...over,
})

type TurnItem = Extract<Item, { type: "turn" }>
const turnsOf = (items: Item[]) =>
  items.filter((i): i is TurnItem => i.type === "turn")

afterEach(() => vi.unstubAllGlobals())

describe("the summary line", () => {
  it("says steps, tools, duration and cost", () => {
    expect(refunds.turns[0].steps).toBe(4)
    expect(refunds.turns[0].tool_calls).toBe(3)
    const parts = summaryParts(refunds.turns[0], NOW)
    expect(parts.slice(0, 2)).toEqual(["4 steps", "3 tools"])
    // Its own time and the time a person had it are two figures.
    expect(parts[2]).toMatch(/^\d+\.\ds$/)
    expect(parts[3]).toMatch(/^waited 5\.\ds$/)
    expect(parts[4]).toBe("$0.01")
  })

  it("leaves out zero tools and keeps the singular", () => {
    const parts = summaryParts(refunds.turns[1], NOW)
    expect(parts.length).toBe(3)
    expect(parts[0]).toBe("1 step")
    expect(summaryParts(turn({ steps: 2, tool_calls: 1 }), NOW)[1]).toBe(
      "1 tool"
    )
  })

  it("never shows an unknown cost as $0", () => {
    const parts = summaryParts(turn({ cost_usd: null, cost_known: false }), NOW)
    expect(parts.at(-1)).toBe("cost unknown")
    const part = turn({
      cost_usd: null,
      cost_known: false,
      cost_reason: "1 of 2 runs unpriced",
      cost_partial: { usd: 1.2, priced: 1, of: 2 },
    })
    expect(summaryParts(part, NOW).at(-1)).toBe("at least $1.20")
    expect(summaryTitle(part)).toContain("1 of 2 runs unpriced")
  })

  it("measures an open turn to now", () => {
    const t = waiting.turns[1]
    expect(t.status).toBe("waiting")
    const asked = Date.parse(t.waiting!.oldest)
    const parts = summaryParts(t, asked + 600_000)
    expect(parts).toContain("waited 10m 00s")
    // Its own time stands still while it waits.
    expect(turnTimes(t, asked + 600_000).own).toBe(turnTimes(t, asked).own)
  })

  it("says only what is known of a turn still running", () => {
    const t = turn({
      status: "running",
      reply: null,
      finished: null,
      steps: 0,
      tool_calls: 1,
      duration_ms: null,
      cost_usd: null,
      cost_known: false,
    })
    expect(summaryParts(t, Date.parse(t.started) + 1900)).toEqual([
      "1 tool",
      "1.9s",
    ])
  })

  it("puts the wait, the subagent sessions and the runs in the tooltip", () => {
    expect(summaryTitle(refunds.turns[0])).toMatch(
      /^[\d,]+ tokens in, \d+ out\nThe time it waited .* own time\n2 runs$/
    )
    expect(summaryTitle(desk.turns[11])).toMatch(
      /Subagent sessions, not in these figures: \d+ tokens in, \d+ out, \S+/
    )
  })
})

describe("a turn of several runs", () => {
  it("is one turn, with one line for the call that waited", () => {
    const items = buildItems(view(refunds))
    expect(items.map((i) => i.type)).toEqual(["turn", "turn"])
    const [first] = turnsOf(items)
    expect(first.turn.run_count).toBe(2)
    expect(first.markers.map((m) => m.text)).toEqual([
      "Waited 5.0s · issue_refund approved by bootstrap (API key)",
    ])
    expect(first.open).toEqual([])
    expect(first.note).toBeNull()
  })

  it("opens to who, how and when, with the exact arguments", () => {
    const [m] = turnMarkers(refunds.turns[0])
    const fact = (label: string) =>
      m.facts.find((f) => f.label === label)?.value
    expect(fact("Tool")).toBe("issue_refund")
    expect(fact("Decision")).toBe("approved by bootstrap (API key)")
    expect(fact("Asked")).toBeDefined()
    expect(fact("Decided")).toBeDefined()
    // The server says it does not know why the call needed a decision.
    expect(fact("Not recorded")).toBe("why it needs a decision")
    expect(m.args).toEqual([
      {
        tool: "issue_refund",
        value: { order_id: "1042", amount_usd: 64, reason: "arrived damaged" },
      },
    ])
  })

  it("never says that you decided, whoever is signed in", () => {
    const [w] = refunds.turns[0].waits
    const by = { ...w.decisions[0], via: "operator", who: "operator" }
    const decided = {
      ...refunds.turns[0],
      waits: [{ ...w, decisions: [by] }],
    }
    expect(turnMarkers(decided)[0].text).toBe(
      "Waited 5.0s · issue_refund approved by someone signed in here"
    )
  })

  it("is one trace: its runs are one root, its wait is a row", () => {
    const t = refunds.turns[0]
    const [head, last] = [t.first_run_id!, t.last_run_id!]
    const step = (n: number, run_id: string) =>
      ({ step: n, run_id, restarts: [], calls: [], model: {} }) as never
    const { trace: input } = timelineOf({
      turn: t,
      page: {
        total: 2,
        prev_from: null,
        next_from: null,
        steps: [step(0, head), step(1, last)],
      },
      nested: [],
      compactions: [],
    })
    expect(input.rootRunId).toBe(head)
    expect(input.chain).toEqual([head, last])
    expect(input.waits).toEqual([
      {
        run: head,
        from: Date.parse(t.waits[0].requested_at!),
        to: Date.parse(t.waits[0].closed_at!),
        decided: "Waited 5.0s · issue_refund approved by bootstrap (API key)",
      },
    ])
    expect(input.costs?.get(head)?.cost_usd).toBe(t.cost_usd)
    expect(input.running).toBe(false)
  })

  it("sums on a page of a long turn what that page has, and says so", () => {
    const t = { ...refunds.turns[0], cost_usd: 9 }
    const run = t.first_run_id!
    const step = (n: number, cost_usd: number | null) =>
      ({
        step: n,
        run_id: run,
        restarts: [],
        calls: [],
        model: {},
        cost_usd,
        cost_known: cost_usd !== null,
      }) as never
    const page = (...of: (number | null)[]) =>
      timelineOf({
        turn: t,
        page: {
          total: 500,
          prev_from: 0,
          next_from: null,
          steps: of.map((c, i) => step(100 + i, c)),
        },
        nested: [],
        compactions: [],
      }).trace
    expect(page(0.25, 0.5).part).toBe(true)
    expect(page(0.25, 0.5).costs?.get(run)).toEqual({
      cost_usd: 0.75,
      cost_known: true,
    })
    expect(page(0.25, null).costs?.get(run)?.cost_partial?.usd).toBe(0.25)
    const root = {
      base: "agent",
      children: [],
      cost: page(0.25, 0.5).costs?.get(run),
      part: true,
    } as unknown as TraceNode
    expect(amountOf(root, "cost", true)?.text).toBe("$0.75 in these steps")
  })
})

describe("the time of a turn that goes on after a wait", () => {
  it("does not count the wait as work", () => {
    const T0 = Date.parse("2026-01-01T00:00:00Z")
    const t = turn({
      status: "running",
      started: new Date(T0).toISOString(),
      finished: null,
      duration_ms: null,
      waited_ms: 10_000,
    })
    expect(turnTimes(t, T0 + 15_000)).toEqual({ own: 5000, waited: 10_000 })
  })
})

describe("a turn that waits", () => {
  it("says what waits, and takes the decision only when it can be taken here", () => {
    const t = waiting.turns[1]
    const [w] = t.waits
    const open = openCalls(t)
    expect(open.length).toBe(1)
    const [call] = open
    expect(w.answer).toEqual({ here: true })
    expect(call.decide).toEqual({
      id: w.approval_id,
      tool: "issue_refund",
      args: { order_id: "1077", amount_usd: 129, reason: "duplicate charge" },
      args_sha256: w.args_sha256,
    })
    expect(call.elsewhere).toBeUndefined()
    expect(call.approvers).toBe("1 approval needed")
    // The server names no expiry, and nothing is made of that.
    expect(call.expires).toBeUndefined()
    // The open wait says it: no sentence stands in for the reply, and no
    // line repeats it.
    expect(turnNote(t)).toBeNull()
    expect(turnMarkers(t)).toEqual([])
  })

  it("says where to decide when Weftbase cannot take the answer", () => {
    const t = fork.turns[1]
    const [w] = t.waits
    expect(w.answer?.here).toBe(false)
    const [call] = openCalls(t)
    expect(call.decide).toBeUndefined()
    expect(call.elsewhere).toContain("the app answers it with weft")
    expect(call.approvers).toBe("1 approval needed")
    expect(call.expires).toMatch(/^\d/)
  })

  it("counts the approvals and says what is not recorded", () => {
    const [w] = fork.turns[1].waits
    const of = (over: Partial<HeldCall>) =>
      openCalls({ waits: [{ ...w, ...over }] })[0]
    expect(of({ approvers_needed: 3, approvers_counted: 1 }).approvers).toBe(
      "3 approvals needed, 1 so far"
    )
    expect(of({ approvers_needed: undefined }).approvers).toBe(
      "0 approvals so far; how many are needed is not recorded"
    )
    expect(
      of({ expires_at: undefined, not_recorded: ["expires_at"] }).expires
    ).toBe("not recorded")
    expect(of({ args: undefined }).noArgs).toBe(
      "The arguments are not recorded."
    )
    expect(of({ answer: undefined }).elsewhere).toContain("not recorded")
  })

  it("a waiting turn that names no call says so", () => {
    expect(turnNote(turn({ status: "waiting", waits: [] }))?.text).toBe(
      "The turn waits for a decision; which call is not recorded."
    )
  })
})

describe("what came of a held call", () => {
  const [approved] = refunds.turns[0].waits
  const line = (over: Partial<HeldCall>) =>
    heldMarker(
      [{ ...approved, requested_at: undefined, ...over }],
      refunds.turns[0].started
    )

  it("a denial, with its reason", () => {
    const m = line({
      state: "denied",
      decisions: [
        {
          outcome: "deny",
          via: "user",
          applied: true,
          who: "op_1",
          reason: "too late",
        },
      ],
    })
    expect(m.text).toBe("issue_refund refused by op_1 · too late")
    expect(m.tone).toBe("danger")
  })

  it("no end that was not recorded is guessed", () => {
    const none = { decisions: [] }
    expect(line({ state: "expired", ...none }).text).toBe(
      "issue_refund expired: nobody decided in time"
    )
    expect(line({ state: "no_decision", ...none }).text).toBe(
      "issue_refund: no decision is recorded"
    )
    expect(line({ state: "ended", ...none }).text).toBe(
      "issue_refund: the turn ended before a decision"
    )
    expect(line({ state: "not_recorded", ...none }).text).toBe(
      "issue_refund decided by a grant; which way is not recorded"
    )
    expect(line({ state: "approved", ...none }).text).toBe(
      "issue_refund approved"
    )
    expect(line({ state: "expired", tool: undefined, ...none }).text).toBe(
      "A call (its tool is not recorded) expired: nobody decided in time"
    )
    for (const state of ["expired", "no_decision", "ended"] as const)
      expect(line({ state, ...none }).tone).toBeUndefined()
  })

  it("an answer that changed nothing is told as that", () => {
    const m = line({
      decisions: [
        {
          outcome: "approve",
          via: "user",
          applied: false,
          who: "op_2",
          refused: "not_allowed",
        },
        ...approved.decisions,
      ],
    })
    expect(m.text).toBe("issue_refund approved by bootstrap (API key)")
    expect(m.facts.find((f) => f.label === "Decision")?.value).toBe(
      "approved by op_2 (it changed nothing: not allowed)"
    )
  })
})

describe("a turn without a reply says why", () => {
  it("failed: in words, with the server's error", () => {
    const t = failed.turns[1]
    expect(t.reply).toBeNull()
    expect(turnNote(t)).toEqual({
      tone: "danger",
      text: "No reply: the turn failed because it reached its step limit.",
      detail: "weft: run exceeded the maximum number of steps",
    })
    expect(turnNote(failed.turns[0])).toBeNull()
  })

  it("an error kind it has no words for is shown as it came", () => {
    expect(
      turnNote(turn({ status: "failed", error_type: "odd", reply: null }))?.text
    ).toBe("No reply: the turn failed (odd).")
  })

  it("no other end reads as a failure or a success", () => {
    const of = (over: Partial<ConversationTurn>) =>
      turnNote(turn({ reply: null, ...over }))
    expect(of({ status: "cancelled", cancel_cause: "user" })?.text).toBe(
      "No reply: the turn was cancelled by a person."
    )
    expect(of({ status: "cancelled" })?.text).toBe(
      "No reply: the turn was cancelled."
    )
    expect(of({ status: "interrupted" })?.text).toContain(
      "may or may not have happened"
    )
    expect(of({ status: "ended" })?.text).toBe(
      "This turn was not over when a later one began."
    )
    expect(of({ status: "unknown" })?.text).toContain(
      "A limit or a stop condition may have ended it there"
    )
    expect(of({ status: "dropped", run_count: 0 })?.text).toBe(
      "The message was dropped before the agent started on it."
    )
    expect(of({ status: "running" })?.text).toBe("The agent is working on it…")
    for (const status of [
      "cancelled",
      "interrupted",
      "ended",
      "unknown",
      "dropped",
    ] as const)
      expect(of({ status })?.tone).toBe("muted")
  })

  it("a turn a newer message ended says which and how", () => {
    const by = (policy: string) =>
      turn({
        status: "ended",
        reply: null,
        ended_by: { key: "k5", turn: 5, policy },
      })
    const interrupted = by("interrupt")
    expect(turnNote(interrupted, 4)?.text).toMatch(/^Interrupted by turn 4:/)
    // Its position is not known while that turn is not loaded.
    expect(turnNote(interrupted)?.text).toMatch(
      /^Interrupted by a newer message:/
    )
    expect(offPath(interrupted)).toBe(false)
    const rolled = by("rollback")
    expect(turnNote(rolled, 4)?.text).toMatch(/^Rolled back by turn 4:/)
    expect(offPath(rolled)).toBe(true)
  })
})

describe("a turn with no run", () => {
  it("a queued one is a turn that waits for a worker", () => {
    const items = turnsOf(buildItems(view(queued)))
    expect(items.map((t) => t.position)).toEqual([1, 2, 3])
    const last = items[2]
    expect(last.turn.status).toBe("queued")
    expect(last.turn.run_count).toBe(0)
    expect(last.turn.input).not.toBe("")
    expect(last.note?.text).toBe("Queued: waiting for a worker.")
    // No step, no cost and no tokens are claimed for it.
    expect(
      summaryParts(last.turn, Date.parse(last.turn.started) + 2000)
    ).toEqual(["2.0s"])
    expect(summaryTitle(last.turn)).toBeUndefined()
  })

  it("a dropped message claims nothing", () => {
    const t = { ...queued.turns[2], status: "dropped" as const }
    expect(summaryParts(t, NOW)).toEqual([])
    const [item] = turnsOf(buildItems(view(queued, { turns: [t] })))
    expect(item.note?.text).toContain("dropped")
  })
})

describe("a session's records (the server's golden)", () => {
  const markers = markMarkers(marks, [
    { wait_id: "w5", call_id: "r1" },
    { wait_id: "w16", call_id: "r2" },
    { wait_id: "w29", call_id: "e1" },
  ])
  const texts = markers.map((m) => m.text)

  it("leaves what a call's approvals did to the turn's waits", () => {
    expect(marks.filter((m) => m.kind.startsWith("approval.")).length).toBe(6)
    expect(markers.filter((m) => /approval/i.test(m.text))).toEqual([])
    expect(markers.length).toBe(marks.length - 6)
  })

  it("keeps the record of an approval no wait tells of", () => {
    const [m] = marks.filter((x) => x.kind === "approval.request")
    const of = (over: object) => ({ ...m, fields: { ...m.fields, ...over } })
    const told = [{ wait_id: "w5", call_id: "r1" }]
    expect(markMarkers([m, of({ wait_id: "other" })], told)).toHaveLength(1)
    // The use of a grant names no wait.
    const use = { ...of({ wait_id: undefined }), kind: "grant.use" }
    expect(markMarkers([use], told)).toEqual([])
  })

  it("gives a subagent's answer to the call that started it", () => {
    const of = (kind: string, child_session: string, state?: string) => ({
      ...marks[0],
      kind,
      fields: { call_id: "call_1", child_session, state },
    })
    const got = markMarkers([
      of("subagent.call", "h1"),
      of("subagent.call", "h2"),
      of("subagent.result", "h1", "completed"),
    ])
    expect(got.map((m) => [m.session, m.facts.length])).toEqual([
      ["h1", got[1].facts.length + 1],
      ["h2", got[1].facts.length],
    ])
  })

  it("shows no line for the end of a turn, and one for a person's answer to a call", () => {
    const of = (kind: string, state: string, reason?: string) => ({
      ...marks[0],
      kind,
      fields: { state, reason },
    })
    expect(
      markMarkers([
        of("turn.end", "answered"),
        of("call.resolve", "conflict"),
      ]).map((m) => m.text)
    ).toEqual([
      "A person said what came of a call: the tool's own answer came later and says otherwise, check it",
    ])
    // The list of all records still says how it ended.
    expect(recordText(of("turn.end", "answered")).text).toBe(
      "The turn ended with an answer"
    )
    expect(recordText(of("turn.end", "failed", "max_steps")).text).toBe(
      "The turn failed: it reached its step limit"
    )
    expect(recordText(of("turn.end", "canceled", "canceled")).text).toBe(
      "The turn was cancelled"
    )
  })

  it("keeps two uses of a grant apart that have one call id", () => {
    const use = (tool: string, step: number) => ({
      call_id: "call_1",
      tool,
      step,
      state: "approved",
      approvers_counted: 0,
      decisions: [],
    })
    const waits = [use("pay", 0), use("mail", 1)] as never
    const keys = turnMarkers({ ...queued.turns[0], waits, marks: [] }).map(
      (m) => m.key
    )
    expect(keys).toHaveLength(2)
    expect(new Set(keys).size).toBe(2)
  })

  it("grants given and revoked", () => {
    expect(texts).toContain(
      "Grant given: send_email may run without asking, for this session"
    )
    expect(texts).toContain("Grant revoked: send_email, after 1 use")
  })

  it("a grant that refuses is not told as one that allows", () => {
    const mint = marks.find((m) => m.kind === "grant.mint")!
    const [m] = markMarkers([
      { ...mint, fields: { ...mint.fields, deny: true } },
    ])
    expect(m.text).toBe(
      "Grant given: send_email is refused without asking, for this session"
    )
  })

  it("a steered message", () => {
    const m = markers.find((x) => x.kind === "message")!
    expect(m.text).toBe(
      "Message added to the running turn · its content was removed before it got here"
    )
    expect(m.facts.find((f) => f.label === "Content")?.value).toBe(
      "removed before it got here"
    )
  })

  it("a compaction with its tokens before and after", () => {
    const m = markers.find((x) => x.kind === "compaction")!
    expect(m.text).toBe("Context compacted: 900 → 300 tokens")
    const fact = (label: string) =>
      m.facts.find((f) => f.label === label)?.value
    expect(fact("Messages before")).toBe("9")
    expect(fact("Messages after")).toBe("2")
    expect(fact("Reason")).toBe("threshold")
    expect(fact("Summarized by")).toBe("openai gpt-4o-mini")
    expect(fact("Summarizer's tokens")).toBe("1,800 in, 60 out")
  })

  it("a label and a pin", () => {
    expect(texts).toContain("Labelled “case-closed”")
    expect(texts).toContain("An entry was pinned: compaction keeps it")
  })

  it("every marker opens to when", () => {
    for (const m of markers)
      expect(m.facts.some((f) => f.label === "When")).toBe(true)
  })

  it("forks, a message in every state, and kinds it does not know", () => {
    const of = (kind: string, fields: Record<string, unknown>) =>
      markMarkers([{ ...marks[0], kind, fields, entry: "e99" }]).at(0)
    const forked = of("fork", { new_session: "s_trip_2" })
    expect(forked?.text).toBe("Forked here into another session")
    expect(forked?.session).toBe("s_trip_2")
    expect(of("receipt", { input: "steer", state: "queued" })?.text).toBe(
      "Message held for a queued turn"
    )
    expect(of("receipt", { input: "send", state: "accepted" })).toBeUndefined()
    expect(of("something.new", {})?.text).toBe(
      "A record this version does not know: something.new"
    )
  })
})

// A session weft keeps itself: one run per model step.
/** How long the demo waited differs by take. */
const untimed = (lines: string[]) =>
  lines.map((l) => l.replace(/^Waited \d+\.\ds/, "Waited"))

describe("the desk conversation (a capture from the demo)", () => {
  const items = buildItems(view(desk))
  const turns = turnsOf(items)
  const lines = (position: number) =>
    turns[position - 1].markers.map((m) => m.text)

  it("is twelve turns, however many runs each took", () => {
    expect(items.length).toBe(12)
    expect(turns.map((t) => t.position)).toEqual(
      Array.from({ length: 12 }, (_, i) => i + 1)
    )
    expect(desk.turns.reduce((n, t) => n + t.run_count, 0)).toBe(
      deskSession.runs
    )
    // Every turn has a key of its own: what it is linked by.
    expect(new Set(turns.map((t) => t.key)).size).toBe(12)
    expect(positionOfTurn(view(desk), 10)).toEqual({
      position: 10,
      key: desk.turns[9].key,
    })
    expect(positionOfTurn(view(desk), 99)).toBeUndefined()
  })

  it("counts from the page's offset, not by the session's numbers", () => {
    const paged = turnsOf(
      buildItems(view(desk, { offset: 5, turns: desk.turns.slice(5) }))
    )
    expect(paged.map((t) => t.position)).toEqual([6, 7, 8, 9, 10, 11, 12])
    const renumbered = turnsOf(
      buildItems(
        view(desk, { turns: desk.turns.map((t) => ({ ...t, turn: 0 })) })
      )
    )
    expect(renumbered.map((t) => t.position)).toEqual(
      turns.map((t) => t.position)
    )
  })

  it("a wait and the decision that ended it are one line", () => {
    expect(untimed(lines(2))).toEqual([
      "Waited · add_gift_wrap approved by op_maria",
      "Grant given: add_gift_wrap may run without asking, for this session · gift wrap is free this month",
    ])
  })

  it("a grant's answer is one line, with no wait to speak of", () => {
    expect(lines(3)).toEqual(["add_gift_wrap allowed by a grant from op_maria"])
    expect(turns[2].markers[0].kind).toBe("grant")
  })

  it("a steered message is one line with its text", () => {
    expect(lines(4)).toEqual([
      "Message added to the running turn: “Only this month's orders, please.”",
    ])
  })

  it("a compaction is a line of its turn", () => {
    expect(lines(5)).toEqual(["Context compacted: 520 → 96 tokens"])
  })

  it("a turn a newer message ended says so once, by position", () => {
    const interrupted = turns[5]
    expect(interrupted.endedBy).toBe(7)
    expect(interrupted.note?.text).toMatch(/^Interrupted by turn 7:/)
    // The interrupt and rewind records would say it a second time.
    expect(interrupted.markers).toEqual([])
    expect(interrupted.offPath).toBe(false)
    const rolled = turns[7]
    expect(rolled.offPath).toBe(true)
    expect(rolled.endedBy).toBe(9)
    expect(rolled.markers).toEqual([])
  })

  it("an edited call and the approval that went on from it are one story", () => {
    expect(desk.turns[9].waits.length).toBe(3)
    expect(callStories(desk.turns[9].waits).map((s) => s.length)).toEqual([
      2, 1,
    ])
    expect(untimed(lines(10))).toEqual([
      "Waited · refund_shipping approved with edited arguments by op_maria",
      "Waited · cancel_order refused by op_maria · the order is already packed",
    ])
    // The arguments shown are the ones asked for; that the edited ones
    // are not recorded is said.
    const [edited] = turns[9].markers
    expect(edited.args?.length).toBe(1)
    expect(edited.facts.find((f) => f.label === "Not recorded")?.value).toBe(
      "why it needs a decision, who may decide, the arguments"
    )
  })

  it("a subagent session is one line that leads to it", () => {
    expect(lines(12)).toEqual(["Handed to a subagent session: it answered"])
    expect(turns[11].markers[0].session).toBe(
      (familyDesk as unknown as Family).nodes[2].session_id
    )
  })

  it("a session with no fork says nothing of one", () => {
    expect(items[0].type).toBe("turn")
  })
})

describe("the fork of it", () => {
  it("says where it came from, once, above its first turn", () => {
    const items = buildItems(view(fork))
    expect(items.map((i) => i.type)).toEqual(["origin", "turn", "turn"])
    expect(items[0]).toMatchObject({ session: desk.session_id, turn: 1 })
    expect(turnsOf(items).map((t) => t.position)).toEqual([1, 2])
  })

  it("the session's own row says it when no turn is missing", () => {
    const items = buildItems(view(fork, { skipped: [] }), {
      forkedFrom: "s_origin#e_1",
    })
    expect(items[0]).toMatchObject({
      type: "origin",
      session: "s_origin",
      turn: undefined,
    })
  })
})

describe("the conversation's items", () => {
  it("puts a turn's markers in time order", () => {
    const t = desk.turns[1]
    const late = { ...marks[5], turn_key: t.key, at: t.started }
    const texts = turnMarkers({
      ...t,
      marks: [...t.marks, { ...late, fact_at: undefined }],
    }).map((m) => m.kind)
    expect(texts).toEqual(["compaction", "wait", "grant"])
  })

  it("places the session's own records where they fall in time", () => {
    const own = marks.filter((m) => m.turn_key === null)
    expect(own.map((m) => m.kind)).toEqual(["pin", "grant.revoke"])
    const items = buildItems(
      view(refunds, {
        sessionMarks: own.map((m) => ({
          ...m,
          at: refunds.turns[1].started,
          fact_at: undefined,
        })),
      })
    )
    expect(items.map((i) => i.type)).toEqual(["turn", "turn", "mark", "mark"])
  })

  it("offers the earlier turns when the page starts later", () => {
    const items = buildItems(view(failed, { offset: 6, totalTurns: 9 }))
    expect(items[0]).toEqual({ type: "older", key: "older", count: 6 })
    expect(items[1].type).toBe("turn")
  })

  it("says the turns this server holds no record of, before the next one", () => {
    const [a, , c] = failed.turns
    const items = buildItems(
      view(failed, {
        turns: [a, { ...c, turn: 4 }],
        skipped: [
          {
            turn: 2,
            to: 3,
            reason: "not_recorded",
            note: "this server holds no record of these turns",
          },
        ],
      })
    )
    expect(items.map((i) => i.type)).toEqual(["turn", "gap", "turn"])
    expect(items[1]).toMatchObject({
      text: "2 turns not shown here: this server holds no record of these turns.",
    })
    expect(turnsOf(items).map((i) => i.position)).toEqual([1, 2])
  })
})

describe("the list", () => {
  it("draws one dot per turn, whatever its runs", () => {
    expect(deskSession.runs).toBe(18)
    const strip = outcomeStrip(deskSession)
    expect(strip.dots.length).toBe(8)
    expect(strip.earlier).toBe(4)
    expect(strip.title).toBe("12 turns: 10 answered, 2 ended early")
  })

  it("shows a failed turn inside a session that ended well", () => {
    const s = demo.sessions.find(
      (x) => x.failed_turns === 1 && x.status === "succeeded"
    )!
    expect(outcomeStrip(s).dots).toEqual(["succeeded", "failed", "succeeded"])
    expect(outcomeStrip(s).title).toBe("3 turns: 2 answered, 1 failed")
  })

  it("keeps the server's words", () => {
    const parked = demo.sessions.find((x) => x.status === "waiting")!
    expect(outcomeStrip(parked).dots.at(-1)).toBe("waiting")
    const cancelled = demo.sessions.find((x) => x.status === "cancelled")!
    expect(outcomeStrip(cancelled).dots).toEqual(["succeeded", "cancelled"])
    const odd = outcomeStrip({
      turns: 3,
      outcomes: ["ended", "unknown", "dropped"],
    })
    expect(odd.dots).toEqual(["ended", "unknown", "dropped"])
  })

  it("keeps the newest dots of a long session and counts the rest", () => {
    const long = demo.sessions.find((x) => x.turns > 20)!
    const strip = outcomeStrip(long, 12)
    expect(strip.dots.length).toBe(12)
    expect(strip.earlier).toBe(long.turns - 12)
  })

  it("reads the golden's rows too", () => {
    for (const s of golden.sessions) {
      const strip = outcomeStrip(s)
      expect(strip.dots.length).toBe(Math.min(s.turns, 8))
      expect(strip.dots.at(-1)).toBe(s.status)
    }
  })

  it("titles a row by its title, then its first message", () => {
    expect(sessionTitle({ first_prompt: "Where is it?" })).toBe("Where is it?")
    expect(sessionTitle({ title: "Refund #1042", first_prompt: "x" })).toBe(
      "Refund #1042"
    )
    expect(sessionTitle({ content_off: true })).toBe("Content not recorded")
    expect(sessionTitle({})).toBe("Untitled session")
  })

  it("maps the status filter onto the server's parameters", () => {
    expect(toSessionsQuery({ state: "waiting" })).toMatchObject({
      awaiting: true,
      status: undefined,
    })
    expect(toSessionsQuery({ state: "failed" })).toMatchObject({
      failed: true,
      status: undefined,
    })
    expect(toSessionsQuery({ state: "running", agent: "a" })).toMatchObject({
      status: "running",
      agent: "a",
    })
  })
})

describe("reading", () => {
  const urls: string[] = []
  const serve = (answer: (url: URL) => unknown) => {
    urls.length = 0
    vi.stubGlobal("fetch", (input: string) => {
      urls.push(input)
      return Promise.resolve(
        new Response(JSON.stringify(answer(new URL(input))), { status: 200 })
      )
    })
  }

  it("a one-word search also looks the word up as a public id and an id", async () => {
    const [a, b, c] = demo.sessions
    serve((u) =>
      u.searchParams.has("public_id")
        ? { ...demo, total: 1, sessions: [c] }
        : u.searchParams.has("id_prefix")
          ? { ...demo, total: 1, sessions: [b] }
          : { ...demo, total: 2, sessions: [a, b] }
    )
    const page = await loadSessions({ q: "pub_orders" })
    expect(urls.length).toBe(3)
    expect(urls.some((u) => u.includes("public_id=pub_orders"))).toBe(true)
    expect(urls.some((u) => u.includes("id_prefix=pub_orders"))).toBe(true)
    // The id matches first, each session once.
    expect(page.sessions.map((s) => s.session_id)).toEqual(
      [c, b, a].map((s) => s.session_id)
    )
    expect(page.total).toBe(3)
  })

  it("a sentence is one search", async () => {
    serve(() => demo)
    await loadSessions({ q: "where is my order" })
    expect(urls.length).toBe(1)
  })

  it("mergeSessions keeps each session once", () => {
    const [a, b] = demo.sessions
    const page = { ...demo, total: 2, sessions: [a, b] }
    expect(mergeSessions(page, [b]).sessions).toEqual([b, a])
    expect(mergeSessions(page, [b]).total).toBe(2)
    // One id in another namespace is another session.
    const twin = { ...b, namespace: "elsewhere" }
    expect(mergeSessions(page, [twin]).sessions).toEqual([twin, a, b])
  })

  it("a short conversation is one request", async () => {
    serve(() => refunds)
    const v = await refreshConversation(refunds, () => undefined)
    expect(urls.length).toBe(1)
    expect(urls[0]).toContain("tail=true")
    expect(v.offset).toBe(0)
    expect(v.turns.length).toBe(2)
    expect(v.totalTurns).toBe(2)
  })
})

describe("the windowed conversation", () => {
  const urls: string[] = []
  const serve = (answer: (url: URL) => unknown) => {
    urls.length = 0
    vi.stubGlobal("fetch", (input: string) => {
      urls.push(input)
      return Promise.resolve(
        new Response(JSON.stringify(answer(new URL(input))), { status: 200 })
      )
    })
  }
  const turnOf = (i: number, over: Partial<ConversationTurn> = {}) => ({
    ...refunds.turns[1],
    turn: i,
    key: `k_${i}`,
    ...over,
  })
  /** Turns [offset+1 … offset+n] of a session of `total`. */
  const page = (
    offset: number,
    n: number,
    total: number,
    over: Partial<ConversationTurn> = {}
  ): Conversation => ({
    ...refunds,
    total_turns: total,
    offset,
    next_offset: offset + n < total ? offset + n : null,
    turns: Array.from({ length: n }, (_, i) => turnOf(offset + i + 1, over)),
  })
  const numbers = (v: ConversationView) => v.turns.map((t) => t.turn)
  const range = (from: number, to: number) =>
    Array.from({ length: to - from + 1 }, (_, i) => from + i)
  const tailOf = (total: number) =>
    page(Math.max(0, total - 20), Math.min(20, total), total)

  it("a new tail replaces the window and keeps what is before it", () => {
    // Loaded: turns 7..26 (the tail of 26), each still "running".
    const before = mergeTail(undefined, [
      page(6, 20, 26, { status: "running" }),
    ])
    // Two turns later the tail is 9..28, finished.
    const after = mergeTail(before, [page(8, 20, 28)])
    expect(after.offset).toBe(6)
    expect(after.tailOffset).toBe(8)
    expect(after.totalTurns).toBe(28)
    expect(numbers(after)).toEqual(range(7, 28))
    // Turns 7 and 8 left the window: kept exactly as they were read.
    expect(after.turns[0]).toBe(before.turns[0])
    expect(after.turns[1].status).toBe("running")
    // The window's turns are the fresh ones.
    expect(after.turns[2].status).toBe(refunds.turns[1].status)
  })

  it("a tail that does not join what is loaded stands alone", () => {
    const before = mergeTail(undefined, [page(6, 20, 26)])
    // 40 turns arrived while the page slept: 27..46 were never read.
    const after = mergeTail(before, [page(46, 20, 66)])
    expect(after.offset).toBe(46)
    expect(numbers(after)).toEqual(range(47, 66))
  })

  it("earlier turns go on top, each once, and only without a hole", () => {
    const loaded = mergeTail(undefined, [page(26, 20, 46)])
    const more = mergeEarlier(loaded, [page(6, 20, 46)])
    expect(more.offset).toBe(6)
    expect(more.tailOffset).toBe(26)
    expect(numbers(more)).toEqual(range(7, 46))
    // A page that overlaps the view adds only what is before it.
    const overlap = mergeEarlier(loaded, [page(16, 20, 46)])
    expect(numbers(overlap)).toEqual(range(17, 46))
    // Pages that stop short of the view's first turn would leave a hole.
    expect(mergeEarlier(loaded, [page(0, 20, 46)])).toBe(loaded)
    // Nothing earlier than what is loaded: nothing changes.
    expect(mergeEarlier(more, [page(6, 20, 46)])).toBe(more)
  })

  it("a refetch reads the newest page only, whatever is loaded", async () => {
    let total = 46
    serve(() => tailOf(total))
    let cached: ConversationView | undefined
    cached = await refreshConversation({ session_id: "s" }, () => cached)
    expect(urls.length).toBe(1)
    expect(numbers(cached)).toEqual(range(27, 46))
    // The person loads 40 earlier turns.
    cached = mergeEarlier(cached, [page(6, 20, 46)])
    cached = mergeEarlier(cached, [page(0, 6, 46)])
    expect(numbers(cached)).toEqual(range(1, 46))
    const early = cached.turns.slice(0, 26)
    // A live tick, with a new turn: one request, for the tail.
    total = 47
    urls.length = 0
    cached = await refreshConversation({ session_id: "s" }, () => cached)
    expect(urls.length).toBe(1)
    expect(urls[0]).toContain("tail=true")
    expect(urls[0]).not.toContain("offset=")
    expect(numbers(cached)).toEqual(range(1, 47))
    expect(cached.offset).toBe(0)
    expect(cached.tailOffset).toBe(27)
    // The earlier turns are the same objects: not read again.
    cached.turns.slice(0, 26).forEach((t, i) => expect(t).toBe(early[i]))
  })

  it("earlier turns loaded while a refetch is in flight are kept", async () => {
    serve(() => tailOf(46))
    let cached: ConversationView | undefined = mergeTail(undefined, [
      tailOf(46),
    ])
    const flying = refreshConversation({ session_id: "s" }, () => cached)
    cached = mergeEarlier(cached, [page(6, 20, 46)])
    expect(numbers(await flying)).toEqual(range(7, 46))
  })

  it("a session that shrank is read afresh", async () => {
    serve(() => tailOf(30))
    const cached = mergeEarlier(mergeTail(undefined, [tailOf(46)]), [
      page(6, 20, 46),
    ])
    const v = await refreshConversation({ session_id: "s" }, () => cached)
    expect(numbers(v)).toEqual(range(11, 30))
  })

  it("a refused delete says what to do", () => {
    expect(
      deleteError(
        "session",
        new ApiError(409, "run_active", "session has an active run")
      )
    ).toBe(
      "A run of this session is still going. Cancel it first, then delete."
    )
    expect(deleteError("run", new ApiError(409, "run_active", "x"))).toBe(
      "This run is still going. Cancel it first, then delete."
    )
    expect(deleteError("run", new ApiError(500, "internal", "boom"))).toBe(
      "It is not known whether it was done. boom. Look before you try again."
    )
    expect(deleteError("run", new ApiError(409, NO_CODE, "x"))).toMatch(
      /^It is not known/
    )
  })
})
