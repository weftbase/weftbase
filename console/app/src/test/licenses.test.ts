// The licence list the build writes (scripts/licenses.ts): what it does
// with a package that has no text or a licence nobody has agreed to.
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { afterEach, beforeEach, describe, expect, it } from "vitest"

import { fonts, licensed, packageDir, render } from "../../scripts/licenses"

let dir: string
beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), "licenses-"))
})
afterEach(() => rmSync(dir, { recursive: true }))

function pkg(license: unknown, files: Record<string, string>): string {
  const at = join(dir, "pkg")
  mkdirSync(at)
  writeFileSync(
    join(at, "package.json"),
    JSON.stringify({ name: "@acme/left", version: "1.2.3", license })
  )
  for (const [f, text] of Object.entries(files))
    writeFileSync(join(at, f), text)
  return at
}

describe("a package's licence", () => {
  it("is its own files, the notice with them", () => {
    const at = pkg("Apache-2.0", { LICENSE: "terms\r\n", NOTICE: "by us" })
    expect(licensed(at, dir)).toEqual({
      name: "@acme/left 1.2.3",
      license: "Apache-2.0",
      texts: ["terms", "by us"],
    })
  })
  it("fails the build by name when there is no text", () => {
    const at = pkg("MIT", { "README.md": "MIT" })
    expect(() => licensed(at, dir)).toThrow(
      "@acme/left 1.2.3: no licence text in the package"
    )
  })
  it("is the text kept for exactly that version", () => {
    const at = pkg("MIT", {})
    writeFileSync(join(dir, "@acme__left@1.2.2.txt"), "old")
    expect(() => licensed(at, dir)).toThrow("no licence text")
    writeFileSync(join(dir, "@acme__left@1.2.3.txt"), "kept")
    expect(licensed(at, dir).texts).toEqual(["kept"])
  })
  it("fails the build by name when it is not permissive or not said", () => {
    const at = pkg("GPL-3.0", { LICENSE: "terms" })
    expect(() => licensed(at, dir)).toThrow("@acme/left 1.2.3: the licence GPL")
    rmSync(at, { recursive: true })
    expect(() => licensed(pkg(undefined, { LICENSE: "x" }), dir)).toThrow(
      "the owner decides"
    )
  })
})

it("a font needs its licence beside it", () => {
  writeFileSync(join(dir, "A.woff2"), "")
  expect(() => fonts(dir)).toThrow("the font A.woff2: no A.LICENSE.txt")
  writeFileSync(join(dir, "A.LICENSE.txt"), "MIT")
  expect(() => fonts(dir)).toThrow("not the Open Font License")
})

it("a file belongs to the innermost package", () => {
  expect(packageDir("/x/node_modules/a/node_modules/@b/c/d.js")).toBe(
    "/x/node_modules/a/node_modules/@b/c"
  )
  expect(packageDir("/x/src/a.ts")).toBeUndefined()
})

it("the list has each text once, in an order of its own", () => {
  const b = { name: "b 1", license: "MIT", texts: ["same"] }
  const a = { name: "a 1", license: "MIT", texts: ["same"] }
  expect(render([b, a])).toBe(render([a, b]))
  expect(render([b, a])).toContain("\na 1\nb 1\n\nsame\n")
})
