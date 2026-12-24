import { useQuery } from "@tanstack/react-query"
import { Link } from "@tanstack/react-router"
import { HourglassIcon } from "lucide-react"
import * as React from "react"

import { q } from "@/lib/api/queries"
import { count } from "@/lib/format"

/** WaitNotice: how many calls wait for a decision here, in the top bar of
 * every page. A screen reader hears of more of them, once, not of fewer. */
export function WaitNotice() {
  const n = useQuery(q.approvals({ status: "pending", limit: 1 })).data?.pending
  const text = n ? `${count(n)} ${n === 1 ? "waits" : "wait"} for you` : ""
  const was = React.useRef(0)
  const [heard, setHeard] = React.useState("")
  React.useEffect(() => {
    if (n === undefined) return
    setHeard(n > was.current ? text : "")
    was.current = n
  }, [n, text])
  return (
    <div className="flex-none">
      <p role="status" className="sr-only">
        {heard}
      </p>
      {n !== undefined && n > 0 && (
        <Link
          to="/approvals"
          aria-label={text}
          className="inline-flex h-7 items-center gap-1.5 rounded-input border border-warning/40 bg-warning-muted px-2 text-sm font-medium whitespace-nowrap text-warning-foreground outline-none hover:border-warning focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
        >
          <HourglassIcon aria-hidden className="size-3.5" />
          {count(n)}{" "}
          <span className="max-[720px]:hidden">
            {n === 1 ? "waits" : "wait"} for you
          </span>
        </Link>
      )}
    </div>
  )
}
