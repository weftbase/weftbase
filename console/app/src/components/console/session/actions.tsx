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
  queued: "It has not begun, and it will not.",
  running:
    "It stops where it is. A tool that is at work now may still finish what it does.",
  waiting: "It ends without a decision: the call it asks about does not run.",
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
  const does = CANCEL[status]
  return (
    <>
      {status === "running" && <SendMessage runId={runId} onSent={refresh} />}
      {does && <CancelRun runId={runId} does={does} onSettled={refresh} />}
    </>
  )
}

/** CancelRun asks first: a cancelled run cannot go on. */
function CancelRun({
  runId,
  does,
  onSettled,
}: {
  runId: string
  does: string
  onSettled: () => void
}) {
  const [open, setOpen] = React.useState(false)
  const trigger = useReturnFocus()
  const cancel = useMutation({
    mutationFn: () => api.cancel(runId, "cancelled from the Console"),
    onSettled,
    onSuccess: () => setOpen(false),
  })
  return (
    <>
      <Button
        ref={trigger.ref}
        size="sm"
        variant="secondary"
        onClick={() => {
          cancel.reset()
          setOpen(true)
        }}
      >
        <SquareIcon />
        Cancel
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent
          className="sm:max-w-md"
          onCloseAutoFocus={trigger.onCloseAutoFocus}
        >
          <DialogHeader>
            <DialogTitle>Cancel this run?</DialogTitle>
            <DialogDescription>{does} This cannot be undone.</DialogDescription>
          </DialogHeader>
          {cancel.error && (
            <p role="alert" className="text-xs text-danger-foreground">
              {wasRefused(cancel.error) && "Not cancelled: "}
              {actionError(cancel.error)}
            </p>
          )}
          <DialogFooter>
            <Button variant="ghost" onClick={() => setOpen(false)}>
              Keep it
            </Button>
            <Button
              variant="destructive"
              disabled={cancel.isPending}
              onClick={() => cancel.mutate()}
            >
              {cancel.isPending ? "Cancelling…" : "Cancel run"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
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
