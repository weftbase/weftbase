import { useMutation, useQueryClient } from "@tanstack/react-query"
import { useNavigate, useRouter } from "@tanstack/react-router"
import {
  CheckIcon,
  DownloadIcon,
  GitCompareArrowsIcon,
  LinkIcon,
  MoreHorizontalIcon,
  Trash2Icon,
} from "lucide-react"
import * as React from "react"

import { CompareDialog } from "@/components/console/compare/dialog"
import { useCopy } from "@/components/console/copy-id"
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
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { actionError, isNotFound, wasRefused } from "@/lib/api/errors"
import { api } from "@/lib/api/http"
import type { ExportFormat } from "@/lib/api/http"
import { forget } from "@/lib/api/queries"
import type { SessionRef } from "@/lib/api/types"
import { count } from "@/lib/format"

const FORMATS: [ExportFormat, string][] = [
  ["json", "JSON"],
  ["jsonl", "JSONL"],
  ["otlp", "OTLP"],
]

/** The run the menu's second part is about. */
export interface MenuRun {
  /** Every run that is this one to the reader, the newest last. */
  ids: readonly string[]
  /** "This turn's run". */
  title: string
  hasChildren: boolean
}

/** WorkspaceMenu: the page's "…" menu. Copy the link, and for the
 * session and for the run of the turn on screen: export and delete;
 * compare the run with another. */
export function WorkspaceMenu({
  session,
  turns,
  run,
}: {
  session?: SessionRef
  /** How many turns a delete of the session removes. */
  turns?: number
  run?: MenuRun
}) {
  const router = useRouter()
  const [copied, copy] = useCopy()
  const [tree, setTree] = React.useState(false)
  const [open, setOpen] = React.useState<"compare" | "session" | "run">()
  const menu = useReturnFocus()
  const id = run?.ids.at(-1)
  const close = (on: boolean) => {
    if (!on) setOpen(undefined)
  }
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            ref={menu.ref}
            size="icon-sm"
            variant="ghost"
            aria-label="More actions"
          >
            <MoreHorizontalIcon />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-60">
          <DropdownMenuItem
            onSelect={(e) => {
              e.preventDefault()
              // The address of this page (with its selection), under
              // whatever prefix the Console is mounted at.
              const { href } = router.state.location
              copy(
                new URL(href.replace(/^\//, ""), document.baseURI).toString()
              )
            }}
          >
            {copied ? <CheckIcon /> : <LinkIcon />}
            {copied ? "Link copied" : "Copy link"}
          </DropdownMenuItem>
          {session && (
            <>
              <DropdownMenuItem asChild>
                <a href={api.sessionExportUrl(session)} download>
                  <DownloadIcon />
                  Export the session (JSONL)
                </a>
              </DropdownMenuItem>
              <DropdownMenuItem
                variant="destructive"
                onSelect={() => setOpen("session")}
              >
                <Trash2Icon />
                Delete session…
              </DropdownMenuItem>
            </>
          )}
          {run && id && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuLabel>{run.title}</DropdownMenuLabel>
              <DropdownMenuItem onSelect={() => setOpen("compare")}>
                <GitCompareArrowsIcon />
                Compare with…
              </DropdownMenuItem>
              {FORMATS.map(([f, label]) => (
                <DropdownMenuItem key={f} asChild>
                  <a href={api.exportUrl(id, f, tree)} download>
                    <DownloadIcon />
                    Download {label}
                  </a>
                </DropdownMenuItem>
              ))}
              {run.hasChildren && (
                <DropdownMenuCheckboxItem
                  checked={tree}
                  onCheckedChange={(v) => setTree(v === true)}
                  onSelect={(e) => e.preventDefault()}
                >
                  Include the runs it started
                </DropdownMenuCheckboxItem>
              )}
              <DropdownMenuItem
                variant="destructive"
                onSelect={() => setOpen("run")}
              >
                <Trash2Icon />
                Delete run…
              </DropdownMenuItem>
            </>
          )}
        </DropdownMenuContent>
      </DropdownMenu>

      {id && (
        <CompareDialog
          runId={id}
          open={open === "compare"}
          onOpenChange={close}
          onCloseAutoFocus={menu.onCloseAutoFocus}
        />
      )}
      <DeleteDialog
        what="session"
        open={open === "session"}
        onOpenChange={close}
        onCloseAutoFocus={menu.onCloseAutoFocus}
        session={session}
        turns={turns}
      />
      <DeleteDialog
        what="run"
        open={open === "run"}
        onOpenChange={close}
        onCloseAutoFocus={menu.onCloseAutoFocus}
        session={session}
        runs={run?.ids}
      />
    </>
  )
}

/** Why a session or a run was not deleted. The server refuses (409)
 * while a run is queued, running or waiting. */
export function deleteError(what: "session" | "run", e: unknown): string {
  if (wasRefused(e) && e.status === 409)
    return what === "session"
      ? "A run of this session is still going. Cancel it first, then delete."
      : "This run is still going. Cancel it first, then delete."
  return actionError(e)
}

function DeleteDialog({
  what,
  open,
  onOpenChange,
  onCloseAutoFocus,
  session,
  turns,
  runs,
}: {
  what: "session" | "run"
  open: boolean
  onOpenChange: (open: boolean) => void
  onCloseAutoFocus: (e: Event) => void
  session?: SessionRef
  turns?: number
  /** Every part of the run, the newest last. */
  runs?: readonly string[]
}) {
  const qc = useQueryClient()
  const navigate = useNavigate()
  const id = runs?.at(-1)
  const del = useMutation({
    mutationFn: async () => {
      const [remove, read] =
        what === "run" && id
          ? [() => api.deleteRun(id), () => api.run(id)]
          : session
            ? [() => api.deleteSession(session), () => api.session(session)]
            : []
      try {
        await remove?.()
      } catch (e) {
        // Gone is what was asked for, whoever answered.
        const gone = wasRefused(e)
          ? isNotFound(e)
          : await read?.().then(() => false, isNotFound)
        if (!gone) throw e
      }
    },
    onSuccess: () => {
      if (what === "run" && runs) forget(qc, { runs, session })
      else if (session) forget(qc, { session })
      void navigate({ to: session ? "/sessions" : "/runs" })
    },
  })
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="sm:max-w-md"
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <DialogHeader>
          <DialogTitle>Delete this {what}?</DialogTitle>
          <DialogDescription>
            {what === "session" ? (
              <>
                {turns
                  ? `Its ${turns === 1 ? "turn is" : `${count(turns)} turns are`} removed from this server, with all runs, messages and logs.`
                  : "Its turns are removed from this server, with all runs, messages and logs."}{" "}
                Your app&apos;s own copy of the conversation is not touched.
              </>
            ) : (
              "The whole run is removed from this server: every part of it (a wait and what continued it), its messages, logs and approvals."
            )}{" "}
            This cannot be undone.
          </DialogDescription>
        </DialogHeader>
        {del.error && (
          <p role="alert" className="text-xs text-danger-foreground">
            {deleteError(what, del.error)}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Keep it
          </Button>
          <Button
            variant="destructive"
            disabled={del.isPending}
            onClick={() => del.mutate()}
          >
            {del.isPending ? "Deleting…" : `Delete ${what}`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
