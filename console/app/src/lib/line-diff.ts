export interface DiffLine {
  text: string
  change?: "added" | "removed"
}

/** Above this many pairs of lines the two texts are not lined up: all of
 * the one, then all of the other. */
const MOST = 4_000_000

/** lineDiff: two texts line by line, by their longest common lines. */
export function lineDiff(before: string, after: string): DiffLine[] {
  const a = before.split("\n")
  const b = after.split("\n")
  const out: DiffLine[] = []
  const removed = (text: string) => out.push({ text, change: "removed" })
  const added = (text: string) => out.push({ text, change: "added" })
  if (a.length * b.length > MOST) {
    a.forEach(removed)
    b.forEach(added)
    return out
  }
  // common[i][j]: how many lines a[i…] and b[j…] share, in order.
  const common = Array.from(
    { length: a.length + 1 },
    () => new Uint32Array(b.length + 1)
  )
  for (let i = a.length - 1; i >= 0; i--)
    for (let j = b.length - 1; j >= 0; j--)
      common[i][j] =
        a[i] === b[j]
          ? common[i + 1][j + 1] + 1
          : Math.max(common[i + 1][j], common[i][j + 1])
  let i = 0
  let j = 0
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      out.push({ text: a[i++] })
      j++
    } else if (
      j >= b.length ||
      (i < a.length && common[i + 1][j] >= common[i][j + 1])
    )
      removed(a[i++])
    else added(b[j++])
  }
  return out
}
