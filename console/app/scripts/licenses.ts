// The licences of what the Console ships and others wrote. A Vite plugin
// that reads the client build itself: the packages whose code is in a
// chunk, the ones the stylesheet imports, the bundler's own helpers, and
// the fonts in public/fonts. It writes licenses.txt beside the shell
// (dist/licenses.txt), which the server serves and `weftbase licenses`
// prints.
//
// The build fails, naming the package, when a licence text is not found
// or the licence is not one of PERMISSIVE: each is for a person to
// decide. The Go modules of the binary are scripts/licenses' (Go).

import { existsSync, readFileSync, readdirSync } from "node:fs"
import { basename, join } from "node:path"

import { createIdResolver } from "vite"
import type { Plugin } from "vite"

const PERMISSIVE = [
  "0BSD",
  "Apache-2.0",
  "BSD-2-Clause",
  "BSD-3-Clause",
  "ISC",
  "MIT",
  // Fonts: free to ship with software, with the licence beside them.
  "OFL-1.1",
]

const APP = join(import.meta.dirname, "..")

/** The texts of packages published without one, by name and version, each
 * taken from the package's own repository. A new version needs a look. */
const TEXTS = join(APP, "licenses")

const LEGAL = /^(licen[sc]e|copying|notice)([-._].*)?$/i

export interface Licensed {
  /** Name and version. */
  name: string
  license: string
  texts: string[]
}

/** The directory of the installed package a file belongs to. */
export function packageDir(file: string): string | undefined {
  return /^.*\/node_modules\/(?:@[^/]+\/)?[^/]+(?=\/)/.exec(file)?.[0]
}

const read = (path: string) =>
  readFileSync(path, "utf8").replaceAll("\r\n", "\n").trim()

/** licensed reads a package's licence, or throws with its name. */
export function licensed(dir: string, texts = TEXTS): Licensed {
  const pkg = JSON.parse(read(join(dir, "package.json"))) as {
    name: string
    version: string
    license?: unknown
  }
  const name = `${pkg.name} ${pkg.version}`
  const license = String(pkg.license)
  if (!PERMISSIVE.includes(license))
    throw new Error(
      `licenses: ${name}: the licence ${license} is not on the permissive list: the owner decides`
    )
  const own = readdirSync(dir)
    .filter((f) => LEGAL.test(f))
    .sort()
    .map((f) => join(dir, f))
  const kept = join(texts, `${pkg.name.replace("/", "__")}@${pkg.version}.txt`)
  const files = own.length > 0 ? own : existsSync(kept) ? [kept] : []
  if (files.length === 0)
    throw new Error(`licenses: ${name}: no licence text in the package`)
  return { name, license, texts: files.map(read) }
}

/** Vite's licence file goes on with those of the tools packed into Vite,
 * which are in no bundle it builds. */
export function viteOwn(v: Licensed): Licensed {
  const [text] = v.texts
  const end = text.indexOf("\n# Licenses of bundled dependencies")
  if (end < 0)
    throw new Error(`licenses: ${v.name}: its licence file has a new form`)
  return { ...v, texts: [text.slice(0, end).trim()] }
}

/** fonts: each font file with the licence that stands beside it
 * (Geist-Variable.woff2, Geist-Variable.LICENSE.txt). */
export function fonts(dir: string): Licensed[] {
  return readdirSync(dir)
    .filter((f) => !f.endsWith(".LICENSE.txt"))
    .sort()
    .map((f) => {
      const file = join(dir, f.replace(/\.[^.]+$/, ".LICENSE.txt"))
      if (!existsSync(file))
        throw new Error(`licenses: the font ${f}: no ${basename(file)}`)
      const text = read(file)
      if (!text.includes("SIL OPEN FONT LICENSE Version 1.1"))
        throw new Error(`licenses: the font ${f}: not the Open Font License`)
      return { name: `${f} (font)`, license: "OFL-1.1", texts: [text] }
    })
}

/** render: every package with its licence, then every text once, under
 * the packages that carry it. */
export function render(all: readonly Licensed[]): string {
  const sorted = [...all].sort((a, b) => (a.name < b.name ? -1 : 1))
  const holders = new Map<string, string[]>()
  for (const l of sorted)
    for (const t of l.texts) holders.set(t, [...(holders.get(t) ?? []), l.name])
  return [
    "The code and fonts of others in the Weftbase Console, and their licences.",
    "Written by console/app/scripts/licenses.ts (make console-build).",
    "",
    ...sorted.map((l) => `  ${l.name}: ${l.license}`),
    ...[...holders].flatMap(([text, names]) => [
      "",
      "=".repeat(78),
      ...names,
      "",
      text,
    ]),
    "",
  ].join("\n")
}

const CSS_IMPORT = /@(?:import|plugin|config)\s+(?:url\()?["']([^"']+)["']/g

export function licenses(): Plugin {
  return {
    name: "console-licenses",
    apply: "build",
    applyToEnvironment: (env) => env.name === "client",
    async generateBundle(_options, bundle) {
      const { environment } = this
      const dirs = new Set<string>()
      const sheets = new Set<string>()
      for (const chunk of Object.values(bundle)) {
        if (chunk.type !== "chunk") continue
        for (const [id, module] of Object.entries(chunk.modules)) {
          const file = id.replace(/\?.*$/, "")
          if (file.endsWith(".css")) sheets.add(file)
          if (module.renderedLength === 0) continue
          // Code the bundler adds: "\0vite/…", "\0rolldown/…".
          const helper = /^\0(vite|rolldown)\//.exec(id)?.[1]
          const dir = helper
            ? join(APP, "node_modules", helper)
            : packageDir(file)
          if (dir) dirs.add(dir)
          else if (!file.startsWith(join(APP, "src")))
            this.error(`licenses: whose code is ${JSON.stringify(id)}?`)
        }
      }
      // Tailwind inlines what a stylesheet imports before the bundler
      // sees it: the imports are followed here, as Tailwind does.
      const resolve = createIdResolver(environment.config, {
        extensions: [".css"],
        mainFields: ["style"],
        conditions: ["style"],
        tryIndex: false,
        preferRelative: true,
      })
      for (const sheet of sheets) {
        const dir = packageDir(sheet)
        if (dir) dirs.add(dir)
        for (const [, spec] of read(sheet).matchAll(CSS_IMPORT)) {
          const to = await resolve(environment, spec, sheet)
          if (!to)
            this.error(`licenses: ${spec}, imported by ${sheet}, not found`)
          sheets.add(to)
        }
      }
      const vite = join(APP, "node_modules", "vite")
      const packages = [...dirs].map((dir) =>
        dir === vite ? viteOwn(licensed(dir)) : licensed(dir)
      )
      this.emitFile({
        type: "asset",
        fileName: "licenses.txt",
        source: render([...packages, ...fonts(join(APP, "public/fonts"))]),
      })
    },
  }
}
