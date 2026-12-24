import { useMutation, useQueryClient } from "@tanstack/react-query"
import { SendIcon, SquareIcon } from "lucide-react"
import * as React from "react"

import { useReturnFocus } from "@/components/console/return-focus"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Textarea } from "@/components/ui/textarea"
import { actionError, wasRefused } from "@/lib/api/errors"
import { api } from "@/lib/api/http"
import { afterRunWrite } from "@/lib/api/queries"
import type { TurnStatus } from "@/lib/api/types"

/** The states a run can be cancelled in, with what that does. */
const CANCEL: Partial<Record<TurnStatus, string>> = {
  queued: "Take it off the queue",
  running: "Stop it",
  waiting: "Stop it instead of waiting for a decision",
}

/** RunActions: Cancel while the newest turn is queued, runs or waits;
 * "Send message" while it runs. */
export function RunActions({
  runId,
  status,
}: {
  /** The run that is going. */
  runId: string
  status: TurnStatus
}) {
  const qc = useQueryClient()
  const refresh = () => {
    for (const key of afterRunWrite(runId))
      void qc.invalidateQueries({ queryKey: key })
  }
  const cancel = useMutation({
    mutationFn: () => api.cancel(runId, "cancelled from the Console"),
    onSettled: refresh,
  })
  const why = CANCEL[status]
  const failed =
    cancel.error &&
    `${wasRefused(cancel.error) ? "Not cancelled: " : ""}${actionError(cancel.error)}`
  return (
    <>
      {why && failed && (
        <span
          role="alert"
          className="max-w-64 truncate text-xs text-danger-foreground"
          title={failed}
        >
          {failed}
        </span>
      )}
      {status === "running" && <SendMessage runId={runId} onSent={refresh} />}
      {why && (
        <Button
          size="sm"
          variant="secondary"
          disabled={cancel.isPending}
          onClick={() => cancel.mutate()}
          title={why}
        >
          <SquareIcon />
          {cancel.isPending ? "Cancelling…" : "Cancel"}
        </Button>
      )}
    </>
  )
}

function SendMessage({ runId, onSent }: { runId: string; onSent: () => void }) {
  const [open, setOpen] = React.useState(false)
  const [text, setText] = React.useState("")
  const trigger = useReturnFocus()
  // Set synchronously: isPending only shows on the next render, after
  // a second key event may already have arrived.
  const sending = React.useRef(false)
  const steer = useMutation({
    mutationFn: (t: string) => api.steer(runId, t),
    onSettled: () => {
      sending.current = false
    },
    onSuccess: () => {
      setOpen(false)
      setText("")
      onSent()
    },
  })
  // One send at a time: the button and Ctrl/Cmd+Enter both go through
  // here, and a key held down repeats.
  const send = () => {
    const t = text.trim()
    if (!t || sending.current) return
    sending.current = true
    steer.mutate(t)
  }
  return (
    <>
      <Button
        ref={trigger.ref}
        size="sm"
        variant="secondary"
        onClick={() => setOpen(true)}
      >
        <SendIcon />
        Send message
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent
          className="sm:max-w-md"
          onCloseAutoFocus={trigger.onCloseAutoFocus}
        >
          <DialogHeader>
            <DialogTitle>Send a message to the running agent</DialogTitle>
            <DialogDescription>
              The agent reads it before its next model call. It does not start
              over.
            </DialogDescription>
          </DialogHeader>
          <form
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault()
              send()
            }}
          >
            <Textarea
              autoFocus
              rows={4}
              value={text}
              onChange={(e) => setText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey)) return
                e.preventDefault()
                send()
              }}
              aria-label="Message"
              placeholder="Also check whether the order was already refunded."
            />
            {steer.error && (
              <p role="alert" className="text-xs text-danger-foreground">
                {actionError(steer.error)}
              </p>
            )}
            <DialogFooter>
              <Button
                type="button"
                variant="ghost"
                onClick={() => setOpen(false)}
              >
                Close
              </Button>
              <Button type="submit" disabled={!text.trim() || steer.isPending}>
                {steer.isPending ? "Sending…" : "Send"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </>
  )
}
