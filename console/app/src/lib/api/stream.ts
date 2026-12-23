// Live streams over SSE. With http.ts, the only code that opens a network
// connection.
//
// The server (api/http/v1/live.go) sends `id: <seq>` on every run, record
// and attempt frame, a `ping` every 15 s, and `overflow` before it drops
// a subscriber that fell behind. It resumes from the Last-Event-ID
// request header: it backfills what the client missed, then goes live.
//
// EventSource cannot set request headers, and does not need to: on its
// automatic reconnect the browser itself sends Last-Event-ID (the last
// `id:` it received), which is the header the server reads. So:
// - a dropped connection resumes with no gap ("resumed"), but only when
//   the stream had received an `id:`: without one the browser sends no
//   Last-Event-ID and the server starts at its tail, so the caller is
//   told to refetch;
// - an `overflow` frame is followed by the same resume, and the caller is
//   also told to refetch, since the gap may exceed what can be backfilled;
// - an HTTP error (401 after the session ended, 5xx at a restart) closes
//   an EventSource for good. We open a new one with backoff; that one has
//   no last id, so the caller is told it is a fresh stream and refetches.
// Auth is the same-origin session cookie; nothing goes in the URL.

import { buildUrl, seg } from "./http"
import type { Query } from "./http"
import type { OutboxEvent, SessionRef, StreamFrame } from "./types"

export type StreamState = "connecting" | "live" | "reconnecting"

export interface StreamHandlers {
  onFrame: (frame: StreamFrame) => void
  /** The connection state changed (for a "Live" pill). */
  onState?: (state: StreamState) => void
  /** The stream is open again after a break. resumed: the server
   * backfilled the gap; false: frames may have been missed, refetch. */
  onReopen?: (resumed: boolean) => void
  /** The server's heartbeat (every 15 s): the stream is alive. */
  onPing?: () => void
}

const FRAMES = [
  "run",
  "record",
  "attempt",
  "session",
  "backfill_error",
] as const
const BACKOFF_MS = [1000, 2000, 5000, 10_000, 30_000]

/** Frame kinds the server filters on (`kinds=`). Deltas (token-by-token
 * model output) are off unless asked for. */
export type FrameKind =
  "event" | "delta" | "messages" | "run" | "session" | "attempt"

const DEDUP_MAX = 8192

/** Delivery is at least once (a resume's backfill overlaps the live
 * frames behind it), so records are deduplicated on (run, kind, pos),
 * the key the server names. Bounded: the oldest keys are dropped. */
function dedup() {
  const keys = new Set<string>()
  return {
    dup(r: { run_id: string; kind: string; pos: number }): boolean {
      const k = `${r.run_id}\u0000${r.kind}\u0000${r.pos}`
      if (keys.has(k)) return true
      keys.add(k)
      if (keys.size > DEDUP_MAX) {
        for (const old of keys) {
          keys.delete(old)
          if (keys.size <= DEDUP_MAX / 2) break
        }
      }
      return false
    },
  }
}

/** openStream subscribes to one SSE route until the returned function is
 * called. It never throws: a stream that cannot connect keeps retrying. */
export function openStream(
  path: string,
  query: Query,
  handlers: StreamHandlers,
  /** The SSE event names to listen for (the run streams' by default). */
  frames: readonly string[] = FRAMES
): () => void {
  if (typeof EventSource === "undefined") return () => {}
  let source: EventSource | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let closed = false
  let failures = 0
  let opened = false
  const seen = dedup()

  const connect = (fresh: boolean) => {
    handlers.onState?.(opened ? "reconnecting" : "connecting")
    const es = new EventSource(buildUrl(path, query))
    source = es
    // The last `id:` this EventSource received: what the browser sends
    // as Last-Event-ID when it reconnects by itself. Without one the
    // server starts at its tail and what happened in between is lost.
    // fresh: this EventSource replaces one the browser gave up on, so
    // it carries no last id and its first open is not a resume.
    let lastId = ""
    let first = true
    es.onopen = () => {
      failures = 0
      handlers.onState?.("live")
      if (opened) handlers.onReopen?.(!(first && fresh) && lastId !== "")
      opened = true
      first = false
    }
    es.onerror = () => {
      if (closed) return
      if (es.readyState === EventSource.CLOSED) {
        // An HTTP error: the browser will not retry this one.
        es.close()
        const wait = BACKOFF_MS[Math.min(failures, BACKOFF_MS.length - 1)]
        failures++
        handlers.onState?.("reconnecting")
        timer = setTimeout(() => connect(true), wait)
      } else {
        // The browser is reconnecting with Last-Event-ID.
        handlers.onState?.("reconnecting")
      }
    }
    for (const type of frames) {
      es.addEventListener(type, (e) => {
        const msg = e as MessageEvent<string>
        if (msg.lastEventId) lastId = msg.lastEventId
        let frame: StreamFrame
        try {
          frame = {
            type,
            id: msg.lastEventId,
            data: JSON.parse(msg.data),
          } as StreamFrame
        } catch {
          return // a frame that is not JSON is skipped, never fatal
        }
        if (frame.type === "record" && seen.dup(frame.data)) return
        handlers.onFrame(frame)
      })
    }
    // The subscriber fell behind and the server is about to end this
    // stream. The browser reconnects with the last id and the server
    // backfills, but frames can be lost past the server's buffer: tell
    // the caller to refetch.
    es.addEventListener("overflow", () => handlers.onReopen?.(false))
    es.addEventListener("ping", () => handlers.onPing?.())
  }
  connect(false)

  return () => {
    closed = true
    if (timer) clearTimeout(timer)
    source?.close()
  }
}

const kinds = (k: FrameKind[] | undefined) => (k ? k.join(",") : undefined)

/** Every run of the project. `run` frames alone are a row each time a
 * run moves, which is all the Console needs. Opened by hub.ts only. */
export function streamRuns(
  handlers: StreamHandlers,
  opts: { agent?: string; kinds?: FrameKind[] } = {}
): () => void {
  return openStream(
    "/v1/runs/stream",
    opts.agent
      ? { agent: opts.agent, kinds: kinds(opts.kinds) }
      : { all: 1, kinds: kinds(opts.kinds) },
    handlers
  )
}

/** What changed in one session that no run says (a wait, a decision, a
 * dropped message, a compaction): `session` frames, which the server
 * sends on a session's own stream only. Opened by hub.ts only. */
export function streamSession(
  session: SessionRef,
  handlers: StreamHandlers
): () => void {
  return openStream(
    `/v1/sessions/${seg(session.session_id)}/stream`,
    { namespace: session.namespace, kinds: kinds(["session"]) },
    handlers
  )
}

/** The control store's outbox (GET /v1/events), narrowed to `types`
 * ("approval.requested", …), from now on (`after=now`: what is stored
 * is not replayed; the page has just read that state). Each frame is
 * one event; its SSE event name is the event's type. A reconnect
 * resumes after the last event it saw. Opened by hub.ts only. */
export function streamEvents(
  types: readonly string[],
  handlers: Omit<StreamHandlers, "onFrame"> & {
    onEvent: (event: OutboxEvent) => void
  }
): () => void {
  return openStream(
    "/v1/events",
    { type: types.join(","), after: "now" },
    {
      ...handlers,
      onFrame: (f) => handlers.onEvent(f.data as unknown as OutboxEvent),
    },
    types
  )
}
