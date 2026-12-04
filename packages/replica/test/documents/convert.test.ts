// Conversions and server-side edits.
import { describe, expect, test } from "bun:test"
import * as Y from "yjs"
import { applyEdits, convert, type EditOp, InvalidContent, textBlocks } from "../../src/documents/edit"
import { fromMarkdown, toMarkdown } from "../../src/documents/markdown"
import { blocksOfState, clientIdOf, initialState } from "../../src/documents/replica"
import {
  contentOf,
  FRAGMENT,
  fillTemplate,
  insertBlocks,
  nodeType,
  normalizeContent,
  type PMNode,
  plainTextOf,
  references,
  titleOf,
  toJSON,
} from "../../src/documents/schema"

function roundtrip(blocks: PMNode[]): PMNode {
  const d = new Y.Doc()
  const f = d.getXmlFragment(FRAGMENT)
  Y.transact(d, () => insertBlocks(f, 0, blocks))
  return toJSON(f)
}

function fragmentOf(md: string): { d: Y.Doc; f: Y.XmlFragment } {
  const d = new Y.Doc()
  const f = d.getXmlFragment(FRAGMENT)
  Y.transact(d, () => insertBlocks(f, 0, fromMarkdown(md)))
  return { d, f }
}

const md = (f: Y.XmlFragment) => toMarkdown(contentOf(toJSON(f)))

describe("schema", () => {
  test("JSON survives Yjs", () => {
    const blocks: PMNode[] = [
      { type: "heading", attrs: { level: 2 }, content: [{ type: "text", text: "Plan" }] },
      {
        type: "paragraph",
        content: [
          { type: "text", text: "Ask " },
          { type: "text", text: "Ada", marks: [{ type: "strong" }] },
          { type: "text", text: " about " },
          { type: "mention", attrs: { label: "the issue", uri: "issue://1" } },
          { type: "text", text: " now", marks: [{ type: "link", attrs: { href: "https://x.y" } }] },
        ],
      },
      {
        type: "task_list",
        content: [
          {
            type: "task_item",
            attrs: { checked: true },
            content: [{ type: "paragraph", content: [{ type: "text", text: "done" }] }],
          },
        ],
      },
      { type: "paragraph" },
    ]
    const out = roundtrip(blocks)
    expect(out.content).toEqual(blocks)
    expect(out.content?.[0].attrs?.level).toBe(2)
  })

  test("normalising wraps and repairs", () => {
    const got = normalizeContent([
      { type: "text", text: "loose" },
      { type: "mystery", content: [{ type: "text", text: "kept" }] },
      { type: "bullet_list", content: [{ type: "paragraph", content: [{ type: "text", text: "a" }] }] },
      { type: "blockquote" },
    ])
    expect(nodeType(got[0])).toBe("paragraph")
    expect(got[1].content?.[0].text).toBe("kept")
    expect(got[2].content?.[0].type).toBe("list_item")
    expect(got[3].content?.[0].type).toBe("paragraph")
  })

  test("text, title and references", () => {
    const doc: PMNode = {
      type: "doc",
      content: [
        { type: "paragraph" },
        { type: "heading", attrs: { level: 1 }, content: [{ type: "text", text: "  Launch plan " }] },
        {
          type: "paragraph",
          content: [
            { type: "mention", attrs: { uri: "user://a", label: "@ada" } },
            { type: "mention", attrs: { uri: "user://a", label: "@ada" } },
          ],
        },
        { type: "image", attrs: { src: "/blobs/b1", blob: "blob://b1", alt: "chart" } },
        { type: "plugin_block", attrs: { type: "probe.counter", attrs: { label: "Visits", count: 3 } } },
      ],
    }
    const bt = (n: PMNode) =>
      fillTemplate("{label}: {count}", (n.attrs?.attrs ?? {}) as Record<string, unknown>)
    expect(plainTextOf(doc, bt)).toBe("Launch plan \n@ada@ada\nchart\nVisits: 3")
    expect(titleOf(doc.content ?? [], bt)).toBe("Launch plan")
    expect(references(doc)).toEqual(["user://a", "blob://b1"])
    expect(fillTemplate("{a} and {b", { a: 1 })).toBe("1 and {b")
  })
})

describe("markdown", () => {
  test("reads markdown", () => {
    const blocks = fromMarkdown(
      "# Plan\n\nAsk **Ada** about [the issue](issue://1) and *[docs](https://x.y)*.\n\n" +
        "- one\n- two\n  - nested\n\n1. first\n2. second\n\n- [x] done\n- [ ] open\n\n" +
        "> [!WARNING]\n> Careful\n\n```rust\nfn main() {}\n```\n\n---\n\n| a | b |\n| --- | --- |\n| 1 | 2 |\n\n" +
        "![chart](/blobs/1)\n",
    )
    expect(blocks.map(nodeType)).toEqual([
      "heading",
      "paragraph",
      "bullet_list",
      "ordered_list",
      "task_list",
      "callout",
      "code_block",
      "horizontal_rule",
      "table",
      "image",
    ])
    const p = contentOf(blocks[1])
    expect(p[1].marks?.[0].type).toBe("strong")
    expect(p[3].type).toBe("mention")
    expect(p[3].attrs?.uri).toBe("issue://1")
    expect(p[3].attrs?.label).toBe("the issue")
    expect(blocks[4].content?.[0].attrs?.checked).toBe(true)
    expect(blocks[5].attrs?.tone).toBe("warning")
    expect(blocks[6].content?.[0].text).toBe("fn main() {}")
    expect(blocks[8].content?.[0].content?.[0].type).toBe("table_header")
    expect(blocks[2].content?.[1].content?.[1].type).toBe("bullet_list")
    expect(blocks[9].attrs?.blob).toBe("blob://1")
  })

  test("markdown round-trips", () => {
    const src =
      "# Plan\n\nAsk **Ada** about [the issue](issue://1).\n\n- one\n- two\n\n- [x] done\n\n" +
      "> quoted\n\n```js\nlet a = 1\n```\n\n| a | b |\n| --- | --- |\n| 1 | 2 |\n"
    const once = toMarkdown(fromMarkdown(src))
    const twice = toMarkdown(fromMarkdown(once))
    expect(twice).toBe(once)
    expect(once).toContain("**Ada**")
    expect(once).toContain("[the issue](issue://1)")
    expect(once).toContain("- [x] done")
    expect(once).toContain("```js\nlet a = 1\n```")
  })

  test("toggles are details", () => {
    const toggle: PMNode = {
      type: "toggle",
      attrs: { open: true },
      content: [
        { type: "paragraph", content: [{ type: "text", text: "Why", marks: [{ type: "strong" }] }] },
        { type: "paragraph", content: [{ type: "text", text: "Because." }] },
        {
          type: "toggle",
          attrs: { open: false },
          content: [
            { type: "paragraph", content: [{ type: "text", text: "More" }] },
            {
              type: "bullet_list",
              content: [
                {
                  type: "list_item",
                  content: [{ type: "paragraph", content: [{ type: "text", text: "one" }] }],
                },
              ],
            },
          ],
        },
      ],
    }
    const out = toMarkdown([toggle, { type: "paragraph", content: [{ type: "text", text: "After" }] }])
    expect(out).toBe(
      "<details open>\n<summary>**Why**</summary>\n\nBecause.\n\n<details>\n<summary>More</summary>\n\n- one\n\n</details>\n\n</details>\n\nAfter\n",
    )
    const back = fromMarkdown(out)
    expect(back.map(nodeType)).toEqual(["toggle", "paragraph"])
    expect(back[0]).toEqual(toggle)
    expect(toMarkdown(back)).toBe(out)
    expect(roundtrip(back).content?.[0]).toEqual(toggle)
    expect(plainTextOf({ type: "doc", content: back })).toBe("Why\nBecause.\nMore\none\nAfter")
    expect(titleOf(back)).toBe("Why")
  })

  test("toggles from outside", () => {
    // On one line, inside a quote, and with no summary or end.
    expect(fromMarkdown("<details><summary>Hi</summary>Body</details>\n")[0]).toEqual({
      type: "toggle",
      attrs: { open: false },
      content: [
        { type: "paragraph", content: [{ type: "text", text: "Hi" }] },
        { type: "paragraph", content: [{ type: "text", text: "Body" }] },
      ],
    })
    const quoted = fromMarkdown("> <details>\n> <summary>In</summary>\n>\n> Deep\n>\n> </details>\n")
    expect(nodeType(quoted[0])).toBe("blockquote")
    expect(nodeType(contentOf(quoted[0])[0])).toBe("toggle")
    const bare = fromMarkdown("<details>\n\nRest\n")
    expect(bare[0]).toEqual({
      type: "toggle",
      attrs: { open: false },
      content: [{ type: "paragraph" }, { type: "paragraph", content: [{ type: "text", text: "Rest" }] }],
    })
    // Content normalised: a toggle starts with its summary line.
    expect(
      normalizeContent([{ type: "toggle", content: [{ type: "heading", attrs: { level: 2 } }] }])[0],
    ).toEqual({
      type: "toggle",
      attrs: { open: false },
      content: [{ type: "paragraph" }, { type: "heading", attrs: { level: 2 } }],
    })
  })

  test("markdown round-trips through Yjs", () => {
    const src = "# Plan\n\nSome *em* and `code`, a [link](https://x.y).\n\n1. a\n2. b\n"
    const { f } = fragmentOf(src)
    expect(md(f)).toBe(toMarkdown(fromMarkdown(src)))
  })
})

describe("convert", () => {
  test("between formats", () => {
    expect(convert({ markdown: "# A\n\nb **c**" }, "text")).toEqual({ text: "A\nb c" })
    const pm = convert({ markdown: "# A" }, "prosemirror") as { prosemirror: PMNode }
    expect(pm.prosemirror.content?.[0]).toEqual({
      type: "heading",
      attrs: { level: 1 },
      content: [{ type: "text", text: "A" }],
    })
    expect(convert(pm, "markdown")).toEqual({ markdown: "# A\n" })
  })

  test("text keeps lines and paragraphs", () => {
    const b = textBlocks("one\ntwo\n\n\nthree\r\n")
    expect(b.length).toBe(2)
    expect(b[0].content?.map((n) => n.type)).toEqual(["text", "hard_break", "text"])
  })

  test("bad content is the caller's mistake", () => {
    expect(() => convert({ html: "x" } as never, "text")).toThrow(InvalidContent)
    expect(() => convert({ markdown: "x" }, "html" as never)).toThrow(InvalidContent)
  })

  test("an initial state has one empty paragraph", () => {
    expect(blocksOfState(initialState([]))).toEqual([{ type: "paragraph" }])
    expect(blocksOfState(initialState(fromMarkdown("# T")))[0].type).toBe("heading")
  })

  test("client IDs are stable and not zero", () => {
    expect(clientIdOf("user:a")).toBe(clientIdOf("user:a"))
    expect(clientIdOf("user:a")).not.toBe(clientIdOf("user:b"))
    expect(clientIdOf("")).toBeGreaterThan(0)
  })
})

describe("edits", () => {
  const edit = (src: string, ops: EditOp[]) => {
    const { d, f } = fragmentOf(src)
    Y.transact(d, () => applyEdits(f, ops))
    const out = md(f)
    expect(out.endsWith("\n")).toBe(true)
    return out.trimEnd()
  }

  test("replace and append", () => {
    expect(edit("# A\n\nb", [{ replace: { markdown: "c" } }])).toBe("c")
    expect(edit("# A", [{ replace: { text: "" } }])).toBe("")
    expect(edit("# A", [{ append: { markdown: "- x" } }, { append: { text: "y" } }])).toBe("# A\n\n- x\n\ny")
  })

  test("insert after a heading", () => {
    expect(edit("# A\n\nb\n\n## C\n\nd", [{ insert: { after: " c ", content: { markdown: "new" } } }])).toBe(
      "# A\n\nb\n\n## C\n\nnew\n\nd",
    )
    expect(() => edit("# A", [{ insert: { after: "Z", content: { text: "x" } } }])).toThrow(InvalidContent)
  })

  test("set a section", () => {
    const src = "# Doc\n\n## Status\n\nold\n\n### Detail\n\nmore\n\n## Next\n\nlater"
    expect(edit(src, [{ setSection: { heading: "status", content: { markdown: "new" } } }])).toBe(
      "# Doc\n\n## Status\n\nnew\n\n## Next\n\nlater",
    )
    expect(edit("# Doc", [{ setSection: { heading: "Risks", content: { text: "none" } } }])).toBe(
      "# Doc\n\n## Risks\n\nnone",
    )
    expect(() => edit("# Doc", [{ setSection: { heading: " ", content: { text: "x" } } }])).toThrow(
      InvalidContent,
    )
  })

  test("ops apply in order", () => {
    expect(
      edit("", [
        { append: { markdown: "# Title\n\nHello" } },
        { setSection: { heading: "Title", content: { markdown: "Bye" } } },
        { insert: { after: "title", content: { markdown: "First" } } },
      ]),
    ).toBe("# Title\n\nFirst\n\nBye")
  })

  test("an unknown op is refused", () => {
    expect(() => edit("x", [{ remove: 1 } as never])).toThrow(InvalidContent)
  })
})
