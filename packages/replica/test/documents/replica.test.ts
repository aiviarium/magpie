// The replica against a table kept in memory: sync between clients, the order of writes, compaction,
// view-only subscribers and server-side edits.
import { describe, expect, test } from "bun:test"
import * as decoding from "lib0/decoding"
import * as encoding from "lib0/encoding"
import * as syncProtocol from "y-protocols/sync"
import * as Y from "yjs"
import type { BuiltinLink } from "../../src/builtins"
import { DEFAULT_TUNING, initialState, MSG, Replicas, Sub, type Tuning } from "../../src/documents/replica"
import { FRAGMENT, insertBlocks, paragraph, plainTextOf, text, toJSON } from "../../src/documents/schema"

const HEX = "0123456789abcdef0123456789abcdef"

class Table {
  snapshot?: Uint8Array
  snapSeq = 0
  updates: { seq: number; data: Uint8Array; by: string }[] = []
  index?: { title: string; text: string; mentions: string[] }
  versions: { kind: string; state: Uint8Array }[] = []
  appends = 0
  compactions = 0
  /** Slows appends, to see that writes stay in order. */
  delay = 0

  link(): BuiltinLink & { stop(): void } {
    const ac = new AbortController()
    const self = this
    return {
      async call(_facet: string, method: string, input?: unknown) {
        const i = input as Record<string, unknown>
        switch (method) {
          case "append": {
            if (self.delay) await Bun.sleep(Math.random() * self.delay)
            const seq = Math.max(self.snapSeq, ...self.updates.map((u) => u.seq)) + 1
            self.updates.push({ seq, data: i.data as Uint8Array, by: i.by as string })
            self.appends++
            return seq
          }
          case "compact":
            self.snapshot = i.state as Uint8Array
            self.snapSeq = i.upto as number
            self.updates = self.updates.filter((u) => u.seq > self.snapSeq)
            self.compactions++
            return self.updates.length + 1
          case "index":
            self.index = {
              title: i.title as string,
              text: i.text as string,
              mentions: i.mentions as string[],
            }
            return null
          case "saveVersion":
            self.versions.push({ kind: i.kind as string, state: i.state as Uint8Array })
            return null
          case "lastVersionAt":
            return 0
        }
        throw new Error(`no method ${method}`)
      },
      stream(_facet: string, method: string) {
        if (method !== "load") throw new Error(method)
        const rows = [
          ...(self.snapshot ? [{ seq: self.snapSeq, data: self.snapshot }] : []),
          ...self.updates.map((u) => ({ seq: u.seq, data: u.data })),
        ]
        return (async function* () {
          yield* rows
        })() as never
      },
      session: () => {
        throw new Error("no session")
      },
      stopping: ac.signal,
      log: () => {},
      stop: () => ac.abort(),
    }
  }
}

const tuning = (t: Partial<Tuning> = {}): Tuning => ({
  ...DEFAULT_TUNING,
  indexDelay: 5,
  indexMax: 20,
  idle: 60_000,
  ...t,
})

/** A client: a Y.Doc speaking y-protocols with a replica through a Sub. */
class Client {
  readonly doc = new Y.Doc()
  readonly sub: Sub
  readonly got: number[] = []
  constructor(
    private readonly replica: { receive(s: Sub, b: Uint8Array): void },
    principal: string,
    write: boolean,
  ) {
    this.sub = new Sub({ principal, name: principal }, write, async (b) => this.onMessage(b))
    this.doc.on("update", (u: Uint8Array, origin: unknown) => {
      if (origin === "server") return
      const e = encoding.createEncoder()
      encoding.writeVarUint(e, MSG.sync)
      syncProtocol.writeUpdate(e, u)
      this.replica.receive(this.sub, encoding.toUint8Array(e))
    })
  }
  private onMessage(b: Uint8Array) {
    const d = decoding.createDecoder(b)
    const type = decoding.readVarUint(d)
    this.got.push(type)
    if (type !== MSG.sync) return
    const e = encoding.createEncoder()
    encoding.writeVarUint(e, MSG.sync)
    const kind = syncProtocol.readSyncMessage(d, e, this.doc, "server")
    if (kind === syncProtocol.messageYjsSyncStep1) this.replica.receive(this.sub, encoding.toUint8Array(e))
  }
  /** Sends sync step 1, as a provider does on connect. */
  hello() {
    const e = encoding.createEncoder()
    encoding.writeVarUint(e, MSG.sync)
    syncProtocol.writeSyncStep1(e, this.doc)
    this.replica.receive(this.sub, encoding.toUint8Array(e))
  }
  type(s: string) {
    const f = this.doc.getXmlFragment(FRAGMENT)
    Y.transact(this.doc, () => insertBlocks(f, f.length, [paragraph([text(s)])]))
  }
  text(): string {
    return plainTextOf(toJSON(this.doc.getXmlFragment(FRAGMENT)))
  }
}

async function settled(c: Client[]) {
  for (let i = 0; i < 3; i++) {
    for (const x of c) await x.sub.drain()
    await Bun.sleep(1)
  }
}

describe("replica", () => {
  test("two clients converge and every update is written in order", async () => {
    const t = new Table()
    t.snapshot = initialState([])
    t.delay = 3
    const link = t.link()
    const rs = new Replicas(link, tuning())
    const r = await rs.get(HEX)
    const a = new Client(r, "user:a", true)
    const b = new Client(r, "user:b", true)
    r.join(a.sub)
    r.join(b.sub)
    a.hello()
    b.hello()
    await settled([a, b])
    for (let i = 0; i < 10; i++) {
      a.type(`a${i}`)
      b.type(`b${i}`)
    }
    await settled([a, b])
    await r.settle()
    expect(a.text()).toBe(b.text())
    expect(a.text()).toContain("a9")
    expect(a.text()).toContain("b9")
    expect(t.appends).toBe(20)
    const seqs = t.updates.map((u) => u.seq)
    expect(seqs).toEqual([...seqs].sort((x, y) => x - y))
    expect(new Set(t.updates.map((u) => u.by))).toEqual(new Set(["user:a", "user:b"]))

    // What was written loads again.
    await r.stop(true)
    const r2 = await new Replicas(t.link(), tuning()).get(HEX)
    expect(plainTextOf(toJSON(r2.fragment))).toBe(a.text())
    expect(t.index?.text).toBe(a.text())
    await r2.stop(false)
  })

  test("compacts after compactAfter appends and on a long load", async () => {
    const t = new Table()
    const link = t.link()
    let r = await new Replicas(link, tuning({ compactAfter: 1000 })).get(HEX)
    const a = new Client(r, "user:a", true)
    r.join(a.sub)
    for (let i = 0; i < 12; i++) a.type(`x${i}`)
    await settled([a])
    await r.settle()
    expect(t.updates.length).toBe(12)
    await r.stop(false)

    // Loading 12 rows past a threshold of 5 compacts at once.
    r = await new Replicas(t.link(), tuning({ compactAfter: 5 })).get(HEX)
    await r.settle()
    expect(t.compactions).toBe(1)
    expect(t.updates.length).toBe(0)
    const b = new Client(r, "user:b", true)
    r.join(b.sub)
    b.hello()
    for (let i = 0; i < 5; i++) b.type(`y${i}`)
    await settled([b])
    await r.settle()
    expect(t.compactions).toBe(2)
    expect(t.updates.length).toBe(0)
    await r.stop(false)
    const r3 = await new Replicas(t.link(), tuning()).get(HEX)
    expect(plainTextOf(toJSON(r3.fragment))).toContain("x11")
    expect(plainTextOf(toJSON(r3.fragment))).toContain("y4")
    await r3.stop(false)
  })

  test("a view-only subscriber is told so and its updates are dropped", async () => {
    const t = new Table()
    t.snapshot = initialState([])
    const r = await new Replicas(t.link(), tuning()).get(HEX)
    const w = new Client(r, "user:w", true)
    const v = new Client(r, "user:v", false)
    r.join(w.sub)
    r.join(v.sub)
    w.hello()
    v.hello()
    w.type("from w")
    await settled([w, v])
    v.type("from v")
    await settled([w, v])
    await r.settle()
    expect(v.got[0]).toBe(MSG.auth)
    expect(w.got).not.toContain(MSG.auth)
    expect(v.text()).toContain("from w")
    expect(w.text()).not.toContain("from v")
    expect(plainTextOf(toJSON(r.fragment))).not.toContain("from v")
    expect(t.updates.every((u) => u.by === "user:w")).toBe(true)
    await r.stop(false)
  })

  test("a server-side edit reaches the clients and answers once written", async () => {
    const t = new Table()
    t.snapshot = initialState([])
    t.delay = 5
    const r = await new Replicas(t.link(), tuning()).get(HEX)
    const a = new Client(r, "user:a", true)
    r.join(a.sub)
    a.hello()
    await settled([a])
    const n = await r.applyOps({ principal: "plugin:p", name: "P" }, [{ append: { markdown: "# Added" } }])
    expect(n).toBe(2)
    expect(t.updates.at(-1)?.by).toBe("plugin:p")
    await settled([a])
    expect(a.text()).toContain("Added")
    await r.applyOps({ principal: "plugin:p", name: "P" }, [{ replace: { text: "only" } }])
    await settled([a])
    expect(a.text()).toBe("only")
    // The same actor keeps one client ID.
    expect(Y.decodeStateVector(Y.encodeStateVector(r.doc)).size).toBe(2)
    await r.stop(false)
  })

  test("GoAway ends nothing written halfway", async () => {
    const t = new Table()
    t.snapshot = initialState([])
    t.delay = 5
    const link = t.link()
    const rs = new Replicas(link, tuning())
    const r = await rs.get(HEX)
    const a = new Client(r, "user:a", true)
    r.join(a.sub)
    for (let i = 0; i < 5; i++) a.type(`z${i}`)
    link.stop()
    await r.settle()
    expect(t.appends).toBe(5)
    await r.stop(false)
  })
})
