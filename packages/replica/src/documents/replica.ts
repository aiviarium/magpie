// The live documents: one Yjs replica for each open document, kept in rookery serve's tables through
// the rookery.doctable facet Go serves on the pipe session. Ported from rust-final:crates/rookery-documents/src/live.rs,
// with what spike 7 taught:
//
//   - A replica loads its rows as a stream and applies them one by one in one transaction (merging the
//     updates first is quadratic), and compacts at once when it loaded more than compactAfter of them.
//   - An update is broadcast to the other subscribers first and then written, in the order it came, one
//     append after another. A live client's update is saved once its append returns; a server-side edit
//     answers only after that. Every compactAfter appends, the state is written as the snapshot.
//   - The sync streams end when Go sends GoAway, once their pending writes are done.
//
// A replica nobody uses for idle ms writes its indexes, saves a version if one is due, compacts and
// stops; it loads again from the tables when someone opens it.
import * as decoding from "lib0/decoding"
import * as encoding from "lib0/encoding"
import * as authProtocol from "y-protocols/auth"
import * as awarenessProtocol from "y-protocols/awareness"
import * as syncProtocol from "y-protocols/sync"
import * as Y from "yjs"
import type { BuiltinLink } from "../builtins"
import { applyEdits, type EditOp } from "./edit"
import {
  contentOf,
  FRAGMENT,
  insertBlocks,
  type PMNode,
  paragraph,
  plainTextOf,
  references,
  titleOf,
  toJSON,
} from "./schema"

/** The table facet Go serves (platform/documents/table.go). */
export const TABLE = "rookery.doctable"

/** The outer y-protocols message types. */
export const MSG = { sync: 0, awareness: 1, auth: 2, queryAwareness: 3 } as const

export interface Tuning {
  /** Writes the snapshot after this many appends, and on load past this many rows. */
  compactAfter: number
  /** Writes the indexes this long after the last change… */
  indexDelay: number
  /** …or this long after the first one not indexed yet, when changes keep coming. */
  indexMax: number
  /** Stops a replica nobody used for this long. */
  idle: number
  /** Saves an automatic version at most this often, when the content changed. */
  versionEvery: number
}

export const DEFAULT_TUNING: Tuning = {
  compactAfter: 200,
  indexDelay: 800,
  indexMax: 4_000,
  idle: 30_000,
  versionEvery: 600_000,
}

/** Who acts on a document. */
export interface Who {
  principal: string
  name: string
}

/** A stable Yjs client ID for an actor's server-side edits, so they don't grow the state vector. */
export function clientIdOf(principal: string): number {
  let h = 0x811c9dc5
  for (let i = 0; i < principal.length; i++) {
    h ^= principal.charCodeAt(i)
    h = Math.imul(h, 0x01000193) >>> 0
  }
  return h === 0 ? 1 : h
}

/** One subscriber: a sync stream. */
export class Sub {
  private out: Promise<void> = Promise.resolve()
  /** awareness client IDs this subscriber set. */
  readonly clients = new Set<number>()
  closed = false
  private stop!: () => void
  /** Resolves when the replica ends this subscriber (close, or the replica stopped). */
  readonly stopped = new Promise<void>((r) => {
    this.stop = r
  })

  constructor(
    readonly who: Who,
    readonly write: boolean,
    private readonly sendItem: (b: Uint8Array) => Promise<void>,
  ) {}

  /** Queues one message, sent after the ones before. */
  send(b: Uint8Array) {
    if (this.closed) return
    this.out = this.out.then(() => (this.closed ? undefined : this.sendItem(b))).catch(() => this.end())
  }

  /** Waits until what was queued is sent. */
  drain(): Promise<void> {
    return this.out
  }

  end() {
    this.closed = true
    this.stop()
  }
}

type Origin = "load" | Sub | { who: Who }

const message = (type: number, write: (e: encoding.Encoder) => void): Uint8Array => {
  const e = encoding.createEncoder()
  encoding.writeVarUint(e, type)
  write(e)
  return encoding.toUint8Array(e)
}

/** One open document. */
export class Replica {
  readonly doc = new Y.Doc({ gc: true })
  readonly awareness: awarenessProtocol.Awareness
  readonly subs = new Set<Sub>()
  /** The seq of the last row written. */
  private seq = 0
  /** Rows written since the snapshot. */
  private pending = 0
  /** Appends queued since the last compaction was queued. */
  private queued = 0
  /** Appends and compactions, one after another. */
  private chain: Promise<unknown> = Promise.resolve()
  private failed: unknown
  private indexTimer?: ReturnType<typeof setTimeout>
  private firstUnindexed = 0
  private idleTimer?: ReturnType<typeof setTimeout>
  private changedSinceVersion = false
  private lastVersionAt = 0
  private edits: Promise<unknown> = Promise.resolve()
  stopped = false

  constructor(
    readonly hex: string,
    private readonly link: BuiltinLink,
    private readonly tuning: Tuning,
    private readonly onStop: (r: Replica) => void,
  ) {
    this.awareness = new awarenessProtocol.Awareness(this.doc)
    this.awareness.setLocalState(null)
    this.doc.on("update", (u: Uint8Array, origin: Origin) => this.updated(u, origin))
    this.awareness.on("update", ({ added, updated, removed }: Record<string, number[]>, origin: unknown) =>
      this.awarenessChanged([...added, ...updated, ...removed], origin),
    )
  }

  /** Loads the rows: the snapshot, then each update after it, applied in one transaction. */
  async load() {
    const rows: { seq: number; data: Uint8Array }[] = []
    for await (const r of this.link.stream(TABLE, "load", this.hex))
      rows.push(r as { seq: number; data: Uint8Array })
    Y.transact(
      this.doc,
      () => {
        for (const r of rows) Y.applyUpdate(this.doc, r.data, "load")
      },
      "load",
    )
    if (rows.length) this.seq = Number(rows[rows.length - 1].seq)
    this.pending = Math.max(0, rows.length - 1)
    this.queued = this.pending
    const at = await this.link.call(TABLE, "lastVersionAt", this.hex)
    this.lastVersionAt = Number(at ?? 0)
    if (this.queued > this.tuning.compactAfter) this.compact().catch(() => {})
    this.touch()
  }

  get fragment(): Y.XmlFragment {
    return this.doc.getXmlFragment(FRAGMENT)
  }

  /** The live state, in Yjs's update format. */
  state(): Uint8Array {
    return Y.encodeStateAsUpdate(this.doc)
  }

  blocks(): PMNode[] {
    return contentOf(toJSON(this.fragment))
  }

  // --- writes -------------------------------------------------------------------------------------

  private updated(u: Uint8Array, origin: Origin) {
    if (origin === "load") return
    // Broadcast first: the others see it before it is written.
    const msg = message(MSG.sync, (e) => syncProtocol.writeUpdate(e, u))
    for (const s of this.subs) if (s !== origin) s.send(msg)
    const by =
      origin instanceof Sub
        ? origin.who.principal
        : typeof origin === "object" && origin
          ? origin.who.principal
          : ""
    this.enqueue(async () => {
      const seq = await this.link.call(TABLE, "append", { doc: this.hex, data: u, by })
      this.seq = Number(seq)
      this.pending++
    }).catch(() => {})
    this.changedSinceVersion = true
    if (++this.queued >= this.tuning.compactAfter) this.compact().catch(() => {})
    this.scheduleIndex()
    this.touch()
  }

  /** Runs f after what is queued. A failed write fails the replica: it stops, and loads again when opened. */
  private enqueue(f: () => Promise<void>): Promise<unknown> {
    const p = this.chain.then(async () => {
      if (this.failed) throw this.failed
      try {
        await f()
      } catch (e) {
        this.failed = e
        this.link.log(
          "error",
          `document ${this.hex}: a write failed, so the replica stops: ${(e as Error)?.message ?? e}`,
        )
        queueMicrotask(() => this.stop(false))
        throw e
      }
    })
    this.chain = p.catch(() => {})
    return p
  }

  /** Writes the state as the snapshot, once the writes before are done. */
  compact(): Promise<unknown> {
    this.queued = 0
    return this.enqueue(async () => {
      if (this.pending === 0) return
      const state = Y.encodeStateAsUpdate(this.doc)
      await this.link.call(TABLE, "compact", { doc: this.hex, state, upto: this.seq })
      this.pending = 0
    })
  }

  /** Waits for every write queued. */
  async settle() {
    await this.chain
    if (this.failed) throw this.failed
  }

  // --- indexes and versions -----------------------------------------------------------------------

  private scheduleIndex() {
    const now = Date.now()
    if (!this.firstUnindexed) this.firstUnindexed = now
    if (this.indexTimer) clearTimeout(this.indexTimer)
    const wait = Math.max(
      0,
      Math.min(this.tuning.indexDelay, this.firstUnindexed + this.tuning.indexMax - now),
    )
    this.indexTimer = setTimeout(() => {
      this.index().catch((e) =>
        this.link.log("warn", `document ${this.hex}: indexing failed: ${(e as Error)?.message ?? e}`),
      )
    }, wait)
  }

  /** Writes the indexes now, and saves an automatic version when one is due. */
  async index() {
    if (this.indexTimer) clearTimeout(this.indexTimer)
    this.indexTimer = undefined
    this.firstUnindexed = 0
    const blocks = this.blocks()
    const root: PMNode = { type: "doc", content: blocks }
    await this.link.call(TABLE, "index", {
      doc: this.hex,
      title: titleOf(blocks),
      text: plainTextOf(root),
      mentions: references(root),
    })
    if (this.changedSinceVersion && Date.now() - this.lastVersionAt >= this.tuning.versionEvery) {
      await this.settle()
      await this.link.call(TABLE, "saveVersion", {
        doc: this.hex,
        kind: "auto",
        name: "",
        state: Y.encodeStateAsUpdate(this.doc),
        by: "",
      })
      this.lastVersionAt = Date.now()
      this.changedSinceVersion = false
    }
  }

  /** Writes the indexes and compacts now. */
  async flush() {
    await this.settle()
    await this.index()
    await this.compact()
    await this.settle()
  }

  // --- idle ---------------------------------------------------------------------------------------

  /** Restarts the idle timer, which runs only while nobody subscribes. */
  touch() {
    if (this.idleTimer) clearTimeout(this.idleTimer)
    this.idleTimer = undefined
    if (this.subs.size || this.stopped) return
    this.idleTimer = setTimeout(() => {
      this.stop(true).catch(() => {})
    }, this.tuning.idle)
  }

  /** Stops the replica, finishing its writes first when finish is true. */
  async stop(finish: boolean) {
    if (this.stopped) return
    this.stopped = true
    this.onStop(this)
    if (this.idleTimer) clearTimeout(this.idleTimer)
    for (const s of this.subs) s.end()
    this.subs.clear()
    try {
      if (finish && !this.failed) await this.flush()
    } finally {
      if (this.indexTimer) clearTimeout(this.indexTimer)
      this.awareness.destroy()
      this.doc.destroy()
    }
  }

  // --- sync ---------------------------------------------------------------------------------------

  /** Adds a subscriber and sends it the first messages: the read-only notice, sync step 1, the presence. */
  join(sub: Sub) {
    this.subs.add(sub)
    this.touch()
    if (!sub.write) sub.send(message(MSG.auth, (e) => authProtocol.writePermissionDenied(e, "read-only")))
    sub.send(message(MSG.sync, (e) => syncProtocol.writeSyncStep1(e, this.doc)))
    const states = [...this.awareness.getStates().keys()]
    if (states.length) {
      sub.send(
        message(MSG.awareness, (e) =>
          encoding.writeVarUint8Array(e, awarenessProtocol.encodeAwarenessUpdate(this.awareness, states)),
        ),
      )
    }
  }

  /** Removes a subscriber and its presence. */
  leave(sub: Sub) {
    if (!this.subs.delete(sub)) return
    if (sub.clients.size) awarenessProtocol.removeAwarenessStates(this.awareness, [...sub.clients], sub)
    this.touch()
  }

  /** Handles one message from a subscriber. */
  receive(sub: Sub, msg: Uint8Array) {
    const d = decoding.createDecoder(msg)
    const type = decoding.readVarUint(d)
    switch (type) {
      case MSG.sync: {
        const e = encoding.createEncoder()
        encoding.writeVarUint(e, MSG.sync)
        const kind = decoding.readVarUint(d)
        if (kind === syncProtocol.messageYjsSyncStep1) {
          syncProtocol.readSyncStep1(d, e, this.doc)
        } else if (kind === syncProtocol.messageYjsSyncStep2 || kind === syncProtocol.messageYjsUpdate) {
          // A view-only subscriber's updates are dropped; it was told so when it joined.
          if (!sub.write) return
          const update = decoding.readVarUint8Array(d)
          Y.applyUpdate(this.doc, update, sub)
        }
        if (encoding.length(e) > 1) sub.send(encoding.toUint8Array(e))
        return
      }
      case MSG.awareness: {
        const update = decoding.readVarUint8Array(d)
        // Which clients this subscriber speaks for, so they leave with it.
        const ud = decoding.createDecoder(update)
        const n = decoding.readVarUint(ud)
        for (let i = 0; i < n; i++) {
          const client = decoding.readVarUint(ud)
          decoding.readVarUint(ud)
          const state = JSON.parse(decoding.readVarString(ud))
          if (state === null) sub.clients.delete(client)
          else sub.clients.add(client)
        }
        awarenessProtocol.applyAwarenessUpdate(this.awareness, update, sub)
        return
      }
      case MSG.queryAwareness: {
        const states = [...this.awareness.getStates().keys()]
        sub.send(
          message(MSG.awareness, (e) =>
            encoding.writeVarUint8Array(e, awarenessProtocol.encodeAwarenessUpdate(this.awareness, states)),
          ),
        )
        return
      }
      case MSG.auth:
        return
    }
  }

  private awarenessChanged(clients: number[], origin: unknown) {
    if (!clients.length) return
    const msg = message(MSG.awareness, (e) =>
      encoding.writeVarUint8Array(e, awarenessProtocol.encodeAwarenessUpdate(this.awareness, clients)),
    )
    for (const s of this.subs) if (s !== origin) s.send(msg)
  }

  // --- server-side edits --------------------------------------------------------------------------

  /**
   * Edits as who: on a copy with who's own client ID, whose difference is applied to the replica, so it
   * merges with the live edits. Answers the blocks after, once the edit is written. Edits run one at a
   * time, since two by the same actor would share a client ID.
   */
  edit(who: Who, f: (frag: Y.XmlFragment) => void): Promise<number> {
    const p = this.edits.then(async () => {
      const tmp = new Y.Doc({ gc: false })
      try {
        Y.applyUpdate(tmp, Y.encodeStateAsUpdate(this.doc))
        // Set after loading: Yjs picks a new ID when a remote update carries its own.
        tmp.clientID = clientIdOf(who.principal || "rookery")
        const before = Y.encodeStateVector(this.doc)
        Y.transact(tmp, () => f(tmp.getXmlFragment(FRAGMENT)))
        Y.applyUpdate(this.doc, Y.encodeStateAsUpdate(tmp, before), { who })
        // Answered once written: the append is queued by now.
        await this.settle()
      } finally {
        tmp.destroy()
      }
      return this.fragment.length
    })
    this.edits = p.catch(() => {})
    return p
  }

  applyOps(who: Who, ops: EditOp[]): Promise<number> {
    return this.edit(who, (frag) => applyEdits(frag, ops))
  }

  /** Makes a saved state the content again. */
  restore(who: Who, state: Uint8Array): Promise<number> {
    const blocks = blocksOfState(state)
    return this.edit(who, (frag) => {
      if (frag.length) frag.delete(0, frag.length)
      insertBlocks(frag, 0, blocks.length ? blocks : [paragraph()])
    })
  }
}

/** The blocks of a saved state. */
export function blocksOfState(state: Uint8Array): PMNode[] {
  const d = new Y.Doc()
  try {
    Y.applyUpdate(d, state)
    return contentOf(toJSON(d.getXmlFragment(FRAGMENT)))
  } finally {
    d.destroy()
  }
}

/** A first state with some blocks, or one empty paragraph. */
export function initialState(blocks: PMNode[]): Uint8Array {
  const d = new Y.Doc()
  try {
    d.clientID = clientIdOf("rookery")
    insertBlocks(d.getXmlFragment(FRAGMENT), 0, blocks.length ? blocks : [paragraph()])
    return Y.encodeStateAsUpdate(d)
  } finally {
    d.destroy()
  }
}

/** The open documents. */
export class Replicas {
  private readonly open = new Map<string, Promise<Replica>>()

  constructor(
    private readonly link: BuiltinLink,
    readonly tuning: Tuning = DEFAULT_TUNING,
  ) {
    link.stopping.addEventListener("abort", () => {
      // GoAway: the sync streams end on their own; finish every replica's writes.
      for (const p of this.open.values()) p.then((r) => r.flush()).catch(() => {})
    })
  }

  /** The replica of a document, loaded when it is not open. */
  get(hex: string): Promise<Replica> {
    let p = this.open.get(hex)
    if (!p) {
      const r = new Replica(hex, this.link, this.tuning, (x) => {
        if (this.open.get(hex) === p) this.open.delete(hex)
        void x
      })
      p = r.load().then(() => r)
      this.open.set(hex, p)
      p.catch(() => {
        if (this.open.get(hex) === p) this.open.delete(hex)
      })
    }
    return p
  }

  /** The replica of a document when it is open. */
  async peek(hex: string): Promise<Replica | undefined> {
    const p = this.open.get(hex)
    return p ? p.catch(() => undefined) : undefined
  }

  /** Drops a replica without writing more, as when its document is deleted. */
  async close(hex: string) {
    const r = await this.peek(hex)
    if (r) await r.stop(false)
  }

  get size(): number {
    return this.open.size
  }
}
