/** ApiError is what every API call throws for a failed request. The
 * server's error shape is {"error": {"code", "message", "request_id"?}}. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly requestId?: string
  ) {
    super(message)
    this.name = "ApiError"
  }
}

/** The code of an answer that has none of Weftbase's: something between
 * here and the server wrote it, whatever its status says. */
export const NO_CODE = "http_error"

const isAnswer = (err: unknown): err is ApiError =>
  err instanceof ApiError && err.code !== NO_CODE

/** wasRefused: the server itself said no, so nothing was done. After any
 * other failure nobody can say whether it was: look. */
export const wasRefused = (err: unknown): err is ApiError =>
  isAnswer(err) && err.status >= 400 && err.status < 500

export function isNotFound(err: unknown): boolean {
  return isAnswer(err) && err.status === 404
}

/** 401: no session, or it ended. The shell shows the signed-out state. */
export function isUnauthorized(err: unknown): boolean {
  return isAnswer(err) && err.status === 401
}

/** 501: this server cannot do that (no registry, no ledger, a database
 * without the capability). Screens say so instead of failing. */
export function isUnsupported(err: unknown): boolean {
  return isAnswer(err) && err.status === 501
}

/** 503 unavailable: a store the server reads could not be read (run
 * reads, sessions, stats, the conversation, delete, admit). Nothing is
 * missing: retry. */
export function isUnavailable(err: unknown): boolean {
  return isAnswer(err) && err.status === 503
}

/** What a refused action means, by the server's 409 code. */
const CONFLICTS: Record<string, string> = {
  already_finished: "The run has already finished: there is nothing to stop.",
  already_resumed:
    "The run was already resumed after its wait: act on the run that continued it.",
  not_parked: "The run is not waiting on a person any more.",
  not_running: "The run is not running any more: it cannot take a message.",
  session_busy:
    "The session already has a turn going (queued, running or waiting on a person): start the next one when it has ended.",
  session_settling:
    "The session's previous turn is still being recorded: try again in a moment.",
  session_history_missing:
    "Part of this session's earlier conversation is missing from the trace store, so the agent would answer without it: start a new session, or try again if the store was down.",
}

/** actionError: an action that failed, in a sentence. A refusal reads as
 * what it means; after anything else it may have been done. */
export function actionError(err: unknown): string {
  if (wasRefused(err))
    return (err.status === 409 && CONFLICTS[err.code]) || err.message
  if (err instanceof ApiError && err.code === "timeout") return err.message
  const why = isUnavailable(err)
    ? "The store is unavailable"
    : err instanceof Error
      ? err.message.replace(/\.$/, "")
      : String(err)
  return `It is not known whether it was done. ${why}. Look before you try again.`
}
