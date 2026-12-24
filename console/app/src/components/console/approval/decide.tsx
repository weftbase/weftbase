import { useMutation, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import { Textarea } from "@/components/ui/textarea"
import {
  afterDecision,
  cameLate,
  decide,
  refusedText,
} from "@/lib/api/approvals"
import type { Decision, DecisionInput } from "@/lib/api/approvals"
import { wasRefused } from "@/lib/api/errors"
import { api } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import type { Approval, ApprovalContext } from "@/lib/api/types"
import { argsSummary } from "@/lib/approval-view"

import { noText, yesText } from "./words"

export type Drawn = Pick<Approval, "id" | "tool" | "args" | "args_sha256">

/** How long a question is there before it takes an answer. The focus and
 * the pointer are on its yes at once, so the second press of a double
 * click, or of Enter pressed twice, would be one. Systems count two
 * presses within half a second as one double click; to read the question
 * takes longer. */
const READ_MS = 500

/** Where the reading is that says what is recorded, after an answer whose
 * fate only the record knows. */
type Lookup = "reading" | "failed" | "read"

/** useDecision: what is being asked of the person, and the sending of
 * the answer: to the approval as it was drawn, never to what it became. */
export function useDecision(drawn: Drawn, onDecided: (a: Approval) => void) {
  const qc = useQueryClient()
  const [asking, setAsking] = React.useState<Decision>()
  const [text, setText] = React.useState("")
  /** The button that opened the last question. */
  const [from, setFrom] = React.useState<Decision>()
  // Set at once: isPending shows on the next render, after a second key
  // may already have arrived.
  const sending = React.useRef(false)
  const askedAt = React.useRef(0)
  const [lookup, setLookup] = React.useState<Lookup>()
  const stale = () => {
    for (const key of afterDecision)
      void qc.invalidateQueries({ queryKey: key })
  }
  const look = async () => {
    setLookup("reading")
    try {
      // A read of its own: one that is under way may have begun before.
      const now = await api.approval(drawn.id)
      qc.setQueryData(q.approval(drawn.id).queryKey, now)
      // The question is there again, with the focus on its yes.
      askedAt.current = performance.now()
      setLookup("read")
      if (now.status !== "pending") stale()
    } catch {
      setLookup("failed")
    }
  }
  const m = useMutation({
    mutationFn: (d: DecisionInput) => decide(drawn, d),
    // Never kept for later: a yes is for now.
    networkMode: "always",
    onSuccess: onDecided,
    onError: (e) => {
      if (!wasRefused(e) || cameLate(e)) void look()
    },
    onSettled: () => {
      sending.current = false
      stale()
    },
  })
  const unsure = lookup === "reading" || lookup === "failed"
  return {
    asking,
    from,
    text,
    setText,
    error: m.error,
    busy: m.isPending,
    lookup,
    /** Whether the last answer counted is not known. */
    unsure,
    look: () => void look(),
    ask(d: Decision) {
      if (sending.current || unsure) return
      if (d !== from) setText("")
      askedAt.current = performance.now()
      setFrom(d)
      setAsking(d)
      setLookup(undefined)
      m.reset()
    },
    back() {
      if (!sending.current && !unsure) setAsking(undefined)
    },
    send() {
      if (!asking || sending.current) return
      const now = performance.now()
      if (now - askedAt.current < READ_MS) {
        // It counts from the last one: a run of presses is no answer.
        askedAt.current = now
        return
      }
      if (asking === "resolve" && text.trim() === "") return
      sending.current = true
      setLookup(undefined)
      m.mutate({
        decision: asking,
        reason: asking === "deny" ? text.trim() : undefined,
        content: asking === "resolve" ? text : undefined,
      })
    },
  }
}

/** fateOf: what is known of an answer that was sent and got no yes.
 * `waits`: the card still shows the call as one that waits. */
export function fateOf(
  { error, lookup }: Pick<ReturnType<typeof useDecision>, "error" | "lookup">,
  waits: boolean
): string | undefined {
  if (!error) return undefined
  if (cameLate(error))
    return !waits
      ? "Your answer did not count: it came after this one."
      : `Your answer did not count: the call did not wait any more. ${lookup === "failed" ? "What was decided could not be read." : "Reading what was decided…"}`
  if (wasRefused(error)) return refusedText(error)
  if (lookup === "reading")
    return "No reply came to your answer. Reading whether your answer counted…"
  if (lookup === "failed")
    return "It is not known whether your answer counted: no reply came to it, and the call could not be read. It may have counted."
  return waits
    ? "No reply came to your answer, and none is recorded so far. The call still waits: you can send it again."
    : "No reply came to your answer. This is what is recorded:"
}

const Key = ({ children }: { children: string }) => (
  <Kbd size="sm" aria-hidden className="py-0">
    {children}
  </Kbd>
)

/** DecideFoot: what a yes and a no do, the buttons, and the question that
 * comes before anything is sent. */
export function DecideFoot({
  of,
  drawn,
  agent,
  others,
}: {
  of: ReturnType<typeof useDecision>
  drawn: Drawn
  agent: string
  /** undefined: nobody could read them. */
  others: ApprovalContext["others"] | undefined
}) {
  const { tool } = drawn
  const yes = yesText(tool, others)
  const no = noText(agent, others)
  // A button that cannot be pressed now keeps the focus it has.
  const off = of.busy
    ? { "aria-disabled": true, className: "opacity-50" }
    : undefined
  const fate = fateOf(of, true)
  const error = fate && (
    <p role="alert" className="text-sm text-danger-foreground">
      {fate}
    </p>
  )
  if (of.unsure) {
    const reading = of.lookup === "reading"
    return (
      <div role="group" aria-label="Your decision" className="grid gap-2">
        {error}
        <Row>
          <Button
            autoFocus
            aria-disabled={reading}
            className={reading ? "opacity-50" : undefined}
            onClick={() => {
              if (!reading) of.look()
            }}
          >
            {reading ? "Looking…" : "Look again"}
          </Button>
        </Row>
      </div>
    )
  }
  const back = (
    <Button variant="ghost" {...off} onClick={of.back}>
      Back <Key>Esc</Key>
    </Button>
  )
  if (of.asking === "approve")
    return (
      <Question label={`Approve ${tool}`}>
        <p className="text-sm font-medium">{yes}</p>
        <p className="max-h-32 overflow-y-auto font-mono text-xs break-words">
          {argsSummary(drawn.args) || "no arguments"}
        </p>
        {error}
        <Row>
          <Button autoFocus {...off} onClick={of.send}>
            {of.busy ? "Sending…" : "Yes, run it"} <Key>Enter</Key>
          </Button>
          {back}
        </Row>
      </Question>
    )
  if (of.asking) {
    const deny = of.asking === "deny"
    const empty = !deny && of.text.trim() === ""
    return (
      <Question label={deny ? `Refuse ${tool}` : `Give the result of ${tool}`}>
        <p className="text-sm font-medium">
          {deny
            ? no
            : `${tool} does not run. ${agent} reads your text instead.`}
        </p>
        <label className="flex flex-col gap-1 text-xs text-muted-foreground">
          {deny
            ? `Why? You can leave it empty. ${agent} reads it.`
            : `What ${agent} reads as the result`}
          <Textarea
            autoFocus
            readOnly={of.busy}
            value={of.text}
            onChange={(e) => of.setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== "Enter" || !(e.ctrlKey || e.metaKey)) return
              e.preventDefault()
              of.send()
            }}
            className={
              deny
                ? "min-h-14 text-foreground"
                : "min-h-14 font-mono text-xs text-foreground"
            }
          />
        </label>
        {error}
        <Row>
          <Button
            variant={deny ? "destructive" : "default"}
            {...off}
            disabled={empty}
            onClick={of.send}
          >
            {of.busy ? "Sending…" : deny ? "No, refuse it" : "Send the result"}{" "}
            <Key>Ctrl Enter</Key>
          </Button>
          {back}
        </Row>
      </Question>
    )
  }
  const open = (d: Decision) => ({
    // Back from its question, the focus is on the button again.
    autoFocus: of.from === d,
    onClick: () => of.ask(d),
  })
  return (
    <div role="group" aria-label="Your decision" className="grid gap-2.5">
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-0.5 text-sm">
        <dt className="font-semibold">Yes</dt>{" "}
        <dd className="text-muted-foreground">{yes}</dd>{" "}
        <dt className="font-semibold">No</dt>{" "}
        <dd className="text-muted-foreground">{no}</dd>
      </dl>
      {error}
      <Row>
        <Button {...open("approve")}>
          Approve <Key>a</Key>
        </Button>
        <Button variant="secondary" {...open("deny")}>
          Refuse <Key>d</Key>
        </Button>
        <Button variant="ghost" {...open("resolve")}>
          Give the result yourself
        </Button>
      </Row>
    </div>
  )
}

const Question = (p: { label: string; children: React.ReactNode }) => (
  <div role="group" aria-label={p.label} className="grid gap-2">
    {p.children}
  </div>
)

const Row = ({ children }: { children: React.ReactNode }) => (
  <div className="flex flex-wrap items-center gap-2">{children}</div>
)
