// Content in its three formats, and server-side edits on the XML fragment (rookery.documents edit),
// applied in one transaction. Ported from rust-final:crates/rookery-documents/src/edit.rs, with the operations of
// interfaces/documents.go: replace, append, insert after a heading, set a section.
import type * as Y from "yjs"
import { fromMarkdown, toMarkdown } from "./markdown"
import {
  type BlockText,
  contentOf,
  insertBlocks,
  nodeType,
  normalizeContent,
  type PMNode,
  paragraph,
  plainTextOf,
  text,
  toJSON,
} from "./schema"

/** Content in one format, as rookery.documents carries it. */
export type Content = { markdown: string } | { prosemirror: unknown } | { text: string }

export type Format = "markdown" | "prosemirror" | "text"

/** One server-side edit. */
export type EditOp =
  | { replace: Content }
  | { append: Content }
  | { insert: { after: string; content: Content } }
  | { setSection: { heading: string; content: Content } }

/** An error the caller made, answered with invalid_argument. */
export class InvalidContent extends Error {}

/** The most Markdown or text read at once. */
export const MAX_CONTENT = 1 << 20

/** Plain text as blocks: a paragraph for each run of lines between blank lines, lines kept with hard breaks. */
export function textBlocks(s: string): PMNode[] {
  return s
    .replace(/\r\n?/g, "\n")
    .split(/\n[ \t]*\n/)
    .map((p) => p.replace(/^\n+|\n+$/g, ""))
    .filter((p) => p.trim() !== "")
    .map((p) => {
      const content: PMNode[] = []
      p.split("\n").forEach((line, i) => {
        if (i > 0) content.push({ type: "hard_break" })
        if (line) content.push(text(line))
      })
      return paragraph(content)
    })
}

/** The blocks content stands for. */
export function blocksOf(c: Content): PMNode[] {
  if (!c || typeof c !== "object") throw new InvalidContent("content is markdown, prosemirror or text")
  if ("markdown" in c) {
    if (typeof c.markdown !== "string") throw new InvalidContent("markdown is a string")
    if (c.markdown.length > MAX_CONTENT) throw new InvalidContent("at most 1 MiB of Markdown")
    return fromMarkdown(c.markdown)
  }
  if ("prosemirror" in c) return normalizeContent(c.prosemirror)
  if ("text" in c) {
    if (typeof c.text !== "string") throw new InvalidContent("text is a string")
    if (c.text.length > MAX_CONTENT) throw new InvalidContent("at most 1 MiB of text")
    return textBlocks(c.text)
  }
  throw new InvalidContent("content is markdown, prosemirror or text")
}

/** Blocks rendered in a format. */
export function render(blocks: PMNode[], format: Format, blockText: BlockText = () => undefined): Content {
  switch (format) {
    case "markdown":
      return { markdown: toMarkdown(blocks, blockText) }
    case "text":
      return { text: plainTextOf({ type: "doc", content: blocks }, blockText) }
    case "prosemirror":
      return { prosemirror: { type: "doc", content: blocks } }
  }
  throw new InvalidContent(`a format is markdown, prosemirror or text, not ${format}`)
}

/** Converts content to another format, with no document. */
export function convert(c: Content, to: Format): Content {
  return render(blocksOf(c), to)
}

function headingText(b: PMNode): string {
  return plainTextOf(b).trim().toLowerCase()
}

function headingLevel(b: PMNode): number {
  const l = b.attrs?.level
  return typeof l === "number" ? l : 1
}

/** The index of the first heading whose text is `title` (ignoring case and spaces at the ends), or -1. */
function findHeading(blocks: PMNode[], title: string): number {
  const want = title.trim().toLowerCase()
  return blocks.findIndex((b) => nodeType(b) === "heading" && headingText(b) === want)
}

/** Applies the operations in order. Call it inside a transaction. */
export function applyEdits(frag: Y.XmlFragment, ops: EditOp[]) {
  if (!Array.isArray(ops)) throw new InvalidContent("ops is a list")
  for (const op of ops) {
    const len = frag.length
    if (op && typeof op === "object" && "replace" in op) {
      const blocks = blocksOf(op.replace)
      if (len > 0) frag.delete(0, len)
      insertBlocks(frag, 0, blocks.length ? blocks : [paragraph()])
    } else if (op && typeof op === "object" && "append" in op) {
      insertBlocks(frag, len, blocksOf(op.append))
    } else if (op && typeof op === "object" && "insert" in op) {
      const blocks = blocksOf(op.insert.content)
      const at = findHeading(contentOf(toJSON(frag)), String(op.insert.after ?? ""))
      if (at < 0) throw new InvalidContent(`there is no heading ${JSON.stringify(op.insert.after)}`)
      insertBlocks(frag, at + 1, blocks)
    } else if (op && typeof op === "object" && "setSection" in op) {
      const { heading, content } = op.setSection
      if (typeof heading !== "string" || heading.trim() === "")
        throw new InvalidContent("a section has a heading")
      const blocks = blocksOf(content)
      const current = contentOf(toJSON(frag))
      const at = findHeading(current, heading)
      if (at < 0) {
        insertBlocks(frag, len, [
          { type: "heading", attrs: { level: 2 }, content: [text(heading.trim())] },
          ...blocks,
        ])
        continue
      }
      // The section runs to the next heading of its level or above.
      const level = headingLevel(current[at])
      let end = at + 1
      while (
        end < current.length &&
        !(nodeType(current[end]) === "heading" && headingLevel(current[end]) <= level)
      )
        end++
      if (end > at + 1) frag.delete(at + 1, end - at - 1)
      insertBlocks(frag, at + 1, blocks)
    } else {
      throw new InvalidContent("an edit is replace, append, insert or setSection")
    }
  }
}
