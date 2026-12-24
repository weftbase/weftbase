// Where an agent of a family is shown, the way up to the user's message,
// and what the agents below one say of it.
import { describe, expect, it } from "vitest"

import {
  belowOf,
  messageOf,
  nodeAt,
  pathTo,
  placeOf,
} from "@/components/console/session/family"
import type { FamilyNode } from "@/lib/api/types"

import { FAMILY, node } from "./page"

const [buyer, freight, customs, tariffs] = FAMILY

describe("a family of three levels", () => {
  it("shows a session on its page, and a run inside the turn that led to it", () => {
    expect(placeOf(FAMILY, freight)).toEqual({
      session: { session_id: "freight", namespace: "back-office" },
      at: {},
    })
    // Two runs under the turn of a session: the turn is that session's.
    expect(placeOf(FAMILY, tariffs)).toEqual({
      session: { session_id: "freight", namespace: "back-office" },
      at: { turn: "kf", run: "rf/0/c2/0/c3" },
    })
  })

  it("goes from any depth to the user's message", () => {
    const message = {
      session: { session_id: "buyer", namespace: "back-office" },
      at: { turn: "kb" },
    }
    for (const n of [freight, customs, tariffs])
      expect(messageOf(FAMILY, n)).toEqual(message)
    expect(messageOf(FAMILY, buyer)).toBeUndefined()
    expect(pathTo(FAMILY, tariffs).map((n) => n.agent)).toEqual([
      "buyer",
      "freight",
      "customs",
      "tariffs",
    ])
  })

  it("finds the agent of what is on the page", () => {
    const s = { session_id: "freight", namespace: "back-office" }
    expect(nodeAt(FAMILY, { session: s }, {})).toBe(freight)
    expect(nodeAt(FAMILY, { session: s }, { run: "rf/0/c2" })).toBe(customs)
    expect(nodeAt(FAMILY, { session: s }, { agent: buyer.id })).toBe(buyer)
    // One id is a session of its own in each namespace.
    expect(
      nodeAt(FAMILY, { session: { session_id: "freight" } }, {})
    ).toBeUndefined()
  })

  it("names the agent that failed first, not those it failed through", () => {
    const failed = (n: FamilyNode) => ({ ...n, status: "failed" as const })
    const all = [buyer, failed(freight), customs, failed(tariffs)]
    expect(belowOf(all, buyer, "kb").failed.map((n) => n.agent)).toEqual([
      "tariffs",
    ])
    // What an earlier turn started says nothing of this one.
    expect(belowOf(all, buyer, "other").failed).toEqual([])
    expect(belowOf(all, all[3]).failed).toEqual([])
  })
})

it("shows a run under a run of no session on that run's page", () => {
  const root = node({ id: "run:r1", kind: "run", run_id: "r1", agent: "a" })
  const sub = node({
    id: "run:r1/0/c",
    kind: "run",
    run_id: "r1/0/c",
    parent: root.id,
    from: { run_id: "r1", step: 0, call_id: "c" },
  })
  expect(placeOf([root, sub], sub)).toEqual({
    run: "r1",
    at: { run: "r1/0/c" },
  })
  expect(messageOf([root, sub], sub)).toEqual({ run: "r1", at: {} })
  // A run that waited and went on is one agent: any part of it is found.
  expect(nodeAt([root, sub], { runs: ["r0", "r1"] }, {})).toBe(root)
})
