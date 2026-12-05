// The shared editor's document format on the replica's side: ProseMirror JSON in and out of the Yjs XML
// fragment, as y-prosemirror lays it out, and what the indexes take from it.
//
// y-prosemirror stores a node as an XML element named after its type, with the node's attributes as
// element attributes (nulls left out), and a run of text as one XML text whose formatting attributes are
// the marks: the mark's name (with a `--<hash>` suffix when the mark may overlap itself) mapped to its
// attributes. Inline nodes such as mentions are elements between the texts of their parent.
//
// The node and mark names must match the editor's schema. A node the editor's schema cannot hold is
// deleted by y-prosemirror when it loads, so content from outside is normalised here first.
import * as Y from "yjs"

/** A ProseMirror JSON node. */
export interface PMNode {
  type: string
  attrs?: Record<string, unknown>
  content?: PMNode[]
  text?: string
  marks?: PMMark[]
}

export interface PMMark {
  type: string
  attrs?: Record<string, unknown>
}

/** The XML fragment the editor binds to. */
export const FRAGMENT = "prosemirror"

const TEXTBLOCKS = ["paragraph", "heading", "code_block"]
const CONTAINERS = ["blockquote", "callout"]
const ATOM_BLOCKS = ["horizontal_rule", "image", "file", "plugin_block"]
const LISTS: Record<string, string> = {
  bullet_list: "list_item",
  ordered_list: "list_item",
  task_list: "task_item",
}
const INLINE_ATOMS = ["mention", "hard_break"]
/**
 * A toggle is a block that folds: its first child, a paragraph, is the line that stays shown, and the
 * blocks after it fold away. `attrs.open` is whether it shows them.
 */
export const TOGGLE = "toggle"
export const MARKS = ["strong", "em", "underline", "strike", "code", "link"]

function isBlock(t: string): boolean {
  return (
    TEXTBLOCKS.includes(t) ||
    CONTAINERS.includes(t) ||
    ATOM_BLOCKS.includes(t) ||
    t in LISTS ||
    t === "table" ||
    t === TOGGLE
  )
}

export function nodeType(v: unknown): string {
  return v && typeof v === "object" && typeof (v as PMNode).type === "string" ? (v as PMNode).type : ""
}

function isInline(v: PMNode): boolean {
  const t = nodeType(v)
  return t === "text" || INLINE_ATOMS.includes(t)
}

export function contentOf(n: PMNode | undefined): PMNode[] {
  return Array.isArray(n?.content) ? n.content : []
}

// ── Yjs to ProseMirror JSON ─────────────────────────────────────────────────────────────────────────

/** The document as ProseMirror JSON: `{ type: "doc", content: [...] }`. */
export function toJSON(frag: Y.XmlFragment): PMNode {
  return { type: "doc", content: childrenJSON(frag) }
}

function childrenJSON(parent: Y.XmlFragment | Y.XmlElement): PMNode[] {
  const out: PMNode[] = []
  for (const child of parent.toArray()) {
    if (child instanceof Y.XmlElement) out.push(elementJSON(child))
    else if (child instanceof Y.XmlText) out.push(...textJSON(child))
  }
  return out
}

function sortedObject(o: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  for (const k of Object.keys(o).sort()) out[k] = o[k]
  return out
}

function elementJSON(el: Y.XmlElement): PMNode {
  const node: PMNode = { type: el.nodeName }
  const attrs = el.getAttributes() as Record<string, unknown>
  delete attrs.ychange
  if (Object.keys(attrs).length > 0) node.attrs = sortedObject(attrs)
  const content = childrenJSON(el)
  if (content.length > 0) node.content = content
  return node
}

function markName(attr: string): string {
  const i = attr.lastIndexOf("--")
  return i >= 0 && attr.length - i - 2 === 8 ? attr.slice(0, i) : attr
}

function textJSON(t: Y.XmlText): PMNode[] {
  const out: PMNode[] = []
  for (const d of t.toDelta() as { insert: unknown; attributes?: Record<string, unknown> }[]) {
    if (typeof d.insert !== "string" || d.insert === "") continue
    const node: PMNode = { type: "text", text: d.insert }
    if (d.attributes) {
      const marks: PMMark[] = []
      for (const [name, v] of Object.entries(d.attributes)) {
        if (name === "ychange") continue
        const m: PMMark = { type: markName(name) }
        if (v && typeof v === "object" && Object.keys(v).length > 0) m.attrs = v as Record<string, unknown>
        marks.push(m)
      }
      marks.sort((a, b) => (a.type < b.type ? -1 : a.type > b.type ? 1 : 0))
      if (marks.length > 0) node.marks = marks
    }
    out.push(node)
  }
  return out
}

// ── ProseMirror JSON to Yjs ─────────────────────────────────────────────────────────────────────────

/** Inserts block nodes into the fragment at `index`. Call it inside a transaction. */
export function insertBlocks(frag: Y.XmlFragment, index: number, blocks: PMNode[]) {
  insertChildren(frag, index, blocks)
}

function insertChildren(parent: Y.XmlFragment | Y.XmlElement, index: number, nodes: PMNode[]) {
  let run: PMNode[] = []
  const flush = () => {
    if (run.length === 0) return
    insertTextRun(parent, index, run)
    index++
    run = []
  }
  for (const n of nodes) {
    if (nodeType(n) === "text") {
      run.push(n)
      continue
    }
    flush()
    const el = new Y.XmlElement(nodeType(n))
    parent.insert(index, [el])
    for (const [k, v] of Object.entries(n.attrs ?? {}))
      if (v !== null && v !== undefined) el.setAttribute(k, v as any)
    if (n.content) insertChildren(el, 0, n.content)
    index++
  }
  flush()
}

function insertTextRun(parent: Y.XmlFragment | Y.XmlElement, index: number, run: PMNode[]) {
  const t = new Y.XmlText()
  parent.insert(index, [t])
  let at = 0
  for (const n of run) {
    const s = typeof n.text === "string" ? n.text : ""
    if (s === "") continue
    t.insert(at, s, marksAttrs(n))
    at += s.length // Yjs counts UTF-16 code units, as ProseMirror does
  }
}

function marksAttrs(n: PMNode): Record<string, unknown> {
  const attrs: Record<string, unknown> = {}
  for (const m of n.marks ?? []) {
    const name = nodeType(m)
    if (name) attrs[name] = m.attrs ?? {}
  }
  return attrs
}

// ── Normalising content from outside ────────────────────────────────────────────────────────────────

export function text(s: string): PMNode {
  return { type: "text", text: s }
}

export function paragraph(content: PMNode[] = []): PMNode {
  return content.length === 0 ? { type: "paragraph" } : { type: "paragraph", content }
}

/** Content given as a `doc`, a node, a list of nodes or a string, as top-level blocks the editor holds. */
export function normalizeContent(v: unknown): PMNode[] {
  let nodes: PMNode[]
  if (Array.isArray(v)) nodes = v as PMNode[]
  else if (typeof v === "string") nodes = [paragraph([text(v)])]
  else if (v && typeof v === "object") nodes = nodeType(v) === "doc" ? contentOf(v as PMNode) : [v as PMNode]
  else nodes = []
  return normalizeBlocks(nodes)
}

/** Blocks: inline runs are wrapped in paragraphs, unknown nodes become paragraphs of their text. */
export function normalizeBlocks(nodes: PMNode[]): PMNode[] {
  const out: PMNode[] = []
  let inline: PMNode[] = []
  for (const n of nodes) {
    if (!n || typeof n !== "object") continue
    if (isInline(n)) {
      inline.push(...normalizeInline([n]))
      continue
    }
    if (inline.length > 0) {
      out.push(paragraph(inline))
      inline = []
    }
    out.push(normalizeBlock(n))
  }
  if (inline.length > 0) out.push(paragraph(inline))
  return out
}

function withContent(n: PMNode, content: PMNode[]): PMNode {
  const o: PMNode = { type: nodeType(n) }
  if (n.attrs && typeof n.attrs === "object" && Object.keys(n.attrs).length > 0) o.attrs = n.attrs
  if (content.length > 0) o.content = content
  return o
}

function normalizeBlock(n: PMNode): PMNode {
  const t = nodeType(n)
  if (!isBlock(t)) {
    const s = plainTextOf(n)
    return paragraph(s ? [text(s)] : [])
  }
  if (t === "code_block") {
    const s = contentOf(n)
      .map((c) => (typeof c.text === "string" ? c.text : ""))
      .join("")
    return withContent(n, s ? [text(s)] : [])
  }
  if (TEXTBLOCKS.includes(t)) return withContent(n, normalizeInline(contentOf(n)))
  if (CONTAINERS.includes(t)) {
    const c = normalizeBlocks(contentOf(n))
    if (c.length === 0) c.push(paragraph())
    return withContent(n, c)
  }
  if (t === TOGGLE) {
    const c = normalizeBlocks(contentOf(n))
    if (nodeType(c[0]) !== "paragraph") c.unshift(paragraph())
    return { type: TOGGLE, attrs: { open: n.attrs?.open === true }, content: c }
  }
  if (t in LISTS) {
    const item = LISTS[t]
    const items = contentOf(n).map((c) => {
      const inner = nodeType(c) === "list_item" || nodeType(c) === "task_item" ? contentOf(c) : [c]
      const blocks = normalizeBlocks(inner)
      if (nodeType(blocks[0]) !== "paragraph") blocks.unshift(paragraph())
      const it: PMNode = { type: item }
      if (item === "task_item") it.attrs = { checked: c.attrs?.checked === true }
      it.content = blocks
      return it
    })
    if (items.length === 0) items.push({ type: item, content: [{ type: "paragraph" }] })
    return withContent(n, items)
  }
  if (t === "table") {
    const rows = contentOf(n)
      .filter((r) => nodeType(r) === "table_row")
      .map((r) => {
        const cells = contentOf(r).map((c) => {
          const kind = nodeType(c) === "table_header" ? "table_header" : "table_cell"
          const blocks = normalizeBlocks(contentOf(c))
          if (blocks.length === 0) blocks.push(paragraph())
          const o: PMNode = { type: kind }
          if (c.attrs) o.attrs = c.attrs
          o.content = blocks
          return o
        })
        return { type: "table_row", content: cells } as PMNode
      })
      .filter((r) => contentOf(r).length > 0)
    if (rows.length === 0) return paragraph()
    return withContent(n, rows)
  }
  // Atom blocks keep their attributes and lose any content.
  return withContent(n, [])
}

function normalizeInline(nodes: PMNode[]): PMNode[] {
  const out: PMNode[] = []
  for (const n of nodes) {
    switch (nodeType(n)) {
      case "text": {
        const s = typeof n.text === "string" ? n.text : ""
        if (!s) break
        const o: PMNode = { type: "text", text: s }
        const ms = (Array.isArray(n.marks) ? n.marks : []).filter((m) => MARKS.includes(nodeType(m)))
        if (ms.length > 0) o.marks = ms
        out.push(o)
        break
      }
      case "mention":
      case "hard_break":
        out.push(withContent(n, []))
        break
      default: {
        const s = plainTextOf(n)
        if (s) out.push(text(s))
      }
    }
  }
  return out
}

// ── What the indexes take ───────────────────────────────────────────────────────────────────────────

/** Plain text of a plugin block, from its contribution's template; none by default. */
export type BlockText = (n: PMNode) => string | undefined

const noBlocks: BlockText = () => undefined

/** A node's plain text: text concatenated, blocks separated by newlines, mentions by their label. */
export function plainTextOf(node: PMNode, blockText: BlockText = noBlocks): string {
  const out = { s: "" }
  walkText(node, out, 0, blockText)
  return out.s.trim()
}

function walkText(node: PMNode, out: { s: string }, depth: number, blockText: BlockText) {
  if (depth > 64) return
  switch (nodeType(node)) {
    case "text":
      if (typeof node.text === "string") out.s += node.text
      return
    case "mention": {
      const l = node.attrs?.label
      if (typeof l === "string") out.s += l
      return
    }
    case "hard_break":
      out.s += "\n"
      return
    case "plugin_block": {
      const t = blockText(node)
      if (t) out.s += t
      return
    }
    case "image":
    case "file": {
      const a = node.attrs ?? {}
      const s = typeof a.alt === "string" ? a.alt : typeof a.name === "string" ? a.name : ""
      out.s += s
      return
    }
  }
  const content = contentOf(node)
  const inline = content.every(isInline)
  for (const c of content) {
    walkText(c, out, depth + 1, blockText)
    if (!inline && !out.s.endsWith("\n")) out.s += "\n"
  }
}

/** The document's title: the first block's text, first line, at most 120 characters. */
export function titleOf(blocks: PMNode[], blockText: BlockText = noBlocks): string {
  for (const b of blocks) {
    const line = plainTextOf(b, blockText)
      .split("\n")
      .map((l) => l.trim())
      .find((l) => l !== "")
    if (line) return [...line].slice(0, 120).join("")
  }
  return ""
}

/** Entity URIs the document references: mentions, and the blobs of images and files. In order, once each. */
export function references(node: PMNode): string[] {
  const out: string[] = []
  walkRefs(node, out, 0)
  return out
}

function walkRefs(node: PMNode, out: string[], depth: number) {
  if (depth > 64) return
  const a = node.attrs
  const t = nodeType(node)
  const uri = t === "mention" ? a?.uri : t === "image" || t === "file" ? a?.blob : undefined
  if (typeof uri === "string" && uri.includes("://") && !out.includes(uri)) out.push(uri)
  for (const c of contentOf(node)) walkRefs(c, out, depth + 1)
}

/** Fills `{name}` in a template from an object's fields; missing fields are empty. */
export function fillTemplate(template: string, attrs: Record<string, unknown> | undefined): string {
  let out = ""
  let rest = template
  for (;;) {
    const start = rest.indexOf("{")
    if (start < 0) break
    out += rest.slice(0, start)
    const after = rest.slice(start + 1)
    const end = after.indexOf("}")
    if (end < 0) {
      out += rest.slice(start)
      rest = ""
      break
    }
    const v = attrs?.[after.slice(0, end)]
    if (typeof v === "string") out += v
    else if (v !== null && v !== undefined) out += JSON.stringify(v)
    rest = after.slice(end + 1)
  }
  return out + rest
}
