/** pressOnce: Enter and Space held down press a button or a row once, on
 * every page; the browser would press it again and again. In a text box
 * they still repeat, but never what sends it (Enter with Ctrl or ⌘). */
export function pressOnce(e: KeyboardEvent) {
  if (!e.repeat || (e.key !== "Enter" && e.key !== " ")) return
  const box = (e.target as Element | null)?.tagName
  const writes = box === "TEXTAREA" || (box === "INPUT" && e.key === " ")
  if (writes && !e.metaKey && !e.ctrlKey) return
  e.preventDefault()
  e.stopImmediatePropagation()
}
