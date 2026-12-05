// rookery.ext.documents: what Go's rookery.documents asks of the documents' replica on the pipe session
// (platform/documents/replica.go). Go checks who may do what before it calls; this facet trusts it.
import {
  type CallContext,
  type Facet,
  FacetBuilder,
  field,
  type HandlerMap,
  optionalField,
  SparrowError,
  stream,
  T,
} from "@aiviarium/sparrow"
import type { BuiltinLink } from "../builtins"
import { blocksOf, type Content, convert, type EditOp, type Format, InvalidContent, render } from "./edit"
import {
  blocksOfState,
  DEFAULT_TUNING,
  initialState,
  type Replica,
  Replicas,
  Sub,
  type Tuning,
  type Who,
} from "./replica"

export const FACET = "rookery.ext.documents"

export function documentsFacet(id: number): Facet {
  const b = new FacetBuilder(FACET, "1.0.0").id(id)
  const read = b.struct("Read", [
    field("doc", T.string),
    field("format", T.string),
    optionalField("state", T.bytes),
  ])
  const rendered = b.struct("Rendered", [field("content", T.string), field("blocks", T.uint)])
  const edit = b.struct("Edit", [
    field("doc", T.string),
    field("who", T.string),
    field("name", T.string),
    field("ops", T.string),
  ])
  const conv = b.struct("Convert", [field("content", T.string), field("to", T.string)])
  const restore = b.struct("Restore", [
    field("doc", T.string),
    field("who", T.string),
    field("name", T.string),
    field("state", T.bytes),
  ])
  const s = b.service("Documents")
  s.method("sync", stream(T.bytes), stream(T.bytes))
  s.method("read", read, rendered)
  s.method("edit", edit, T.uint)
  s.method("convert", conv, T.string)
  s.method("initial", T.string, T.bytes, { idempotent: true })
  s.method("state", T.string, T.bytes, { idempotent: true })
  s.method("restore", restore, T.uint)
  s.method("close", T.string, T.unit)
  return b.build()
}

const HEX = /^[0-9a-f]{32}$/

function docOf(v: unknown): string {
  if (typeof v !== "string" || !HEX.test(v))
    throw new SparrowError("invalid_argument", "a document is named by 32 hex digits")
  return v
}

/** A text metadata value. */
function meta(md: unknown, key: string): string {
  const v = md instanceof Map ? md.get(key) : (md as Record<string, unknown> | undefined)?.[key]
  return typeof v === "string" ? v : ""
}

function parseJSON(s: string, what: string): unknown {
  try {
    return JSON.parse(s)
  } catch {
    throw new SparrowError("invalid_argument", `${what} is not JSON`)
  }
}

function format(v: unknown): Format {
  if (v === "markdown" || v === "prosemirror" || v === "text") return v
  throw new SparrowError(
    "invalid_argument",
    `a format is markdown, prosemirror or text, not ${JSON.stringify(v)}`,
  )
}

function contentText(c: Content): string {
  if ("markdown" in c) return c.markdown
  if ("text" in c) return c.text
  return JSON.stringify(c.prosemirror)
}

/** Answers the caller's mistakes with invalid_argument. */
async function guard<X>(f: () => X | Promise<X>): Promise<X> {
  try {
    return await f()
  } catch (e) {
    if (e instanceof InvalidContent) throw new SparrowError("invalid_argument", e.message)
    throw e
  }
}

const STOP = Symbol("stop")

export function documentsHandlers(
  link: BuiltinLink,
  tuning?: Partial<Tuning>,
): { handlers: HandlerMap; replicas: Replicas } {
  const replicas = new Replicas(link, { ...DEFAULT_TUNING, ...tuning })
  const who = (principal: unknown, name: unknown): Who => ({
    principal: String(principal ?? ""),
    name: String(name ?? ""),
  })

  async function sync(input: AsyncIterable<Uint8Array>, ctx: CallContext) {
    const hex = docOf(meta(ctx.metadata, "doc"))
    const sub = new Sub(
      who(meta(ctx.metadata, "who"), meta(ctx.metadata, "name")),
      meta(ctx.metadata, "write") === "1",
      (b) => ctx.send(b),
    )
    let r: Replica | undefined
    // Ends on GoAway, on Cancel, or when the replica drops the subscriber. The host's stopping signal outlives every
    // stream, so a listener left on it by each one that ended would pile up for as long as the host runs.
    const unlisten = new AbortController()
    const stop = new Promise<typeof STOP>((resolve) => {
      const done = () => resolve(STOP)
      if (link.stopping.aborted || ctx.signal.aborted) done()
      link.stopping.addEventListener("abort", done, { signal: unlisten.signal })
      ctx.signal.addEventListener("abort", done, { signal: unlisten.signal })
      sub.stopped.then(done)
    })
    const it = input[Symbol.asyncIterator]()
    try {
      r = await replicas.get(hex)
      r.join(sub)
      for (;;) {
        const next = await Promise.race([it.next(), stop])
        if (next === STOP || next.done) break
        try {
          r.receive(sub, next.value)
        } catch (e) {
          link.log(
            "debug",
            `document ${hex}: a bad sync message from ${sub.who.principal}: ${(e as Error)?.message ?? e}`,
          )
        }
      }
    } finally {
      unlisten.abort()
      r?.leave(sub)
      void it.return?.()
      await sub.drain()
      sub.end()
    }
  }

  const handlers: HandlerMap = {
    [FACET]: {
      sync: (input, ctx) => sync(input, ctx),
      read: (i: { doc: string; format: string; state?: Uint8Array }) =>
        guard(async () => {
          const f = format(i.format)
          const blocks = i.state ? blocksOfState(i.state) : (await replicas.get(docOf(i.doc))).blocks()
          return { content: contentText(render(blocks, f)), blocks: blocks.length }
        }),
      edit: (i: { doc: string; who: string; name: string; ops: string }) =>
        guard(async () => {
          const ops = parseJSON(i.ops, "ops") as EditOp[]
          if (!Array.isArray(ops)) throw new InvalidContent("ops is a list")
          const r = await replicas.get(docOf(i.doc))
          return r.applyOps(who(i.who, i.name), ops)
        }),
      convert: (i: { content: string; to: string }) =>
        guard(() => JSON.stringify(convert(parseJSON(i.content, "content") as Content, format(i.to)))),
      initial: (s: string) =>
        guard(() => initialState(s ? blocksOf(parseJSON(s, "content") as Content) : [])),
      state: async (hex: string) => (await replicas.get(docOf(hex))).state(),
      restore: (i: { doc: string; who: string; name: string; state: Uint8Array }) =>
        guard(async () => (await replicas.get(docOf(i.doc))).restore(who(i.who, i.name), i.state)),
      close: async (hex: string) => {
        await replicas.close(docOf(hex))
        return null
      },
    },
  }
  return { handlers, replicas }
}
