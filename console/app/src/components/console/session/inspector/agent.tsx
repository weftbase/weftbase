import { Facts, Fold, Muted, Text } from "@/components/console/run/fold"
import { StatusBadge } from "@/components/console/status"
import { Button } from "@/components/ui/button"
import type { FamilyNode } from "@/lib/api/types"
import { cost, costNote, count, dateTime, tokens } from "@/lib/format"

import { placeOf } from "../family"
import { RecordedError } from "../recorded-error"
import { useWorkspace } from "../workspace-context"
import { Frame } from "./frame"

/** InspectAgent: one of the agents that worked together: what it was
 * asked, what it gave back, and the way to its steps. */
export function InspectAgent({
  nodes,
  node: n,
}: {
  nodes: readonly FamilyNode[]
  node: FamilyNode
}) {
  const { visit } = useWorkspace()
  const { input_tokens: sent, output_tokens: wrote } = n.usage
  return (
    <Frame
      title={n.agent}
      hint={n.kind === "session" ? "a session" : "a run"}
      state={<StatusBadge state={n.status} session={n.kind === "session"} />}
    >
      <div className="border-b px-3 py-2.5">
        <Button
          size="sm"
          variant="secondary"
          onClick={() => visit(placeOf(nodes, n), "detail")}
        >
          Show its steps
        </Button>
      </div>
      <Fold title="Asked">
        {n.asked ? (
          <>
            <Text>{n.asked}</Text>
            {n.asked.length >= 500 && <Muted>This is the beginning.</Muted>}
          </>
        ) : (
          <Muted>It was not recorded.</Muted>
        )}
      </Fold>
      {n.parent !== null && (
        <Fold title="Gave back">
          {n.answered ? (
            n.status === "failed" ? (
              <div className="text-sm text-danger-foreground">
                <RecordedError error={n.answered} />
              </div>
            ) : (
              <Text>{n.answered}</Text>
            )
          ) : (
            <Muted>
              {n.finished ? "Nothing is recorded." : "Nothing yet."}
            </Muted>
          )}
        </Fold>
      )}
      <Fold title="Figures">
        <Facts
          rows={[
            ["Started", dateTime(n.started)],
            ["Ended", n.finished && dateTime(n.finished)],
            [
              "Its own tokens",
              sent + wrote > 0 && `${tokens(sent)} in, ${tokens(wrote)} out`,
            ],
            [
              "Its own cost",
              sent + wrote > 0 && (n.cost_known ? cost(n) : "not known"),
            ],
            ["About the cost", sent + wrote > 0 && costNote(n)],
            ["Issues", n.issues > 0 && count(n.issues)],
          ]}
        />
      </Fold>
    </Frame>
  )
}
