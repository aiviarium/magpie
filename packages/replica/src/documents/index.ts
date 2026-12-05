// The documents' built-in host half: the Yjs replica of rookery.documents, with its conversions and
// server-side edits. Go keeps the tables and decides who may do what (platform/documents).
import type { Builtin } from "../builtins"
import { documentsFacet, documentsHandlers, FACET } from "./facet"
import type { Tuning } from "./replica"

/** The built-in, with tuning for tests. */
export function documentsBuiltin(tuning?: Partial<Tuning>): Builtin {
  return {
    name: "documents",
    facets: (id) => [documentsFacet(id(FACET))],
    handlers: (link) => documentsHandlers(link, tuning).handlers,
  }
}

export const documents = documentsBuiltin()
