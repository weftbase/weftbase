import { Inline, Text } from "@/components/console/run/fold"

import { reasonOf } from "./model"

/** RecordedError: why something failed, without what the page says
 * itself, and one click away the error word for word. */
export function RecordedError({ error }: { error: string }) {
  const reason = reasonOf(error)
  return (
    <>
      <p className="break-words whitespace-pre-wrap">{reason ?? error}</p>
      {reason !== error && (
        <Inline label="As recorded">
          <Text mono>{error}</Text>
        </Inline>
      )}
    </>
  )
}
