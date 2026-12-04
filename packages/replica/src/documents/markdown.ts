// Markdown in and out of the shared editor's ProseMirror JSON. Reading uses marked's lexer
// (GitHub-flavoured).
//
// - Mentions are links to entity URIs (`[Ada](user://…)`); a link to anything but http(s), ftp, file,
//   mailto or a relative path reads back as a mention.
// - Callouts are GitHub alerts (`> [!NOTE]`, `[!TIP]`, `[!WARNING]`, `[!CAUTION]`).
// - Task lists are `- [ ]` and `- [x]`; tables are GitHub tables with the first row as the header.
// - Toggles are HTML `<details>`, with the line that stays shown as `<summary>`, which GitHub folds too.
// - Plugin blocks render through their contribution's markdown (or text) template.
import { Lexer, type Token, type Tokens } from "marked"
import {
  type BlockText,
  contentOf,
  nodeType,
  normalizeBlocks,
  type PMMark,
  type PMNode,
  TOGGLE,
} from "./schema"

// ── Out ─────────────────────────────────────────────────────────────────────────────────────────────

/** The blocks as Markdown. */
export function toMarkdown(blocks: PMNode[], blockMd: BlockText = () => undefined): string {
  const out = { s: "" }
  writeBlocks(blocks, out, "", blockMd)
  return `${out.s.trimEnd()}\n`
}

type Out = { s: string }

const attr = (v: PMNode, k: string): unknown => v.attrs?.[k]

function writeBlocks(blocks: PMNode[], out: Out, prefix: string, blockMd: BlockText) {
  blocks.forEach((b, i) => {
    if (i > 0) out.s += `${prefix.trimEnd()}\n`
    writeBlock(b, out, prefix, blockMd)
  })
}

function pushLines(out: Out, prefix: string, text: string) {
  for (const line of text.split("\n")) out.s += `${prefix}${line}\n`
}

function writeBlock(b: PMNode, out: Out, prefix: string, blockMd: BlockText) {
  switch (nodeType(b)) {
    case "paragraph":
      return pushLines(out, prefix, inlineMd(contentOf(b)))
    case "heading": {
      const l = attr(b, "level")
      const level = Math.min(6, Math.max(1, typeof l === "number" ? Math.floor(l) : 1))
      return pushLines(out, prefix, `${"#".repeat(level)} ${inlineMd(contentOf(b))}`)
    }
    case "blockquote":
      return writeBlocks(contentOf(b), out, `${prefix}> `, blockMd)
    case "callout": {
      const tone = attr(b, "tone")
      const kind =
        tone === "success" ? "TIP" : tone === "warning" ? "WARNING" : tone === "danger" ? "CAUTION" : "NOTE"
      const p = `${prefix}> `
      pushLines(out, p, `[!${kind}]`)
      return writeBlocks(contentOf(b), out, p, blockMd)
    }
    case "code_block": {
      const lang = typeof attr(b, "language") === "string" ? (attr(b, "language") as string) : ""
      const code = contentOf(b)
        .map((c) => c.text ?? "")
        .join("")
      const fence = code.includes("```") ? "````" : "```"
      pushLines(out, prefix, `${fence}${lang}`)
      pushLines(out, prefix, code)
      return pushLines(out, prefix, fence)
    }
    case "horizontal_rule":
      return pushLines(out, prefix, "---")
    case TOGGLE: {
      const [summary, ...body] = contentOf(b)
      pushLines(out, prefix, attr(b, "open") === true ? "<details open>" : "<details>")
      // An HTML block is one run of lines, so the summary stays on one.
      const line = inlineMd(contentOf(summary ?? { type: "paragraph" })).replaceAll("\\\n", " ")
      pushLines(out, prefix, `<summary>${line}</summary>`)
      if (body.length > 0) {
        out.s += `${prefix.trimEnd()}\n`
        writeBlocks(body, out, prefix, blockMd)
      }
      out.s += `${prefix.trimEnd()}\n`
      return pushLines(out, prefix, "</details>")
    }
    case "bullet_list":
    case "ordered_list":
    case "task_list": {
      const t = nodeType(b)
      const o = attr(b, "order")
      let n = typeof o === "number" ? o : 1
      for (const item of contentOf(b)) {
        let marker: string
        if (t === "ordered_list") marker = `${n++}. `
        else if (t === "task_list") marker = attr(item, "checked") === true ? "- [x] " : "- [ ] "
        else marker = "- "
        const indent = " ".repeat(t === "ordered_list" ? marker.length : 2)
        const inner: Out = { s: "" }
        contentOf(item).forEach((c, i) => {
          if (i > 0 && !["bullet_list", "ordered_list", "task_list"].includes(nodeType(c))) inner.s += "\n"
          writeBlock(c, inner, "", blockMd)
        })
        inner.s
          .replace(/\n+$/, "")
          .split("\n")
          .forEach((line, i) => {
            out.s += prefix
            if (i === 0) out.s += marker
            else if (line !== "") out.s += indent
            out.s += `${line}\n`
          })
      }
      return
    }
    case "table": {
      const rows = contentOf(b).map((r) =>
        contentOf(r).map((c) =>
          contentOf(c)
            .map((p) => inlineMd(contentOf(p)))
            .join("<br>")
            .replaceAll("|", "\\|"),
        ),
      )
      const cols = Math.max(0, ...rows.map((r) => r.length))
      rows.forEach((r, i) => {
        const cells = [...r]
        while (cells.length < cols) cells.push("")
        pushLines(out, prefix, `| ${cells.join(" | ")} |`)
        if (i === 0) pushLines(out, prefix, `|${" --- |".repeat(cols)}`)
      })
      return
    }
    case "image": {
      const alt = typeof attr(b, "alt") === "string" ? (attr(b, "alt") as string) : ""
      const src = typeof attr(b, "src") === "string" ? (attr(b, "src") as string) : ""
      return pushLines(out, prefix, `![${escapeMd(alt)}](${src})`)
    }
    case "file": {
      const name = typeof attr(b, "name") === "string" ? (attr(b, "name") as string) : "file"
      const src = typeof attr(b, "src") === "string" ? (attr(b, "src") as string) : ""
      return pushLines(out, prefix, `[${escapeMd(name)}](${src})`)
    }
    case "plugin_block": {
      const t = blockMd(b)
      if (t) pushLines(out, prefix, t)
      return
    }
    default:
      return pushLines(out, prefix, inlineMd(contentOf(b)))
  }
}

function escapeMd(s: string): string {
  return s.replace(/[\\*_`[\]<~]/g, (c) => `\\${c}`)
}

const markRank: Record<string, number> = { link: 0, strong: 1, em: 2, strike: 3, underline: 4 }

function marksOf(n: PMNode): PMMark[] {
  return [...(n.marks ?? [])].sort((a, b) => (markRank[a.type] ?? 5) - (markRank[b.type] ?? 5))
}

function sameMarks(a: PMNode, b: PMNode): boolean {
  return JSON.stringify(a.marks ?? null) === JSON.stringify(b.marks ?? null)
}

function inlineMd(nodes: PMNode[]): string {
  // Neighbouring texts with the same marks merge, so `**a**` stays one span.
  const merged: PMNode[] = []
  for (const n of nodes) {
    const last = merged[merged.length - 1]
    if (nodeType(n) === "text" && last && nodeType(last) === "text" && sameMarks(last, n)) {
      merged[merged.length - 1] = { ...last, text: (last.text ?? "") + (n.text ?? "") }
      continue
    }
    merged.push(n)
  }
  let out = ""
  for (const n of merged) {
    switch (nodeType(n)) {
      case "text": {
        const raw = n.text ?? ""
        const marks = marksOf(n)
        const code = marks.some((m) => m.type === "code")
        let s: string
        if (code) {
          const tick = raw.includes("`") ? "``" : "`"
          s = `${tick}${raw}${tick}`
        } else s = escapeMd(raw)
        for (const m of [...marks].reverse()) {
          switch (m.type) {
            case "strong":
              s = `**${s}**`
              break
            case "em":
              s = `*${s}*`
              break
            case "strike":
              s = `~~${s}~~`
              break
            case "underline":
              s = `<u>${s}</u>`
              break
            case "link":
              s = `[${s}](${typeof m.attrs?.href === "string" ? m.attrs.href : ""})`
              break
          }
        }
        out += s
        break
      }
      case "mention": {
        const uri = typeof n.attrs?.uri === "string" ? n.attrs.uri : ""
        const label = typeof n.attrs?.label === "string" ? n.attrs.label : uri
        out += `[${escapeMd(label)}](${uri})`
        break
      }
      case "hard_break":
        out += "\\\n"
        break
    }
  }
  return out
}

// ── In ──────────────────────────────────────────────────────────────────────────────────────────────

export function isEntityURI(href: string): boolean {
  const i = href.indexOf("://")
  if (i <= 0) return false
  const scheme = href.slice(0, i)
  const rest = href.slice(i + 3)
  return rest !== "" && !["http", "https", "ftp", "file"].includes(scheme) && /^[a-z0-9.-]+$/.test(scheme)
}

const ALERTS: Record<string, string> = {
  NOTE: "info",
  IMPORTANT: "info",
  TIP: "success",
  WARNING: "warning",
  CAUTION: "danger",
}

/** Markdown as top-level blocks of the editor's schema. */
export function fromMarkdown(md: string): PMNode[] {
  const tokens = new Lexer({ gfm: true }).lex(md)
  return normalizeBlocks(blocksOf(tokens))
}

function blocksOf(tokens: Token[]): PMNode[] {
  const out: PMNode[] = []
  for (let i = 0; i < tokens.length; i++) {
    const toggle = toggleAt(tokens, i)
    if (toggle) {
      out.push(toggle.node)
      i = toggle.next - 1
      continue
    }
    out.push(...blockOf(tokens[i]))
  }
  return out
}

const DETAILS = /^\s*<details(\s+open)?\s*>\s*(?:<summary>([\s\S]*?)<\/summary>)?([\s\S]*)$/i
const CLOSE = /<\/details>\s*$/i

/**
 * A toggle that starts at tokens[i], an HTML `<details>`: marked gives the opening tags, the Markdown
 * blocks inside and the closing tag as tokens of their own. `next` is the token after it.
 */
function toggleAt(tokens: Token[], i: number): { node: PMNode; next: number } | undefined {
  const t = tokens[i]
  if (t.type !== "html") return undefined
  const m = DETAILS.exec((t as Tokens.HTML).text)
  if (!m) return undefined
  const lex = (s: string) => new Lexer({ gfm: true }).lex(s)
  const body: PMNode[] = []
  let rest = m[3]
  let next = i + 1
  if (CLOSE.test(rest)) {
    rest = rest.replace(CLOSE, "")
    if (rest.trim()) body.push(...blocksOf(lex(rest)))
  } else {
    if (rest.trim()) body.push(...blocksOf(lex(rest)))
    let depth = 1
    const inner: Token[] = []
    for (; next < tokens.length; next++) {
      const x = tokens[next]
      if (x.type === "html") {
        const s = (x as Tokens.HTML).text
        depth += (s.match(/<details[\s>]/gi) ?? []).length - (s.match(/<\/details>/gi) ?? []).length
        if (depth <= 0) {
          next++
          break
        }
      }
      inner.push(x)
    }
    body.push(...blocksOf(inner))
  }
  const summary = inlineOf(Lexer.lexInline((m[2] ?? "").trim(), { gfm: true }))
  const head: PMNode = summary.length ? { type: "paragraph", content: summary } : { type: "paragraph" }
  return { node: { type: TOGGLE, attrs: { open: m[1] !== undefined }, content: [head, ...body] }, next }
}

/** A paragraph, with its images lifted out into blocks of their own. */
function paragraphs(inline: PMNode[]): PMNode[] {
  if (!inline.some((c) => nodeType(c) === "image"))
    return inline.length ? [{ type: "paragraph", content: inline }] : []
  const out: PMNode[] = []
  let run: PMNode[] = []
  for (const c of inline) {
    if (nodeType(c) === "image") {
      if (run.length) out.push({ type: "paragraph", content: run })
      run = []
      out.push(c)
    } else if (!(run.length === 0 && nodeType(c) === "text" && (c.text ?? "").trim() === "")) run.push(c)
  }
  if (run.length) out.push({ type: "paragraph", content: run })
  return out
}

function blockOf(t: Token): PMNode[] {
  switch (t.type) {
    case "space":
    case "def":
      return []
    case "paragraph":
      return paragraphs(inlineOf((t as Tokens.Paragraph).tokens ?? []))
    case "text": {
      const tt = t as Tokens.Text
      return paragraphs(tt.tokens ? inlineOf(tt.tokens) : [{ type: "text", text: tt.text }])
    }
    case "heading": {
      const h = t as Tokens.Heading
      return [{ type: "heading", attrs: { level: h.depth }, content: inlineOf(h.tokens ?? []) }]
    }
    case "code": {
      const c = t as Tokens.Code
      const lang = (c.lang ?? "").split(/\s+/)[0] ?? ""
      return [
        {
          type: "code_block",
          attrs: { language: lang },
          content: c.text ? [{ type: "text", text: c.text }] : [],
        },
      ]
    }
    case "hr":
      return [{ type: "horizontal_rule" }]
    case "blockquote": {
      const q = t as Tokens.Blockquote
      const inner = [...(q.tokens ?? [])]
      const first = inner[0] as Tokens.Paragraph | undefined
      const m =
        first?.type === "paragraph"
          ? /^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\][ \t]*(?:\n|$)/.exec(first.text)
          : null
      if (m) {
        const rest = first!.text.slice(m[0].length)
        const blocks = rest.trim() ? blocksOf(new Lexer({ gfm: true }).lex(rest)) : []
        return [
          {
            type: "callout",
            attrs: { tone: ALERTS[m[1]] },
            content: [...blocks, ...blocksOf(inner.slice(1))],
          },
        ]
      }
      return [{ type: "blockquote", content: blocksOf(inner) }]
    }
    case "list": {
      const l = t as Tokens.List
      const task = l.items.some((i) => i.task)
      const items = l.items.map((i) => {
        const content = blocksOf((i.tokens ?? []).filter((x) => x.type !== "checkbox"))
        if (task) return { type: "task_item", attrs: { checked: i.checked === true }, content } as PMNode
        return { type: "list_item", content } as PMNode
      })
      if (task) return [{ type: "task_list", content: items }]
      if (l.ordered)
        return [
          {
            type: "ordered_list",
            attrs: { order: typeof l.start === "number" ? l.start : 1 },
            content: items,
          },
        ]
      return [{ type: "bullet_list", content: items }]
    }
    case "table": {
      const tb = t as Tokens.Table
      const cell = (c: Tokens.TableCell, kind: string): PMNode => ({
        type: kind,
        content: paragraphsOrEmpty(inlineOf(c.tokens)),
      })
      const rows: PMNode[] = [{ type: "table_row", content: tb.header.map((c) => cell(c, "table_header")) }]
      for (const r of tb.rows) rows.push({ type: "table_row", content: r.map((c) => cell(c, "table_cell")) })
      return [{ type: "table", content: rows }]
    }
    case "html": {
      const s = (t as Tokens.HTML).text.trim()
      return s ? [{ type: "paragraph", content: [{ type: "text", text: s }] }] : []
    }
  }
  const raw = (t as { text?: string }).text
  return raw ? [{ type: "paragraph", content: [{ type: "text", text: raw }] }] : []
}

function paragraphsOrEmpty(inline: PMNode[]): PMNode[] {
  const p = paragraphs(inline)
  return p.length ? p : [{ type: "paragraph" }]
}

function blobOf(src: string): string | undefined {
  if (!src.startsWith("/blobs/")) return undefined
  const id = src.slice("/blobs/".length).split(/[?#]/)[0]
  return id && !id.includes("/") ? `blob://${id}` : undefined
}

/** Plain text of inline tokens, for labels and alt text. */
function flatText(tokens: Token[]): string {
  let s = ""
  for (const t of tokens) {
    const x = t as { tokens?: Token[]; text?: string }
    if (x.tokens?.length) s += flatText(x.tokens)
    else if (typeof x.text === "string") s += x.text
  }
  return s
}

function inlineOf(tokens: Token[], marks: PMMark[] = []): PMNode[] {
  const out: PMNode[] = []
  const pushText = (s: string, ms: PMMark[]) => {
    if (!s) return
    const n: PMNode = { type: "text", text: s }
    if (ms.length) n.marks = ms
    out.push(n)
  }
  for (const t of tokens) {
    switch (t.type) {
      case "text": {
        const tt = t as Tokens.Text
        if (tt.tokens?.length) out.push(...inlineOf(tt.tokens, marks))
        else pushText(tt.text.replace(/\n/g, " "), marks)
        break
      }
      case "escape":
        pushText((t as Tokens.Escape).text, marks)
        break
      case "strong":
        out.push(...inlineOf((t as Tokens.Strong).tokens, [...marks, { type: "strong" }]))
        break
      case "em":
        out.push(...inlineOf((t as Tokens.Em).tokens, [...marks, { type: "em" }]))
        break
      case "del":
        out.push(...inlineOf((t as Tokens.Del).tokens, [...marks, { type: "strike" }]))
        break
      case "codespan":
        pushText((t as Tokens.Codespan).text, [...marks, { type: "code" }])
        break
      case "br":
        out.push({ type: "hard_break" })
        break
      case "link": {
        const l = t as Tokens.Link
        if (isEntityURI(l.href))
          out.push({ type: "mention", attrs: { uri: l.href, label: flatText(l.tokens) } })
        else out.push(...inlineOf(l.tokens, [...marks, { type: "link", attrs: { href: l.href } }]))
        break
      }
      case "image": {
        const im = t as Tokens.Image
        const attrs: Record<string, unknown> = { src: im.href, alt: im.text }
        const blob = blobOf(im.href)
        if (blob) attrs.blob = blob
        out.push({ type: "image", attrs })
        break
      }
      case "html": {
        const s = (t as Tokens.HTML).text
        if (!["<u>", "</u>", "<br>", "<br/>"].includes(s.trim())) pushText(s, marks)
        break
      }
      default: {
        const x = t as { text?: string }
        if (typeof x.text === "string") pushText(x.text, marks)
      }
    }
  }
  return out
}
