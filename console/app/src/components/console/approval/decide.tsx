import { useMutation, useQueryClient } from "@tanstack/react-query"
import * as React from "react"

import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import { Textarea } from "@/components/ui/textarea"
import { afterDecision, decide, decisionError } from "@/lib/api/approvals"
import type { Decision, DecisionInput } from "@/lib/api/approvals"
import type { Approval, ApprovalContext } from "@/lib/api/types"
import { argsSummary } from "@/lib/approval-view"

import { noText, yesText } from "./words"

export type Drawn = Pick<Approval, "id" | "tool" | "args" | "args_sha256">

/** Two clicks closer than this are one double click. */
const DOUBLE_CLICK_MS = 500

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
  const m = useMutation({
    mutationFn: (d: DecisionInput) => decide(drawn, d),
    onSuccess: onDecided,
    onSettled: () => {
      sending.current = false
      for (const key of afterDecision)
        void qc.invalidateQueries({ queryKey: key })
    },
  })
  return {
    asking,
    from,
    text,
    setText,
    error: m.error,
    busy: m.isPending,
    ask(d: Decision) {
      if (sending.current) return
      if (d !== from) setText("")
      askedAt.current = Date.now()
      setFrom(d)
      setAsking(d)
      m.reset()
    },
    back() {
      if (!sending.current) setAsking(undefined)
    },
    /** `clicks`: how many the pointer made; a key makes none. */
    send(clicks = 0) {
      if (!asking || sending.current) return
      // The yes comes up under the pointer: the second half of a double
      // click on "Approve" is no answer to it.
      if (clicks > 0 && Date.now() - askedAt.current < DOUBLE_CLICK_MS) return
      if (asking === "resolve" && text.trim() === "") return
      sending.current = true
      m.mutate({
        decision: asking,
        reason: asking === "deny" ? text.trim() : undefined,
        content: asking === "resolve" ? text : undefined,
      })
    },
  }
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
  const error = of.error && (
    <p role="alert" className="text-sm text-danger-foreground">
      {decisionError(of.error)}
    </p>
  )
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
          <Button autoFocus {...off} onClick={(e) => of.send(e.detail)}>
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
            onClick={(e) => of.send(e.detail)}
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

/** A key held down presses a button once: the yes comes up under it. */
const Row = ({ children }: { children: React.ReactNode }) => (
  <div
    className="flex flex-wrap items-center gap-2"
    onKeyDown={(e) => {
      if (e.repeat && e.key === "Enter") e.preventDefault()
    }}
  >
    {children}
  </div>
)
