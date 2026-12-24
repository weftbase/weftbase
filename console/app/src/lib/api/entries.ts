// The records of a session, in the order they were written, a page at a
// time from the first. New ones come at the end: a tick reads the newest
// page that is loaded, and all of them again only when that one moved.

import { queryOptions } from "@tanstack/react-query"
import type { QueryClient } from "@tanstack/react-query"

import { api } from "./http"
import { sessionKey } from "./queries"
import type { Hole, SessionEntries, SessionMark, SessionRef } from "./types"

export const ENTRIES_PAGE = 200

export interface EntriesWindow {
  entries: SessionMark[]
  /** All there are. */
  total: number
  holes: Hole[]
}

const entriesKey = (s: SessionRef) => [...sessionKey(s), "entries"] as const

const read = (s: SessionRef, offset: number) =>
  api.sessionEntries(s, { offset, limit: ENTRIES_PAGE })

/** put lays a page into what is held, over what was there. */
const put = (
  held: readonly SessionMark[],
  { entries, total, offset, holes }: SessionEntries
): EntriesWindow => ({
  entries: [
    ...held.slice(0, offset),
    ...entries,
    ...held.slice(offset + entries.length),
  ].slice(0, total),
  total,
  holes,
})

const same = (a: SessionMark | undefined, b: SessionMark | undefined) =>
  JSON.stringify(a) === JSON.stringify(b)

async function refresh(
  s: SessionRef,
  held: () => EntriesWindow | undefined
): Promise<EntriesWindow> {
  const n = held()?.entries.length ?? 0
  const at = Math.floor(Math.max(0, n - 1) / ENTRIES_PAGE) * ENTRIES_PAGE
  const page = await read(s, at)
  // Pages may have been added while this one was read.
  const now = held()
  if (at === 0) return put(now?.entries ?? [], page)
  if (now && same(page.entries.at(0), now.entries.at(at)))
    return put(now.entries, page)
  const pages = await Promise.all(
    Array.from({ length: at / ENTRIES_PAGE }, (_, i) =>
      read(s, i * ENTRIES_PAGE)
    )
  )
  return put(
    pages.flatMap((p) => p.entries),
    page
  )
}

/** The records that are loaded. */
export const entriesQuery = (s: SessionRef) =>
  queryOptions({
    queryKey: entriesKey(s),
    queryFn: ({ client }) =>
      refresh(s, () => client.getQueryData<EntriesWindow>(entriesKey(s))),
  })

/** One record, by its place: what a link names may not be loaded. */
export const entryQuery = (s: SessionRef, n: number) =>
  queryOptions({
    queryKey: [...sessionKey(s), "entry", n],
    queryFn: async () =>
      (await api.sessionEntries(s, { offset: n, limit: 1 })).entries.at(0) ??
      null,
  })

/** growEntries reads the page after those that are loaded. */
export async function growEntries(
  qc: QueryClient,
  s: SessionRef
): Promise<void> {
  const from = qc.getQueryData<EntriesWindow>(entriesKey(s))?.entries.length
  if (from === undefined) return
  const page = await read(s, from)
  qc.setQueryData<EntriesWindow>(
    entriesKey(s),
    (now) => now && put(now.entries, page)
  )
}
