// The documents facet's handlers called directly: what a sync stream leaves behind when it ends.
import { describe, expect, test } from "bun:test"
import { getEventListeners } from "node:events"
import type { CallContext } from "@aiviarium/sparrow"
import type { BuiltinLink } from "../../src/builtins"
import { documentsHandlers, FACET } from "../../src/documents/facet"
import { initialState } from "../../src/documents/replica"

const HEX = "0123456789abcdef0123456789abcdef"

const listeners = (s: AbortSignal) => getEventListeners(s, "abort").length

function link(stopping: AbortSignal): BuiltinLink {
  return {
    async call(_facet, method) {
      if (method === "lastVersionAt") return 0
      return null
    },
    stream() {
      return (async function* () {
        yield { seq: 0, data: initialState([]) }
      })() as never
    },
    session: () => {
      throw new Error("no session")
    },
    stopping,
    log: () => {},
  }
}

const syncOf = (handlers: object) =>
  (handlers as Record<string, { sync: (i: AsyncIterable<Uint8Array>, c: CallContext) => Promise<void> }>)[
    FACET
  ]!.sync

function context(call: AbortController) {
  return {
    signal: call.signal,
    metadata: { doc: HEX, who: "user:a", name: "A", write: "1" },
    send: async () => {},
  } as unknown as CallContext
}

describe("sync", () => {
  test("streams that end leave no listener on the host's stopping signal", async () => {
    const host = new AbortController()
    const { handlers, replicas } = documentsHandlers(link(host.signal))
    const sync = syncOf(handlers)
    // The first stream opens the document's replica, which listens for the host stopping for as long as it is open.
    await sync((async function* () {})(), context(new AbortController()))
    const open = listeners(host.signal)
    for (let i = 0; i < 5; i++) {
      // The caller ends its half at once, as a client that closes does.
      await sync((async function* () {})(), context(new AbortController()))
    }
    expect(listeners(host.signal)).toBe(open)
    await replicas.close(HEX)
  })

  test("a stream cancelled while it is open ends and leaves none either", async () => {
    const host = new AbortController()
    const { handlers, replicas } = documentsHandlers(link(host.signal))
    const sync = syncOf(handlers)
    await sync((async function* () {})(), context(new AbortController()))
    const before = listeners(host.signal)
    const call = new AbortController()
    const never = new Promise<Uint8Array>(() => {})
    const done = sync(
      (async function* () {
        yield await never
      })(),
      context(call),
    )
    // The stream is open once its listener is on: wait for that, with a bound.
    for (let i = 0; i < 100 && listeners(host.signal) === before; i++) await Promise.resolve()
    expect(listeners(host.signal)).toBe(before + 1)
    call.abort()
    await done
    expect(listeners(host.signal)).toBe(before)
    await replicas.close(HEX)
  })
})
