// Who did something, said once and the same way everywhere: "someone
// signed in here", "operator op_maria", "Support desk (API key)", "API key
// …4HH1", "system". Every screen that prints an actor uses actorText. It
// never says "you": all who sign in are one operator to the server.

export interface ActorLike {
  kind?: string
  id?: string
  /** What a key is called, when the server says. */
  name?: string
}

/** actorText names an actor. An "operator op_1" / "key key_1" string (as
 * some records carry it) is read the same way. undefined when nobody is
 * named. */
export function actorText(
  actor: ActorLike | string | null | undefined
): string | undefined {
  if (!actor) return undefined
  let a: ActorLike
  if (typeof actor === "string") {
    const [kind, ...rest] = actor.trim().split(/\s+/)
    a =
      rest.length > 0 && ["operator", "key", "system"].includes(kind)
        ? { kind, id: rest.join(" ") }
        : kind === "system"
          ? { kind }
          : { id: actor.trim() }
  } else a = actor
  if (a.kind === "system") return "system"
  if (!a.id) return undefined
  if (a.kind === "key")
    return a.name
      ? `${a.name} (API key)`
      : `API key …${a.id.length > 4 ? a.id.slice(-4) : a.id}`
  // An operator whose id is the word itself has no name to add.
  if (a.kind === "operator")
    return a.id === "operator" ? "someone signed in here" : `operator ${a.id}`
  return a.id
}
