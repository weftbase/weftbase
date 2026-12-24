// Who did something, said once and the same way on every screen.
import { describe, expect, it } from "vitest"

import { actorText } from "@/lib/actor"

describe("actorText", () => {
  it("never says you: everyone who signs in is the one operator", () => {
    expect(actorText({ kind: "operator", id: "operator" })).toBe(
      "someone signed in here"
    )
    expect(actorText("operator operator")).toBe("someone signed in here")
    expect(actorText({ kind: "key", id: "operator" })).toBe("API key …ator")
  })

  it("names an operator and a key once", () => {
    expect(actorText({ kind: "operator", id: "op_maria" })).toBe(
      "operator op_maria"
    )
    expect(actorText({ kind: "key", id: "key_1", name: "Support desk" })).toBe(
      "Support desk (API key)"
    )
    expect(
      actorText({ kind: "key", id: "key_01M72SZH8MCMM23A2A16X04HH1" })
    ).toBe("API key …4HH1")
  })

  it("names the system for what the server did itself (an expiry)", () => {
    expect(actorText({ kind: "system" })).toBe("system")
    expect(actorText({ kind: "system", id: "" })).toBe("system")
    expect(actorText("system")).toBe("system")
  })

  it("reads the strings some records carry", () => {
    expect(actorText("op_maria")).toBe("op_maria")
    expect(actorText("operator op_maria")).toBe("operator op_maria")
    expect(actorText("key key_01M72SZH8MCMM23A2A16X04HH1")).toBe(
      "API key …4HH1"
    )
  })

  it("names nobody when nobody is named", () => {
    expect(actorText(undefined)).toBeUndefined()
    expect(actorText(null)).toBeUndefined()
    expect(actorText({ kind: "operator" })).toBeUndefined()
    expect(actorText("")).toBeUndefined()
  })
})
