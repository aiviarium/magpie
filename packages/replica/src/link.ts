// What the replica reaches of its pipe session with magpie serve.
import type { CallOptions, ClientCall, Session } from "@aiviarium/sparrow"

/** The pipe session, as the documents' replica uses it. */
export interface Link {
  /** A unary call of a facet Go serves on the pipe session. */
  call(facet: string, method: string, input?: unknown, opts?: CallOptions): Promise<unknown>
  /** A streaming call of a facet Go serves. */
  stream(facet: string, method: string, input?: unknown, opts?: CallOptions): ClientCall
  /** The session, for what call and stream do not cover. */
  session(): Session
  /** Aborted when Go sends GoAway: long streams end, after their pending writes. */
  readonly stopping: AbortSignal
  log(level: "debug" | "info" | "warn" | "error", message: string): void
}
